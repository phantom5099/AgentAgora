// Package httpapi 的移动端配对鉴权、RFC 6238 TOTP 2FA 验证器、限流防爆破与原子会话存储实现。
// 独占设计秘密：真铅封脱敏凭据类型、一次性配对码与 TOTP 防重放状态机、独立 persistMu 原子落盘及局域网地址探测。
package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// 移动端鉴权、配对码、TOTP 与防爆破限流的默认生命周期及容量上界常量。
const (
	// mobileSessionCookieName 是移动端入口签发的 HttpOnly 会话 Cookie 名称。
	mobileSessionCookieName = "agora_mobile_session"
	// mobileSessionTTL 定义单个已配对移动设备的会话默认有效期（30 天）。
	mobileSessionTTL = 30 * 24 * time.Hour
	// mobilePairCodeTTL 定义一次性扫码配对码的有效时长（5 分钟）。
	mobilePairCodeTTL = 5 * time.Minute
	// mobilePendingTOTPTTL 定义待确认 2FA 密钥在内存中的保留时长（10 分钟）。
	mobilePendingTOTPTTL = 10 * time.Minute
	// mobileMaxPendingPairs 限制内存中同时活跃的一次性配对码上限，防止无界膨胀。
	mobileMaxPendingPairs = 64
	// mobileRateWindow 定义认证失败计数器的滑动冷却窗口时长（1 分钟）。
	mobileRateWindow = 1 * time.Minute
	// mobileMaxAuthFailures 定义单来源在冷却窗口内允许的最大连续失败次数。
	mobileMaxAuthFailures = 5
	// mobileMapRebuildThreshold 定义动态映射淘汰后的缩容重建高水位阈值。
	mobileMapRebuildThreshold = 128
	// mobileLastSeenPersistInterval 节流会话最近活跃时间的落盘间隔，避免高频请求写盘。
	mobileLastSeenPersistInterval = 5 * time.Minute
	// mobileTOTPIssuer 为签发给外部 2FA 验证器的标准发行方标识。
	mobileTOTPIssuer = "AgentAgora"
	// mobileTOTPPeriodSeconds 为 RFC 6238 TOTP 标准时间步长（30 秒）。
	mobileTOTPPeriodSeconds = 30
	// mobilePairAlphabet 为去掉易混淆字符（0/1/I/O）的一次性配对码字符表（32 字符）。
	mobilePairAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// mobilePairCodeLength 为不含连字符的一次性配对码字符长度（50 bit 熵）。
	mobilePairCodeLength = 10
)

// 移动端鉴权与管理接口使用的领域哨兵错误，供 HTTP 层精确映射状态码。
var (
	// errMobileUnauthorized 表示移动端请求缺少有效会话 Cookie、配对码或 2FA 动态码校验失败。
	errMobileUnauthorized = errors.New("mobile authentication required")
	// errMobileForbidden 表示当前移动设备会话未被授予目标高危能力（如召入本机 Agent）。
	errMobileForbidden = errors.New("mobile session lacks required permission")
	// errMobileRateLimited 表示同一来源在短时间内认证失败次数超限，需等待冷却。
	errMobileRateLimited = errors.New("too many failed authentication attempts, please retry later")
	// errMobileInvalidInput 表示配对请求、监听地址、会话 ID、动态码格式或 2FA 参数不合法。
	errMobileInvalidInput = errors.New("invalid mobile auth input")
	// errMobileNotFound 表示指定的移动端会话记录不存在。
	errMobileNotFound = errors.New("mobile session not found")
)

// mobileAuthMethod 标识移动设备会话的签发认证方式。
type mobileAuthMethod string

// 移动设备会话支持的受控认证方式常量。
const (
	// mobileAuthMethodPairCode 表示通过桌面端一次性扫码/短码配对签发的会话。
	mobileAuthMethodPairCode mobileAuthMethod = "pair_code"
	// mobileAuthMethodTOTP 表示通过 RFC 6238 2FA 验证器 6 位动态码签发的会话。
	mobileAuthMethodTOTP mobileAuthMethod = "totp"
)

// redactedSecret 为真铅封敏感凭据值对象，阻止在日志、格式化输出或 JSON 序列化中意外泄露明文。
type redactedSecret struct {
	// val 保存受保护的原始敏感字符串。
	val string
}

// newRedactedSecret 构造受脱敏保护的敏感凭据值对象。
func newRedactedSecret(raw string) redactedSecret {
	return redactedSecret{val: raw}
}

// String 固定返回脱敏占位文本，避免 fmt 打印泄露凭据明文。
func (redactedSecret) String() string { return "[REDACTED]" }

// GoString 固定返回脱敏占位文本，避免 %#v 调试输出泄露凭据明文。
func (redactedSecret) GoString() string { return "[REDACTED]" }

// MarshalJSON 固定序列化为脱敏字符串，防止结构化日志或接口响应误吐出密钥。
func (redactedSecret) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }

// raw 仅向同包加密计算路径暴露敏感字符串原文。
func (s redactedSecret) raw() string { return s.val }

// isEmpty 报告凭据是否为空。
func (s redactedSecret) isEmpty() bool { return s.val == "" }

// pairCode 为系统边界解析并归一化后的一次性配对码真铅封值对象。
type pairCode struct {
	// val 保存去除连字符与空白并大写的规范配对码。
	val string
}

// parsePairCode 在接入边界清洗并校验一次性配对码格式（支持带连字符输入）。
func parsePairCode(raw string) (pairCode, error) {
	cleaned := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""), " ", ""))
	if len(cleaned) != mobilePairCodeLength {
		return pairCode{}, fmt.Errorf("%w: pair code must be %d characters", errMobileInvalidInput, mobilePairCodeLength)
	}
	for i := range len(cleaned) {
		if !strings.ContainsRune(mobilePairAlphabet, rune(cleaned[i])) {
			return pairCode{}, fmt.Errorf("%w: pair code contains invalid character", errMobileInvalidInput)
		}
	}
	return pairCode{val: cleaned}, nil
}

// formatted 返回带中划线分组的可读配对码文本（如 XXXXX-XXXXX）。
func (c pairCode) formatted() string {
	return c.val[:5] + "-" + c.val[5:]
}

// totpCode 为系统边界校验后的 6 位 ASCII 数字 TOTP 动态码真铅封值对象。
type totpCode struct {
	// val 保存严格 6 位十进制数字字符串。
	val string
}

// parseTOTPCode 在接入边界去除空白分隔并校验输入是否为 6 位十进制数字。
func parseTOTPCode(raw string) (totpCode, error) {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), " ", ""), "-", "")
	if len(cleaned) != 6 {
		return totpCode{}, fmt.Errorf("%w: 2FA code must be 6 digits", errMobileInvalidInput)
	}
	for i := range len(cleaned) {
		if cleaned[i] < '0' || cleaned[i] > '9' {
			return totpCode{}, fmt.Errorf("%w: 2FA code must contain only digits", errMobileInvalidInput)
		}
	}
	return totpCode{val: cleaned}, nil
}

// mobileSessionID 为系统边界校验后的移动端会话标识符真铅封值对象，防止路径穿越或重定向降级。
type mobileSessionID struct {
	// val 保存仅含安全字母、数字、连字符或下划线的规范会话 ID。
	val string
}

// parseMobileSessionID 在入口边界校验移动设备会话 ID 合法性，拒绝空值、路径点号（. / ..）与斜杠字符。
func parseMobileSessionID(raw string) (mobileSessionID, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return mobileSessionID{}, fmt.Errorf("%w: invalid mobile session id", errMobileInvalidInput)
	}
	for i := range len(trimmed) {
		ch := trimmed[i]
		isDigit := ch >= '0' && ch <= '9'
		isLower := ch >= 'a' && ch <= 'z'
		isUpper := ch >= 'A' && ch <= 'Z'
		if !isDigit && !isLower && !isUpper && ch != '-' && ch != '_' {
			return mobileSessionID{}, fmt.Errorf("%w: mobile session id contains illegal character", errMobileInvalidInput)
		}
	}
	return mobileSessionID{val: trimmed}, nil
}

// mobileListenAddr 为系统边界解析后的合法移动端 TCP 监听地址真铅封值对象。
type mobileListenAddr struct {
	// val 保存经 host:port 校验后的监听地址文本。
	val string
}

// parseMobileListenAddr 校验移动端监听地址必须为合法的 host:port 格式且端口在 0..65535 之间。
func parseMobileListenAddr(raw string) (mobileListenAddr, error) {
	trimmed := strings.TrimSpace(raw)
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return mobileListenAddr{}, fmt.Errorf("%w: invalid mobile listen address %q: %w", errMobileInvalidInput, raw, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return mobileListenAddr{}, fmt.Errorf("%w: invalid mobile listen port %q", errMobileInvalidInput, portStr)
	}
	return mobileListenAddr{val: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}

// MobileAuthMeResponse 向 Web 前端汇报当前入口类型（桌面/移动）、登录态及 2FA 可用状态。
type MobileAuthMeResponse struct {
	// MobileMode 为 true 表示当前通过独立移动端鉴权端口访问，为 false 表示本机控制面访问。
	MobileMode bool `json:"mobile_mode"`
	// Authenticated 表示当前请求是否已具备有效访问权限。
	Authenticated bool `json:"authenticated"`
	// AllowSummon 表示当前会话是否被允许发起召入本机 Agent（room_summon）。
	AllowSummon bool `json:"allow_summon"`
	// TOTPEnabled 表示服务端是否已启用 2FA 验证器自助登录。
	TOTPEnabled bool `json:"totp_enabled"`
	// MobileEnabled 表示当前守护进程是否已开启独立移动端监听入口。
	MobileEnabled bool `json:"mobile_enabled"`
	// SessionID 为已认证移动设备的会话唯一标识。
	SessionID string `json:"session_id,omitempty"`
	// Label 为已认证移动设备的可读名称标签。
	Label string `json:"label,omitempty"`
	// AuthMethod 为签发当前会话的认证方式（pair_code 或 totp）。
	AuthMethod string `json:"auth_method,omitempty"`
}

// MobileSessionView 对外展示单台已配对移动设备的只读元数据（绝不包含令牌明文或哈希）。
type MobileSessionView struct {
	// ID 为设备会话唯一标识符，用于审计与定向吊销。
	ID string `json:"id"`
	// Label 为设备可读名称。
	Label string `json:"label"`
	// AllowSummon 表示该设备是否允许调用 room_summon 召入电脑端 Agent。
	AllowSummon bool `json:"allow_summon"`
	// AuthMethod 为该设备的认证来源（pair_code 或 totp）。
	AuthMethod string `json:"auth_method"`
	// CreatedAt 为设备首次完成配对登录的时间戳。
	CreatedAt time.Time `json:"created_at"`
	// LastSeenAt 为设备最近一次访问接口的活跃时间戳。
	LastSeenAt time.Time `json:"last_seen_at"`
	// ExpiresAt 为该会话的到期失效时间戳。
	ExpiresAt time.Time `json:"expires_at"`
}

// MobileStatusResponse 汇总移动端入口开启状态、监听地址、活跃设备数、2FA 配置及候选访问地址。
type MobileStatusResponse struct {
	// Enabled 表示当前守护进程是否已监听移动端独立端口。
	Enabled bool `json:"enabled"`
	// ListenAddr 为当前实际绑定的移动端监听地址（如 127.0.0.1:4319）。
	ListenAddr string `json:"listen_addr,omitempty"`
	// ActiveSessions 为当前未过期的已配对移动设备总数。
	ActiveSessions int `json:"active_sessions"`
	// TOTPEnabled 表示是否已激活 2FA 验证器登录。
	TOTPEnabled bool `json:"totp_enabled"`
	// TOTPAllowSummon 表示经 2FA 登录签发的移动会话是否允许召入本机 Agent。
	TOTPAllowSummon bool `json:"totp_allow_summon"`
	// TOTPAccount 为 2FA 验证器中显示的账户标识。
	TOTPAccount string `json:"totp_account,omitempty"`
	// SuggestedURLs 为依据当前监听网卡自动推导的候选局域网/私网访问地址列表。
	SuggestedURLs []string `json:"suggested_urls"`
}

// MobileCreatePairRequest 请求在本机控制面签发一个一次性手机配对码与可选扫码链接。
type MobileCreatePairRequest struct {
	// Label 为预分配给该移动设备的名称标签，留空时回落至默认名称。
	Label string `json:"label,omitempty"`
	// AllowSummon 控制配对后的手机是否允许召入电脑端 Agent，缺省为 true。
	AllowSummon *bool `json:"allow_summon,omitempty"`
	// BaseURL 为可选的移动端基准访问地址（如 Tailscale HTTPS 或局域网地址），用于拼接完整扫码链接。
	BaseURL string `json:"base_url,omitempty"`
}

// MobileCreatePairResponse 返回一次性配对短码、过期时间及可直接生成二维码的完整链接。
type MobileCreatePairResponse struct {
	// Code 为带分组连字符的一次性配对短码。
	Code string `json:"code"`
	// Label 为该配对码关联的默认设备名称。
	Label string `json:"label"`
	// AllowSummon 表示凭此码配对后的设备是否允许召入本机 Agent。
	AllowSummon bool `json:"allow_summon"`
	// ExpiresAt 为该一次性配对码的过期时间戳。
	ExpiresAt time.Time `json:"expires_at"`
	// PairURL 为拼入 ?pair= 参数的完整扫码地址（未传 BaseURL 时为空）。
	PairURL string `json:"pair_url,omitempty"`
}

// MobileRedeemPairRequest 请求在移动端入口用一次性配对码兑换 HttpOnly 会话 Cookie。
type MobileRedeemPairRequest struct {
	// Code 为用户扫码或手动输入的一次性配对码。
	Code string `json:"code"`
	// Label 为可选的手机端自定义设备名称，非空时覆盖默认标签。
	Label string `json:"label,omitempty"`
}

// MobileVerifyTOTPRequest 请求在移动端入口用 6 位 2FA 动态码自助登录换取会话 Cookie。
type MobileVerifyTOTPRequest struct {
	// Code 为用户手机验证器当前显示的 6 位数字动态码。
	Code string `json:"code"`
	// Label 为可选的设备名称标签。
	Label string `json:"label,omitempty"`
}

// MobileSessionsResponse 返回当前全部有效已配对移动设备的列表视图。
type MobileSessionsResponse struct {
	// Sessions 为按最近活跃时间倒序排列的有效设备列表。
	Sessions []MobileSessionView `json:"sessions"`
}

// MobileTOTPSetupRequest 请求在本机控制面初始化一组待验证的 2FA 密钥与扫码 URI。
type MobileTOTPSetupRequest struct {
	// Account 为可选的验证器账户显示名，留空时回落至主机名或 "owner"。
	Account string `json:"account,omitempty"`
}

// MobileTOTPSetupResponse 返回供桌面端本地渲染二维码的一次性 2FA 初始化参数。
type MobileTOTPSetupResponse struct {
	// Secret 为 Base32 编码的手动录入密钥（仅初始化阶段在本地控制面展示一次）。
	Secret string `json:"secret"`
	// OTPAuthURI 为标准 otpauth://totp/... 二维码载荷。
	OTPAuthURI string `json:"otpauth_uri"`
	// Issuer 为验证器展示的服务发行方名称。
	Issuer string `json:"issuer"`
	// Account 为验证器展示的账户标识。
	Account string `json:"account"`
	// ExpiresAt 为本次待确认初始化流程的失效时间。
	ExpiresAt time.Time `json:"expires_at"`
}

// MobileTOTPConfirmRequest 提交验证器当前生成的 6 位动态码以激活 2FA 登录能力。
type MobileTOTPConfirmRequest struct {
	// Code 为验证器扫描后生成的 6 位数字动态码。
	Code string `json:"code"`
	// AllowSummon 控制经 2FA 登录签发的设备是否允许召入本机 Agent，缺省为 true。
	AllowSummon *bool `json:"allow_summon,omitempty"`
}

// MobileTOTPStatusResponse 汇报当前 2FA 验证器的启用状态与权限策略。
type MobileTOTPStatusResponse struct {
	// Enabled 表示 2FA 验证器自助登录是否已激活。
	Enabled bool `json:"enabled"`
	// AllowSummon 表示经 2FA 登录的设备是否允许调用 room_summon。
	AllowSummon bool `json:"allow_summon"`
	// Account 为已激活 2FA 关联的账户显示名。
	Account string `json:"account,omitempty"`
}

// pendingPairRecord 记录内存中尚未兑换的一次性配对码状态。
type pendingPairRecord struct {
	// code 为已清洗归一化的一次性配对码值对象。
	code pairCode
	// label 为该配对码预设的设备标签。
	label string
	// allowSummon 控制兑换后的设备是否具备召入本机 Agent 权限。
	allowSummon bool
	// createdAt 为签发时间戳。
	createdAt time.Time
	// expiresAt 为失效时间戳。
	expiresAt time.Time
}

// pendingTOTPRecord 记录内存中待通过 6 位码验证激活的 2FA 初始化凭据。
type pendingTOTPRecord struct {
	// secret 为真铅封保护的 Base32 编码 TOTP 密钥。
	secret redactedSecret
	// account 为用户或主机名推导的验证器账户标签。
	account string
	// expiresAt 为待确认窗口失效时间戳。
	expiresAt time.Time
}

// mobileSessionRecord 记录内存中单台已配对设备的哈希凭据与活跃元数据。
type mobileSessionRecord struct {
	// id 为设备会话唯一 ID。
	id string
	// label 为可读设备标签。
	label string
	// tokenHash 为 32 字节令牌的十六进制 SHA-256 哈希。
	tokenHash string
	// allowSummon 表示是否允许该会话调用 room_summon。
	allowSummon bool
	// authMethod 记录签发来源（pair_code 或 totp）。
	authMethod mobileAuthMethod
	// createdAt 为会话签发时间。
	createdAt time.Time
	// lastSeenAt 为内存最新访问时间。
	lastSeenAt time.Time
	// lastPersistedAt 为上次将活跃时间落盘的时间戳（用于写盘节流）。
	lastPersistedAt time.Time
	// expiresAt 为会话到期时间。
	expiresAt time.Time
}

// authRateBucket 记录单个客户端来源在当前时间窗口内的连续认证失败次数。
type authRateBucket struct {
	// failures 为当前窗口内累计失败次数。
	failures int
	// windowStart 为当前限流窗口起始时间戳。
	windowStart time.Time
}

// mobileAuthDisk 定义持久化至 mobile_auth.json 的磁盘快照格式。
type mobileAuthDisk struct {
	// Version 为持久化结构版本号。
	Version int `json:"version"`
	// TOTP 保存已激活的 2FA 验证器配置（未启用时为空）。
	TOTP *mobileTOTPDisk `json:"totp,omitempty"`
	// Sessions 保存当前全部有效移动设备的哈希会话记录。
	Sessions []mobileSessionDisk `json:"sessions"`
}

// mobileTOTPDisk 定义落盘保存的 2FA 验证器密钥、防重放步进与权限策略。
type mobileTOTPDisk struct {
	// SecretBase32 为受 0600 文件权限保护的 Base32 编码密钥。
	SecretBase32 string `json:"secret_base32"`
	// Account 为验证器账户显示名。
	Account string `json:"account"`
	// AllowSummon 控制经 2FA 登录的移动设备是否允许召入本机 Agent。
	AllowSummon bool `json:"allow_summon"`
	// LastUsedStep 记录上次成功验签的 30 秒时间片序号，用于阻止同窗口重放。
	LastUsedStep int64 `json:"last_used_step"`
	// EnabledAt 为 2FA 激活时间戳。
	EnabledAt time.Time `json:"enabled_at"`
}

// mobileSessionDisk 定义落盘保存的单条移动设备哈希会话记录。
type mobileSessionDisk struct {
	// ID 为设备会话唯一标识。
	ID string `json:"id"`
	// Label 为设备可读名称。
	Label string `json:"label"`
	// TokenSHA256 为 Cookie 令牌的 SHA-256 十六进制哈希。
	TokenSHA256 string `json:"token_sha256"`
	// AllowSummon 表示是否允许该会话调用 room_summon。
	AllowSummon bool `json:"allow_summon"`
	// AuthMethod 表示该会话的签发认证来源。
	AuthMethod string `json:"auth_method"`
	// CreatedAt 为签发时间。
	CreatedAt time.Time `json:"created_at"`
	// LastSeenAt 为最近活跃时间。
	LastSeenAt time.Time `json:"last_seen_at"`
	// ExpiresAt 为失效时间。
	ExpiresAt time.Time `json:"expires_at"`
}

// mobileAuthStore 封装移动端一次性配对、2FA 验证器、限流器与哈希会话的并发安全状态机。
type mobileAuthStore struct {
	// filePath 为 mobile_auth.json 持久化路径，留空时仅驻留内存（便于纯内存单测）。
	filePath string
	// now 为可注入的时钟源，默认使用 time.Now。
	now func() time.Time
	// persistMu 串行化原子写盘操作，严格位于 mu 锁外层以避免持内存锁执行磁盘 I/O。
	persistMu sync.Mutex
	// mu 保护全部内存态配对码、会话、TOTP 状态与限流桶的并发读写。
	mu sync.Mutex
	// sessions 以设备 ID 为键存储当前已配对移动设备。
	sessions map[string]*mobileSessionRecord
	// pairCodes 以规范配对码为键存储待兑换的一次性配对记录。
	pairCodes map[string]pendingPairRecord
	// rateBuckets 以来源主机为键存储认证失败限流桶。
	rateBuckets map[string]authRateBucket
	// pendingTOTP 保存尚未完成 6 位码验证激活的临时 2FA 密钥。
	pendingTOTP *pendingTOTPRecord
	// totpSecret 为已激活的真铅封 TOTP Base32 密钥（空表示未启用）。
	totpSecret redactedSecret
	// totpAccount 为已激活 2FA 关联的账户显示名。
	totpAccount string
	// totpAllowSummon 控制经 2FA 登录签发的设备是否允许召入本机 Agent。
	totpAllowSummon bool
	// totpLastUsedStep 记录最近一次验签成功的时间片序号以阻止重放。
	totpLastUsedStep int64
	// totpEnabledAt 记录 2FA 激活时间戳。
	totpEnabledAt time.Time
	// revokedCh 在任意设备会话被吊销时关闭并重建，用于即时断开在途移动端 SSE 长连接。
	revokedCh chan struct{}
}

// newMobileAuthStore 初始化移动端鉴权存储并在数据目录存在持久化文件时加载历史会话与 2FA 配置。
func newMobileAuthStore(dataDir string) (*mobileAuthStore, error) {
	filePath := ""
	if strings.TrimSpace(dataDir) != "" {
		filePath = paths.MobileAuthFile(dataDir)
	}
	st := &mobileAuthStore{
		filePath:         filePath,
		now:              time.Now,
		sessions:         make(map[string]*mobileSessionRecord),
		pairCodes:        make(map[string]pendingPairRecord),
		rateBuckets:      make(map[string]authRateBucket),
		totpLastUsedStep: -1,
		revokedCh:        make(chan struct{}),
	}
	if err := st.loadFromDisk(); err != nil {
		return nil, err
	}
	return st, nil
}

// loadFromDisk 读取并校验 mobile_auth.json，剔除已过期会话并恢复已激活的 2FA 配置。
func (s *mobileAuthStore) loadFromDisk() error {
	if s.filePath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read mobile auth store: %w", err)
	}
	var disk mobileAuthDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return fmt.Errorf("parse mobile auth store %s: %w", s.filePath, err)
	}

	now := s.now().UTC()
	if disk.TOTP != nil && strings.TrimSpace(disk.TOTP.SecretBase32) != "" {
		if _, decErr := decodeTOTPSecret(disk.TOTP.SecretBase32); decErr != nil {
			return fmt.Errorf("invalid persisted TOTP secret: %w", decErr)
		}
		s.totpSecret = newRedactedSecret(strings.ToUpper(strings.TrimSpace(disk.TOTP.SecretBase32)))
		s.totpAccount = sanitizeLabel(disk.TOTP.Account, defaultTOTPAccount())
		s.totpAllowSummon = disk.TOTP.AllowSummon
		s.totpLastUsedStep = disk.TOTP.LastUsedStep
		s.totpEnabledAt = disk.TOTP.EnabledAt
	}
	for _, item := range disk.Sessions {
		if item.ID == "" || item.TokenSHA256 == "" || !item.ExpiresAt.After(now) {
			continue
		}
		method := mobileAuthMethodPairCode
		if item.AuthMethod == string(mobileAuthMethodTOTP) {
			method = mobileAuthMethodTOTP
		}
		s.sessions[item.ID] = &mobileSessionRecord{
			id:              item.ID,
			label:           sanitizeLabel(item.Label, "移动设备"),
			tokenHash:       item.TokenSHA256,
			allowSummon:     item.AllowSummon,
			authMethod:      method,
			createdAt:       item.CreatedAt,
			lastSeenAt:      item.LastSeenAt,
			lastPersistedAt: item.LastSeenAt,
			expiresAt:       item.ExpiresAt,
		}
	}
	return nil
}

// persistLockedFree 在独立 persistMu 保护下短锁拷贝内存快照并经原子替换写入磁盘。
func (s *mobileAuthStore) persistLockedFree() error {
	if s.filePath == "" {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	now := s.now().UTC()
	s.pruneExpiredLocked(now)
	snap := mobileAuthDisk{
		Version:  1,
		Sessions: make([]mobileSessionDisk, 0, len(s.sessions)),
	}
	if !s.totpSecret.isEmpty() {
		snap.TOTP = &mobileTOTPDisk{
			SecretBase32: s.totpSecret.raw(),
			Account:      s.totpAccount,
			AllowSummon:  s.totpAllowSummon,
			LastUsedStep: s.totpLastUsedStep,
			EnabledAt:    s.totpEnabledAt,
		}
	}
	for _, rec := range s.sessions {
		rec.lastPersistedAt = rec.lastSeenAt
		snap.Sessions = append(snap.Sessions, mobileSessionDisk{
			ID:          rec.id,
			Label:       rec.label,
			TokenSHA256: rec.tokenHash,
			AllowSummon: rec.allowSummon,
			AuthMethod:  string(rec.authMethod),
			CreatedAt:   rec.createdAt,
			LastSeenAt:  rec.lastSeenAt,
			ExpiresAt:   rec.expiresAt,
		})
	}
	sort.Slice(snap.Sessions, func(i, j int) bool {
		return snap.Sessions[i].ID < snap.Sessions[j].ID
	})
	s.mu.Unlock()

	return paths.WriteJSONAtomic(s.filePath, snap, 0o600)
}

// pruneExpiredLocked 清理已过期的会话、一次性配对码与限流桶，超阈值时重建映射交还底层内存。
func (s *mobileAuthStore) pruneExpiredLocked(now time.Time) {
	if len(s.sessions) > 0 {
		orig := len(s.sessions)
		for id, rec := range s.sessions {
			if !rec.expiresAt.After(now) {
				delete(s.sessions, id)
			}
		}
		if orig >= mobileMapRebuildThreshold && len(s.sessions)*2 <= orig {
			rebuilt := make(map[string]*mobileSessionRecord, len(s.sessions))
			maps.Copy(rebuilt, s.sessions)
			s.sessions = rebuilt
		}
	}
	if len(s.pairCodes) > 0 {
		orig := len(s.pairCodes)
		for k, rec := range s.pairCodes {
			if !rec.expiresAt.After(now) {
				delete(s.pairCodes, k)
			}
		}
		if orig >= mobileMapRebuildThreshold && len(s.pairCodes)*2 <= orig {
			rebuilt := make(map[string]pendingPairRecord, len(s.pairCodes))
			maps.Copy(rebuilt, s.pairCodes)
			s.pairCodes = rebuilt
		}
	}
	if len(s.rateBuckets) > 0 {
		orig := len(s.rateBuckets)
		for k, bucket := range s.rateBuckets {
			if now.Sub(bucket.windowStart) >= mobileRateWindow {
				delete(s.rateBuckets, k)
			}
		}
		if orig >= mobileMapRebuildThreshold && len(s.rateBuckets)*2 <= orig {
			rebuilt := make(map[string]authRateBucket, len(s.rateBuckets))
			maps.Copy(rebuilt, s.rateBuckets)
			s.rateBuckets = rebuilt
		}
	}
	if s.pendingTOTP != nil && !s.pendingTOTP.expiresAt.After(now) {
		s.pendingTOTP = nil
	}
}

// CreatePairCode 签发一个 5 分钟有效的一次性配对码，并在提供 baseURL 时拼接完整扫码地址。
func (s *mobileAuthStore) CreatePairCode(req MobileCreatePairRequest) (MobileCreatePairResponse, error) {
	allowSummon := true
	if req.AllowSummon != nil {
		allowSummon = *req.AllowSummon
	}
	label := sanitizeLabel(req.Label, "我的手机")

	code, err := generatePairCode()
	if err != nil {
		return MobileCreatePairResponse{}, err
	}

	pairURL := ""
	if strings.TrimSpace(req.BaseURL) != "" {
		built, uerr := buildPairURL(req.BaseURL, code.formatted())
		if uerr != nil {
			return MobileCreatePairResponse{}, uerr
		}
		pairURL = built
	}

	now := s.now().UTC()
	expiresAt := now.Add(mobilePairCodeTTL)

	s.mu.Lock()
	s.pruneExpiredLocked(now)
	if len(s.pairCodes) >= mobileMaxPendingPairs {
		s.evictOldestPairLocked()
	}
	s.pairCodes[code.val] = pendingPairRecord{
		code:        code,
		label:       label,
		allowSummon: allowSummon,
		createdAt:   now,
		expiresAt:   expiresAt,
	}
	s.mu.Unlock()

	return MobileCreatePairResponse{
		Code:        code.formatted(),
		Label:       label,
		AllowSummon: allowSummon,
		ExpiresAt:   expiresAt,
		PairURL:     pairURL,
	}, nil
}

// evictOldestPairLocked 在待兑换配对码达到容量上限时淘汰最早签发的记录。
func (s *mobileAuthStore) evictOldestPairLocked() {
	oldestKey := ""
	var oldestTime time.Time
	for k, rec := range s.pairCodes {
		if oldestKey == "" || rec.createdAt.Before(oldestTime) {
			oldestKey = k
			oldestTime = rec.createdAt
		}
	}
	if oldestKey != "" {
		delete(s.pairCodes, oldestKey)
	}
}

// RedeemPairCode 在限流保护下校验并原子消耗一次性配对码，返回新设备视图与脱敏签发令牌。
func (s *mobileAuthStore) RedeemPairCode(rateKey string, req MobileRedeemPairRequest) (MobileSessionView, redactedSecret, error) {
	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	if err := s.checkRateLimitLocked(rateKey, now); err != nil {
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, err
	}

	parsed, parseErr := parsePairCode(req.Code)
	if parseErr != nil {
		s.recordAuthFailureLocked(rateKey, now)
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, errMobileUnauthorized
	}

	rec, ok := s.pairCodes[parsed.val]
	if !ok || !rec.expiresAt.After(now) {
		delete(s.pairCodes, parsed.val)
		s.recordAuthFailureLocked(rateKey, now)
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, errMobileUnauthorized
	}

	// 一次性配对码命中后立即销毁，防止并发或重复兑换。
	delete(s.pairCodes, parsed.val)
	delete(s.rateBuckets, rateKey)
	label := sanitizeLabel(req.Label, rec.label)
	sess, rawToken, err := s.issueSessionLocked(label, rec.allowSummon, mobileAuthMethodPairCode, now)
	s.mu.Unlock()
	if err != nil {
		return MobileSessionView{}, redactedSecret{}, err
	}
	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		delete(s.sessions, sess.id)
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, err
	}
	return sess.view(), rawToken, nil
}

// StartTOTPSetup 在内存中生成一组 10 分钟有效的待确认 2FA 密钥与标准 otpauth URI。
func (s *mobileAuthStore) StartTOTPSetup(req MobileTOTPSetupRequest) (MobileTOTPSetupResponse, error) {
	account := sanitizeLabel(req.Account, defaultTOTPAccount())
	secretBytes := make([]byte, 20)
	if _, err := rand.Read(secretBytes); err != nil {
		return MobileTOTPSetupResponse{}, fmt.Errorf("generate TOTP secret: %w", err)
	}
	secretB32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secretBytes)
	now := s.now().UTC()
	expiresAt := now.Add(mobilePendingTOTPTTL)

	s.mu.Lock()
	s.pruneExpiredLocked(now)
	s.pendingTOTP = &pendingTOTPRecord{
		secret:    newRedactedSecret(secretB32),
		account:   account,
		expiresAt: expiresAt,
	}
	s.mu.Unlock()

	return MobileTOTPSetupResponse{
		Secret:     secretB32,
		OTPAuthURI: buildOTPAuthURI(mobileTOTPIssuer, account, secretB32),
		Issuer:     mobileTOTPIssuer,
		Account:    account,
		ExpiresAt:  expiresAt,
	}, nil
}

// ConfirmTOTPSetup 校验验证器生成的 6 位动态码后正式激活并持久化 2FA 登录能力。
func (s *mobileAuthStore) ConfirmTOTPSetup(req MobileTOTPConfirmRequest) (MobileTOTPStatusResponse, error) {
	code, err := parseTOTPCode(req.Code)
	if err != nil {
		return MobileTOTPStatusResponse{}, err
	}
	allowSummon := true
	if req.AllowSummon != nil {
		allowSummon = *req.AllowSummon
	}

	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	if s.pendingTOTP == nil || !s.pendingTOTP.expiresAt.After(now) {
		s.pendingTOTP = nil
		s.mu.Unlock()
		return MobileTOTPStatusResponse{}, fmt.Errorf("%w: no pending 2FA setup, start setup first", errMobileInvalidInput)
	}
	secretBytes, decErr := decodeTOTPSecret(s.pendingTOTP.secret.raw())
	if decErr != nil {
		s.mu.Unlock()
		return MobileTOTPStatusResponse{}, decErr
	}
	matchedStep, ok := matchTOTPStep(secretBytes, code.val, now, -1)
	if !ok {
		s.mu.Unlock()
		return MobileTOTPStatusResponse{}, fmt.Errorf("%w: invalid 2FA verification code", errMobileUnauthorized)
	}
	prevSecret := s.totpSecret
	prevAccount := s.totpAccount
	prevAllowSummon := s.totpAllowSummon
	prevLastUsedStep := s.totpLastUsedStep
	prevEnabledAt := s.totpEnabledAt
	prevPending := s.pendingTOTP

	s.totpSecret = s.pendingTOTP.secret
	s.totpAccount = s.pendingTOTP.account
	s.totpAllowSummon = allowSummon
	// 记录确认时使用的时间片序号，防止同一 6 位码紧接着被重放登录。
	s.totpLastUsedStep = matchedStep
	s.totpEnabledAt = now
	s.pendingTOTP = nil
	resp := MobileTOTPStatusResponse{
		Enabled:     true,
		AllowSummon: s.totpAllowSummon,
		Account:     s.totpAccount,
	}
	s.mu.Unlock()

	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		s.totpSecret = prevSecret
		s.totpAccount = prevAccount
		s.totpAllowSummon = prevAllowSummon
		s.totpLastUsedStep = prevLastUsedStep
		s.totpEnabledAt = prevEnabledAt
		if s.pendingTOTP == nil {
			s.pendingTOTP = prevPending
		}
		s.mu.Unlock()
		return MobileTOTPStatusResponse{}, err
	}
	return resp, nil
}

// DisableTOTP 停用并清除持久化的 2FA 密钥与待确认临时密钥。
func (s *mobileAuthStore) DisableTOTP() (MobileTOTPStatusResponse, error) {
	s.mu.Lock()
	prevPending := s.pendingTOTP
	prevSecret := s.totpSecret
	prevAccount := s.totpAccount
	prevAllowSummon := s.totpAllowSummon
	prevLastUsedStep := s.totpLastUsedStep
	prevEnabledAt := s.totpEnabledAt

	s.pendingTOTP = nil
	s.totpSecret = redactedSecret{}
	s.totpAccount = ""
	s.totpAllowSummon = false
	s.totpLastUsedStep = -1
	s.totpEnabledAt = time.Time{}
	s.mu.Unlock()

	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		s.pendingTOTP = prevPending
		s.totpSecret = prevSecret
		s.totpAccount = prevAccount
		s.totpAllowSummon = prevAllowSummon
		s.totpLastUsedStep = prevLastUsedStep
		s.totpEnabledAt = prevEnabledAt
		s.mu.Unlock()
		return MobileTOTPStatusResponse{}, err
	}
	return MobileTOTPStatusResponse{Enabled: false}, nil
}

// TOTPStatus 返回当前 2FA 验证器的启用状态与权限配置。
func (s *mobileAuthStore) TOTPStatus() MobileTOTPStatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totpSecret.isEmpty() {
		return MobileTOTPStatusResponse{Enabled: false}
	}
	return MobileTOTPStatusResponse{
		Enabled:     true,
		AllowSummon: s.totpAllowSummon,
		Account:     s.totpAccount,
	}
}

// VerifyTOTPAndLogin 在限流与防重放保护下校验 6 位 2FA 动态码，并签发新的 30 天移动设备会话。
func (s *mobileAuthStore) VerifyTOTPAndLogin(rateKey string, req MobileVerifyTOTPRequest) (MobileSessionView, redactedSecret, error) {
	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	if err := s.checkRateLimitLocked(rateKey, now); err != nil {
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, err
	}
	if s.totpSecret.isEmpty() {
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, fmt.Errorf("%w: 2FA authenticator is not enabled", errMobileForbidden)
	}
	code, parseErr := parseTOTPCode(req.Code)
	if parseErr != nil {
		s.recordAuthFailureLocked(rateKey, now)
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, errMobileUnauthorized
	}
	secretBytes, decErr := decodeTOTPSecret(s.totpSecret.raw())
	if decErr != nil {
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, decErr
	}
	matchedStep, ok := matchTOTPStep(secretBytes, code.val, now, s.totpLastUsedStep)
	if !ok {
		s.recordAuthFailureLocked(rateKey, now)
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, errMobileUnauthorized
	}

	label := sanitizeLabel(req.Label, "2FA 验证设备")
	sess, rawToken, err := s.issueSessionLocked(label, s.totpAllowSummon, mobileAuthMethodTOTP, now)
	if err != nil {
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, err
	}
	prevStep := s.totpLastUsedStep
	s.totpLastUsedStep = matchedStep
	delete(s.rateBuckets, rateKey)
	s.mu.Unlock()

	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		delete(s.sessions, sess.id)
		if s.totpLastUsedStep == matchedStep {
			s.totpLastUsedStep = prevStep
		}
		s.mu.Unlock()
		return MobileSessionView{}, redactedSecret{}, err
	}
	return sess.view(), rawToken, nil
}

// AuthenticateToken 使用 SHA-256 与常量时间比对校验 Cookie 令牌，并节流刷新设备活跃时间。
func (s *mobileAuthStore) AuthenticateToken(rawToken string) (MobileSessionView, error) {
	if strings.TrimSpace(rawToken) == "" {
		return MobileSessionView{}, errMobileUnauthorized
	}
	incomingHash := hashTokenHex(rawToken)
	incomingBytes := []byte(incomingHash)
	now := s.now().UTC()

	s.mu.Lock()
	s.pruneExpiredLocked(now)
	var matched *mobileSessionRecord
	for _, rec := range s.sessions {
		if len(rec.tokenHash) == len(incomingBytes) &&
			subtle.ConstantTimeCompare([]byte(rec.tokenHash), incomingBytes) == 1 &&
			rec.expiresAt.After(now) {
			matched = rec
		}
	}
	if matched == nil {
		s.mu.Unlock()
		return MobileSessionView{}, errMobileUnauthorized
	}
	matched.lastSeenAt = now
	needPersist := now.Sub(matched.lastPersistedAt) >= mobileLastSeenPersistInterval
	view := matched.view()
	s.mu.Unlock()

	if needPersist {
		if err := s.persistLockedFree(); err != nil {
			log.Printf("persist mobile session last_seen: %v", err)
		}
	}
	return view, nil
}

// ListSessions 返回按最近活跃时间倒序排列的全部有效已配对移动设备。
func (s *mobileAuthStore) ListSessions() []MobileSessionView {
	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	out := make([]MobileSessionView, 0, len(s.sessions))
	for _, rec := range s.sessions {
		out = append(out, rec.view())
	}
	s.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].LastSeenAt.After(out[j].LastSeenAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// RevokeSession 按已铅封设备 ID 吊销单个移动设备会话并原子同步磁盘，落盘失败时回滚内存状态。
func (s *mobileAuthStore) RevokeSession(id mobileSessionID) error {
	s.mu.Lock()
	prev, ok := s.sessions[id.val]
	if !ok {
		s.mu.Unlock()
		return errMobileNotFound
	}
	delete(s.sessions, id.val)
	s.mu.Unlock()

	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		if _, exists := s.sessions[id.val]; !exists {
			s.sessions[id.val] = prev
		}
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	s.notifyRevokeLocked()
	s.mu.Unlock()
	return nil
}

// RevokeAllSessions 吊销全部已配对移动设备会话并原子同步磁盘，落盘失败时回滚内存状态。
func (s *mobileAuthStore) RevokeAllSessions() (int, error) {
	s.mu.Lock()
	prev := s.sessions
	count := len(prev)
	s.sessions = make(map[string]*mobileSessionRecord)
	s.mu.Unlock()

	if err := s.persistLockedFree(); err != nil {
		s.mu.Lock()
		maps.Copy(s.sessions, prev)
		s.mu.Unlock()
		return 0, err
	}
	if count > 0 {
		s.mu.Lock()
		s.notifyRevokeLocked()
		s.mu.Unlock()
	}
	return count, nil
}

// notifyRevokeLocked 广播一次会话吊销事件并重建通道，唤醒正在监听的移动端 SSE 连接（调用方需已持有 mu）。
func (s *mobileAuthStore) notifyRevokeLocked() {
	close(s.revokedCh)
	s.revokedCh = make(chan struct{})
}

// WatchSession 在单次持锁内原子判定指定会话是否仍活跃并返回对应吊销广播通道，消除检查与订阅间的丢唤醒竞态。
func (s *mobileAuthStore) WatchSession(id string) (<-chan struct{}, bool) {
	now := s.now().UTC()
	s.mu.Lock()
	rec, ok := s.sessions[id]
	if !ok || !rec.expiresAt.After(now) {
		s.mu.Unlock()
		return nil, false
	}
	ch := s.revokedCh
	s.mu.Unlock()
	return ch, true
}

// Status 汇总移动端监听地址、活跃设备数、2FA 配置与候选访问 URL。
func (s *mobileAuthStore) Status(enabled bool, listenAddr string) MobileStatusResponse {
	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	active := len(s.sessions)
	totpEnabled := !s.totpSecret.isEmpty()
	totpAllowSummon := s.totpAllowSummon
	totpAccount := s.totpAccount
	s.mu.Unlock()

	suggested := []string{}
	if enabled && listenAddr != "" {
		suggested = detectMobileCandidateURLs(listenAddr)
	}
	return MobileStatusResponse{
		Enabled:         enabled,
		ListenAddr:      listenAddr,
		ActiveSessions:  active,
		TOTPEnabled:     totpEnabled,
		TOTPAllowSummon: totpAllowSummon,
		TOTPAccount:     totpAccount,
		SuggestedURLs:   suggested,
	}
}

// issueSessionLocked 生成高熵随机设备令牌与会话 ID 并写入内存会话表（调用方需已持有 mu）。
func (s *mobileAuthStore) issueSessionLocked(label string, allowSummon bool, method mobileAuthMethod, now time.Time) (*mobileSessionRecord, redactedSecret, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, redactedSecret{}, fmt.Errorf("generate session token: %w", err)
	}
	idBytes := make([]byte, 6)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, redactedSecret{}, fmt.Errorf("generate session id: %w", err)
	}
	rawToken := hex.EncodeToString(tokenBytes)
	id := hex.EncodeToString(idBytes)
	rec := &mobileSessionRecord{
		id:              id,
		label:           label,
		tokenHash:       hashTokenHex(rawToken),
		allowSummon:     allowSummon,
		authMethod:      method,
		createdAt:       now,
		lastSeenAt:      now,
		lastPersistedAt: now,
		expiresAt:       now.Add(mobileSessionTTL),
	}
	s.sessions[id] = rec
	return rec, newRedactedSecret(rawToken), nil
}

// checkRateLimitLocked 检查指定来源是否处于认证失败冷却期（调用方需已持有 mu）。
func (s *mobileAuthStore) checkRateLimitLocked(rateKey string, now time.Time) error {
	bucket, ok := s.rateBuckets[rateKey]
	if !ok {
		return nil
	}
	if now.Sub(bucket.windowStart) >= mobileRateWindow {
		delete(s.rateBuckets, rateKey)
		return nil
	}
	if bucket.failures >= mobileMaxAuthFailures {
		return errMobileRateLimited
	}
	return nil
}

// recordAuthFailureLocked 累加指定来源在当前窗口内的失败次数（调用方需已持有 mu）。
func (s *mobileAuthStore) recordAuthFailureLocked(rateKey string, now time.Time) {
	bucket, ok := s.rateBuckets[rateKey]
	if !ok || now.Sub(bucket.windowStart) >= mobileRateWindow {
		s.rateBuckets[rateKey] = authRateBucket{
			failures:    1,
			windowStart: now,
		}
		return
	}
	bucket.failures++
	s.rateBuckets[rateKey] = bucket
}

// view 将内部会话记录投影为不包含凭据的只读外部视图。
func (r *mobileSessionRecord) view() MobileSessionView {
	return MobileSessionView{
		ID:          r.id,
		Label:       r.label,
		AllowSummon: r.allowSummon,
		AuthMethod:  string(r.authMethod),
		CreatedAt:   r.createdAt,
		LastSeenAt:  r.lastSeenAt,
		ExpiresAt:   r.expiresAt,
	}
}

// generatePairCode 使用加密随机源生成无易混淆字符的一次性配对码。
func generatePairCode() (pairCode, error) {
	buf := make([]byte, mobilePairCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return pairCode{}, fmt.Errorf("generate pair code: %w", err)
	}
	var b strings.Builder
	b.Grow(mobilePairCodeLength)
	for _, v := range buf {
		b.WriteByte(mobilePairAlphabet[int(v)%len(mobilePairAlphabet)])
	}
	return pairCode{val: b.String()}, nil
}

// hashTokenHex 计算原始令牌字符串的 SHA-256 十六进制摘要。
func hashTokenHex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// decodeTOTPSecret 解析 Base32 编码的 TOTP 共享密钥（容忍大小写与无填充形式）。
func decodeTOTPSecret(secretB32 string) ([]byte, error) {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secretB32), " ", ""))
	norm = strings.TrimRight(norm, "=")
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(norm)
	if err != nil || len(raw) < 10 {
		return nil, fmt.Errorf("%w: invalid TOTP secret", errMobileInvalidInput)
	}
	return raw, nil
}

// totpCodeAt 严格按照 RFC 6238 / RFC 4226 计算指定时间片计数器的 6 位 HMAC-SHA1 动态码。
func totpCodeAt(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", code)
}

// matchTOTPStep 在前后 ±1 个 30 秒时间片窗口内常量时间比对 6 位动态码，并拒绝小于等于 lastUsedStep 的重放码。
func matchTOTPStep(secret []byte, code string, now time.Time, lastUsedStep int64) (int64, bool) {
	curStep := now.Unix() / mobileTOTPPeriodSeconds
	incoming := []byte(code)
	matchedStep := int64(-1)
	for delta := int64(-1); delta <= 1; delta++ {
		candidate := curStep + delta
		if candidate < 0 {
			continue
		}
		expected := totpCodeAt(secret, candidate)
		if subtle.ConstantTimeCompare([]byte(expected), incoming) == 1 && candidate > lastUsedStep {
			matchedStep = candidate
		}
	}
	if matchedStep < 0 {
		return 0, false
	}
	return matchedStep, true
}

// buildOTPAuthURI 按 Key Uri Format 构造兼容主流 2FA 验证器的 otpauth://totp 链接。
func buildOTPAuthURI(issuer, account, secretB32 string) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", secretB32)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", strconv.Itoa(mobileTOTPPeriodSeconds))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// buildPairURL 校验基准地址协议与主机名并安全附加一次性配对参数 ?pair=。
func buildPairURL(rawBaseURL, formattedCode string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return "", fmt.Errorf("%w: invalid base_url: %w", errMobileInvalidInput, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("%w: base_url must use http:// or https:// with host", errMobileInvalidInput)
	}
	q := u.Query()
	q.Set("pair", formattedCode)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// sanitizeLabel 裁剪设备或账户标签空白与长度，留空时回落至默认值。
func sanitizeLabel(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	runes := []rune(trimmed)
	if len(runes) > 48 {
		return string(runes[:48])
	}
	return trimmed
}

// defaultTOTPAccount 优先取本机主机名作为 2FA 验证器的默认账户标识。
func defaultTOTPAccount() string {
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return sanitizeLabel(host, "owner")
	}
	return "owner"
}

// rateLimitKeyFromRequest 提取请求底层连接对端主机作为限流键（忽略可伪造的转发头）。
func rateLimitKeyFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if trimmed := strings.TrimSpace(r.RemoteAddr); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

// isHTTPSRequest 判断当前请求是否经原生 TLS 或受信任反代 HTTPS 到达，用于决定 Cookie Secure 标志。
func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// setMobileSessionCookie 向客户端下发具备 HttpOnly 与 SameSite=Strict 防护的移动端会话 Cookie。
func setMobileSessionCookie(w http.ResponseWriter, r *http.Request, token redactedSecret) {
	http.SetCookie(w, &http.Cookie{
		Name:     mobileSessionCookieName,
		Value:    token.raw(),
		Path:     "/",
		MaxAge:   int(mobileSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// clearMobileSessionCookie 令客户端浏览器立即失效并清除移动端会话 Cookie。
func clearMobileSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     mobileSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// detectMobileCandidateURLs 依据移动端实际监听地址枚举非回环局域网/私网候选访问地址。
func detectMobileCandidateURLs(listenAddr string) []string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil || port == "" {
		return []string{}
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		addr, perr := netip.ParseAddr(host)
		if perr == nil && addr.IsLoopback() {
			return []string{}
		}
		if strings.EqualFold(host, "localhost") {
			return []string{}
		}
		return []string{"http://" + net.JoinHostPort(host, port)}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	lanAddrs := make([]string, 0, 4)
	cgnatAddrs := make([]string, 0, 2)
	cgnatPrefix := netip.MustParsePrefix("100.64.0.0/10")

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(v4)
			if !ok || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
				continue
			}
			urlStr := "http://" + net.JoinHostPort(addr.String(), port)
			if cgnatPrefix.Contains(addr) {
				cgnatAddrs = append(cgnatAddrs, urlStr)
			} else if addr.IsPrivate() {
				lanAddrs = append(lanAddrs, urlStr)
			}
		}
	}
	sort.Strings(lanAddrs)
	sort.Strings(cgnatAddrs)
	return append(lanAddrs, cgnatAddrs...)
}
