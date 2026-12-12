// Package mobile 实现传输解耦的移动端配对鉴权、RFC 6238 TOTP 2FA 验证器、
// 单来源防爆破限流、哈希会话持久化与候选私网地址推导等纯业务领域逻辑（零 net/http 依赖）。
//
// 独占设计秘密：
//   - SessionID / ListenAddr 输入解析与边界校验；
//   - 一次性扫码配对码消耗与 RFC 6238 TOTP ±1 窗口防重放步进状态机；
//   - 独立 persistMu 串行 0600 原子落盘、写盘失败内存回滚与 WatchSession 吊销广播。
package mobile

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// 移动端鉴权与管理使用的领域哨兵错误，供 HTTP/CLI 边缘层精确映射状态码与提示信息。
var (
	// ErrUnauthorized 表示缺少有效会话令牌、配对码无效或 2FA 动态码校验失败。
	ErrUnauthorized = errors.New("mobile authentication required")
	// ErrForbidden 表示当前移动会话缺少目标高危能力权限（如召入本机 Agent）或 2FA 未启用。
	ErrForbidden = errors.New("mobile session lacks required permission")
	// ErrRateLimited 表示同一来源在冷却窗口内连续认证失败次数超限。
	ErrRateLimited = errors.New("too many failed authentication attempts, please retry later")
	// ErrInvalidInput 表示配对请求、监听地址、会话 ID、动态码格式或 2FA 参数不合法。
	ErrInvalidInput = errors.New("invalid mobile auth input")
	// ErrNotFound 表示指定的移动设备会话记录不存在。
	ErrNotFound = errors.New("mobile session not found")
)

// AuthMethod 枚举移动设备会话受控的认证签发来源。
type AuthMethod string

// 移动设备会话支持的认证来源常量。
const (
	// AuthMethodPairCode 表示通过桌面端一次性扫码或短码配对签发的会话。
	AuthMethodPairCode AuthMethod = "pair_code"
	// AuthMethodTOTP 表示通过 RFC 6238 2FA 验证器 6 位动态码自助登录签发的会话。
	AuthMethodTOTP AuthMethod = "totp"
)

// SessionID 为系统边界校验后的移动端设备会话标识符真铅封值对象，防止路径穿越或重定向降级。
type SessionID struct {
	// val 保存仅含安全字母、数字、连字符或下划线的规范会话标识。
	val string
}

// ParseSessionID 在入口边界校验移动设备会话 ID，拒绝空值、路径点号（. / ..）与非法字符。
func ParseSessionID(raw string) (SessionID, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return SessionID{}, fmt.Errorf("%w: invalid mobile session id", ErrInvalidInput)
	}
	for i := range len(trimmed) {
		ch := trimmed[i]
		isDigit := ch >= '0' && ch <= '9'
		isLower := ch >= 'a' && ch <= 'z'
		isUpper := ch >= 'A' && ch <= 'Z'
		if !isDigit && !isLower && !isUpper && ch != '-' && ch != '_' {
			return SessionID{}, fmt.Errorf("%w: mobile session id contains illegal character", ErrInvalidInput)
		}
	}
	return SessionID{val: trimmed}, nil
}

// String 返回规范化后的移动设备会话标识符文本。
func (id SessionID) String() string { return id.val }

// IsZero 报告该会话标识符是否为未初始化的零值。
func (id SessionID) IsZero() bool { return id.val == "" }

// MarshalJSON 将真铅封会话标识符编码为标准 JSON 字符串。
func (id SessionID) MarshalJSON() ([]byte, error) {
	return json.Marshal(id.val)
}

// UnmarshalJSON 在反序列化边界解析并校验会话标识符，空字符串映射为零值。
func (id *SessionID) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%w: invalid mobile session id JSON: %w", ErrInvalidInput, err)
	}
	if strings.TrimSpace(raw) == "" {
		*id = SessionID{}
		return nil
	}
	parsed, err := ParseSessionID(raw)
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ListenAddr 为系统边界解析后的合法移动端 TCP 监听地址真铅封值对象。
type ListenAddr struct {
	// val 保存经 host:port 校验并规范化的监听地址文本。
	val string
}

// ParseListenAddr 校验移动端监听地址必须为合法 host:port 格式且端口位于 0..65535 之间。
func ParseListenAddr(raw string) (ListenAddr, error) {
	trimmed := strings.TrimSpace(raw)
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return ListenAddr{}, fmt.Errorf("%w: invalid mobile listen address %q: %w", ErrInvalidInput, raw, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return ListenAddr{}, fmt.Errorf("%w: invalid mobile listen port %q", ErrInvalidInput, portStr)
	}
	return ListenAddr{val: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}

// String 返回规范化后的 TCP 监听地址文本。
func (a ListenAddr) String() string { return a.val }

// IsZero 报告该监听地址是否为未启用的零值。
func (a ListenAddr) IsZero() bool { return a.val == "" }

// --- 对外领域请求与响应契约（HTTP 与 CLI 单一事实源） ---

// AuthMe 汇报当前访问入口类型（本机控制面或移动端）、登录态及 2FA 可用状态。
type AuthMe struct {
	// MobileMode 为 true 表示通过独立移动端鉴权端口访问，false 表示本机控制面访问。
	MobileMode bool `json:"mobile_mode"`
	// Authenticated 表示当前请求是否已具备有效访问权限。
	Authenticated bool `json:"authenticated"`
	// AllowSummon 表示当前会话是否允许发起召入本机 Agent（room_summon）。
	AllowSummon bool `json:"allow_summon"`
	// TOTPEnabled 表示服务端是否已激活 2FA 验证器自助登录。
	TOTPEnabled bool `json:"totp_enabled"`
	// SessionID 为已认证移动设备的会话唯一标识（未认证或桌面控制面时省略）。
	SessionID SessionID `json:"session_id,omitzero"`
	// Label 为已认证移动设备的可读名称标签。
	Label string `json:"label,omitempty"`
	// AuthMethod 为签发当前会话的认证来源（pair_code 或 totp）。
	AuthMethod AuthMethod `json:"auth_method,omitempty"`
}

// SessionView 展示单台已配对移动设备的只读审计元数据（绝不含令牌明文或哈希）。
type SessionView struct {
	// ID 为设备会话唯一标识符，用于审计与定向吊销。
	ID SessionID `json:"id"`
	// Label 为设备可读名称。
	Label string `json:"label"`
	// AllowSummon 表示该设备是否允许调用 room_summon 召入电脑端 Agent。
	AllowSummon bool `json:"allow_summon"`
	// AuthMethod 为该设备的认证签发来源（pair_code 或 totp）。
	AuthMethod AuthMethod `json:"auth_method"`
	// CreatedAt 为设备首次完成配对登录的 UTC 时间戳。
	CreatedAt time.Time `json:"created_at"`
	// LastSeenAt 为设备最近一次活跃访问的 UTC 时间戳。
	LastSeenAt time.Time `json:"last_seen_at"`
	// ExpiresAt 为该会话的到期失效 UTC 时间戳。
	ExpiresAt time.Time `json:"expires_at"`
}

// Status 汇总移动端入口开启状态、监听地址、活跃设备数、2FA 配置与候选私网访问地址。
type Status struct {
	// Enabled 表示当前守护进程是否已监听移动端独立端口。
	Enabled bool `json:"enabled"`
	// ListenAddr 为当前实际绑定的移动端监听地址（如 127.0.0.1:4319）。
	ListenAddr string `json:"listen_addr,omitempty"`
	// ActiveSessions 为当前未过期的已配对移动设备总数。
	ActiveSessions int `json:"active_sessions"`
	// TOTPEnabled 表示是否已激活 2FA 验证器自助登录。
	TOTPEnabled bool `json:"totp_enabled"`
	// TOTPAllowSummon 表示经 2FA 登录签发的移动会话是否允许召入本机 Agent。
	TOTPAllowSummon bool `json:"totp_allow_summon"`
	// TOTPAccount 为 2FA 验证器中展示的账户标识。
	TOTPAccount string `json:"totp_account,omitempty"`
	// SuggestedURLs 为依据当前监听网卡自动推导的候选局域网/私网访问地址列表。
	SuggestedURLs []string `json:"suggested_urls"`
}

// CreatePairRequest 请求在本机控制面签发一个一次性手机配对码与可选扫码链接。
type CreatePairRequest struct {
	// Label 为预分配给该移动设备的名称标签，留空时回落至默认名称。
	Label string `json:"label,omitempty"`
	// AllowSummon 控制配对后的手机是否允许召入电脑端 Agent，缺省为 true。
	AllowSummon *bool `json:"allow_summon,omitempty"`
	// BaseURL 为可选的移动端基准访问地址（如 Tailscale HTTPS 或局域网地址），用于拼接完整扫码链接。
	BaseURL string `json:"base_url,omitempty"`
}

// CreatePairResponse 返回一次性配对短码、过期时间及可直接生成二维码的完整链接。
type CreatePairResponse struct {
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

// RedeemPairRequest 请求在移动端入口用一次性配对码兑换长期设备会话。
type RedeemPairRequest struct {
	// Code 为用户扫码或手动输入的一次性配对码。
	Code string `json:"code"`
	// Label 为可选的手机端自定义设备名称，非空时覆盖默认标签。
	Label string `json:"label,omitempty"`
}

// VerifyTOTPRequest 请求在移动端入口用 6 位 2FA 动态码自助登录换取设备会话。
type VerifyTOTPRequest struct {
	// Code 为用户手机验证器当前显示的 6 位数字动态码。
	Code string `json:"code"`
	// Label 为可选的设备名称标签。
	Label string `json:"label,omitempty"`
}

// SessionsResponse 包装当前全部有效已配对移动设备的只读列表。
type SessionsResponse struct {
	// Sessions 为按最近活跃时间倒序排列的有效设备列表。
	Sessions []SessionView `json:"sessions"`
}

// TOTPSetupRequest 请求在本机控制面初始化一组待验证的 2FA 密钥与扫码 URI。
type TOTPSetupRequest struct {
	// Account 为可选的验证器账户显示名，留空时回落至主机名或 "owner"。
	Account string `json:"account,omitempty"`
}

// TOTPSetupResponse 返回供桌面端本地渲染二维码的一次性 2FA 初始化参数。
type TOTPSetupResponse struct {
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

// TOTPConfirmRequest 提交验证器当前生成的 6 位动态码以确认激活 2FA 登录能力。
type TOTPConfirmRequest struct {
	// Code 为验证器扫描后生成的 6 位数字动态码。
	Code string `json:"code"`
	// AllowSummon 控制经 2FA 登录签发的设备是否允许召入本机 Agent，缺省为 true。
	AllowSummon *bool `json:"allow_summon,omitempty"`
}

// TOTPStatus 汇报当前 2FA 验证器的启用状态与权限策略。
type TOTPStatus struct {
	// Enabled 表示 2FA 验证器自助登录是否已激活。
	Enabled bool `json:"enabled"`
	// AllowSummon 表示经 2FA 登录的设备是否允许调用 room_summon。
	AllowSummon bool `json:"allow_summon"`
	// Account 为已激活 2FA 关联的账户显示名。
	Account string `json:"account,omitempty"`
}
