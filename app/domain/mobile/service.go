// 本文件集中实现 mobile.Service 的全部对外业务入口方法（会话验证与吊销、一次性配对、
// 2FA 启停与登录、状态汇总及 0600 原子持久化回滚），
// 限流、密码学纯算法与私网地址推导分别委托给独立模块 ratelimit.go、totp.go 与 netaddr.go。
package mobile

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// 移动端会话、配对码、TOTP 步长与防爆破限流的生命周期及容量上界常量。
const (
	// sessionTTL 定义单个已配对移动设备的会话默认有效期（30 天）。
	sessionTTL = 30 * 24 * time.Hour
	// pairCodeTTL 定义一次性扫码配对码的有效时长（5 分钟）。
	pairCodeTTL = 5 * time.Minute
	// pendingTOTPTTL 定义待确认 2FA 密钥在内存中的保留时长（10 分钟）。
	pendingTOTPTTL = 10 * time.Minute
	// maxPendingPairs 限制内存中同时活跃的一次性配对码上限，防止无界膨胀。
	maxPendingPairs = 64
	// rateWindow 定义认证失败计数器的滑动冷却窗口时长（1 分钟）。
	rateWindow = 1 * time.Minute
	// maxAuthFailures 定义单来源在冷却窗口内允许的最大连续失败次数。
	maxAuthFailures = 5
	// mapRebuildThreshold 定义动态映射淘汰后的缩容重建高水位阈值。
	mapRebuildThreshold = 128
	// lastSeenPersistInterval 节流会话最近活跃时间的落盘间隔，避免高频请求写盘。
	lastSeenPersistInterval = 5 * time.Minute
	// totpIssuer 为签发给外部 2FA 验证器的标准发行方标识。
	totpIssuer = "AgentAgora"
	// totpPeriodSeconds 为 RFC 6238 TOTP 标准时间步长（30 秒）。
	totpPeriodSeconds = 30
	// pairAlphabet 为去掉易混淆字符（0/1/I/O）的一次性配对码字符表（32 字符）。
	pairAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// pairCodeLength 为不含连字符的一次性配对码字符长度（50 bit 熵）。
	pairCodeLength = 10
)

// pendingPairRecord 记录内存中尚未兑换的一次性配对码元数据（短码本身作为 pairCodes 映射键）。
type pendingPairRecord struct {
	// label 为该配对码预设的设备标签。
	label string
	// allowSummon 控制兑换后的设备是否具备召入本机 Agent 权限。
	allowSummon bool
	// createdAt 为签发时间戳。
	createdAt time.Time
	// expiresAt 为失效时间戳。
	expiresAt time.Time
}

// totpState 聚合已激活 2FA 验证器的全部内存状态，便于原子快照与落盘失败回滚。
type totpState struct {
	// secret 为已激活的 TOTP Base32 密钥（空串表示未启用）。
	secret string
	// account 为验证器账户显示名。
	account string
	// allowSummon 控制经 2FA 登录签发的设备是否允许召入本机 Agent。
	allowSummon bool
	// lastUsedStep 记录最近一次验签成功的时间片序号以阻止重放。
	lastUsedStep int64
	// enabledAt 记录 2FA 激活时间戳。
	enabledAt time.Time
}

// enabled 报告 2FA 验证器当前是否处于激活状态。
func (t totpState) enabled() bool { return t.secret != "" }

// pendingTOTPRecord 记录内存中待通过 6 位码验证激活的 2FA 初始化凭据。
type pendingTOTPRecord struct {
	// secret 为待确认激活的 Base32 编码 TOTP 密钥。
	secret string
	// account 为用户或主机名推导的验证器账户标签。
	account string
	// expiresAt 为待确认窗口失效时间戳。
	expiresAt time.Time
}

// sessionRecord 记录内存中单台已配对设备的哈希凭据与活跃元数据。
type sessionRecord struct {
	// id 为经铅封的设备会话唯一标识。
	id SessionID
	// label 为可读设备标签。
	label string
	// tokenHash 为 32 字节令牌的十六进制 SHA-256 哈希。
	tokenHash string
	// allowSummon 表示是否允许该会话调用 room_summon。
	allowSummon bool
	// authMethod 记录签发来源（pair_code 或 totp）。
	authMethod AuthMethod
	// createdAt 为会话签发时间。
	createdAt time.Time
	// lastSeenAt 为内存最新访问时间。
	lastSeenAt time.Time
	// lastPersistedAt 为上次将活跃时间落盘的时间戳（用于写盘节流）。
	lastPersistedAt time.Time
	// expiresAt 为会话到期时间。
	expiresAt time.Time
}

// authDisk 定义持久化至 mobile_auth.json 的磁盘快照格式。
type authDisk struct {
	// Version 为持久化结构版本号。
	Version int `json:"version"`
	// TOTP 保存已激活的 2FA 验证器配置（未启用时为空）。
	TOTP *totpDisk `json:"totp,omitempty"`
	// Sessions 保存当前全部有效移动设备的哈希会话记录。
	Sessions []sessionDisk `json:"sessions"`
}

// totpDisk 定义落盘保存的 2FA 验证器密钥、防重放步进与权限策略。
type totpDisk struct {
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

// sessionDisk 定义落盘保存的单条移动设备哈希会话记录。
type sessionDisk struct {
	// ID 为设备会话唯一标识。
	ID string `json:"id"`
	// Label 为设备可读名称。
	Label string `json:"label"`
	// TokenSHA256 为会话令牌的 SHA-256 十六进制哈希。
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

// Service 是移动端鉴权与设备管理领域的唯一核心服务，统筹配对、2FA、限流与原子持久化。
type Service struct {
	// filePath 为 mobile_auth.json 持久化路径，留空时仅驻留内存。
	filePath string
	// now 为构造期注入的时钟源，默认使用 time.Now。
	now func() time.Time
	// persistMu 串行化原子写盘操作，严格位于 mu 锁外层以避免持内存锁执行磁盘 I/O。
	persistMu sync.Mutex
	// mu 保护全部内存态配对码、会话、TOTP 状态与限流桶的并发读写。
	mu sync.Mutex
	// sessions 以设备 ID 为键存储当前已配对移动设备。
	sessions map[string]*sessionRecord
	// pairCodes 以规范配对码为键存储待兑换的一次性配对记录。
	pairCodes map[string]pendingPairRecord
	// limiter 封装单来源认证失败计数与冷却窗口限流逻辑（受 mu 保护）。
	limiter *rateLimiter
	// pendingTOTP 保存尚未完成 6 位码验证激活的临时 2FA 密钥。
	pendingTOTP *pendingTOTPRecord
	// totp 保存已激活的 2FA 验证器完整配置与防重放步进水位。
	totp totpState
	// revokedCh 在任意设备会话被吊销时关闭并重建，用于即时断开在途实时订阅连接。
	revokedCh chan struct{}
}

// NewService 使用默认系统时钟创建移动端鉴权服务，并在 dataDir 存在持久化文件时加载历史状态。
func NewService(dataDir string) (*Service, error) {
	return NewServiceWithClock(dataDir, time.Now)
}

// NewServiceWithClock 使用指定时钟源构造移动端鉴权服务（便于跨层测试推进时间窗口而无需暴露可变字段）。
func NewServiceWithClock(dataDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	filePath := ""
	if strings.TrimSpace(dataDir) != "" {
		filePath = paths.MobileAuthFile(dataDir)
	}
	svc := &Service{
		filePath:  filePath,
		now:       now,
		sessions:  make(map[string]*sessionRecord),
		pairCodes: make(map[string]pendingPairRecord),
		limiter:   newRateLimiter(),
		totp:      totpState{lastUsedStep: -1},
		revokedCh: make(chan struct{}),
	}
	if err := svc.loadFromDisk(); err != nil {
		return nil, err
	}
	return svc, nil
}

// SessionTTL 返回移动端设备会话的默认有效时长，供边缘传输层对齐 Cookie 生命周期。
func (s *Service) SessionTTL() time.Duration {
	return sessionTTL
}

// loadFromDisk 读取并校验 mobile_auth.json，剔除已过期或非法会话并恢复已激活的 2FA 配置。
func (s *Service) loadFromDisk() error {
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
	var disk authDisk
	if err := json.Unmarshal(raw, &disk); err != nil {
		return fmt.Errorf("parse mobile auth store %s: %w", s.filePath, err)
	}

	now := s.now().UTC()
	if disk.TOTP != nil && strings.TrimSpace(disk.TOTP.SecretBase32) != "" {
		if _, decErr := decodeTOTPSecret(disk.TOTP.SecretBase32); decErr != nil {
			return fmt.Errorf("invalid persisted TOTP secret: %w", decErr)
		}
		s.totp = totpState{
			secret:       strings.ToUpper(strings.TrimSpace(disk.TOTP.SecretBase32)),
			account:      sanitizeLabel(disk.TOTP.Account, defaultTOTPAccount()),
			allowSummon:  disk.TOTP.AllowSummon,
			lastUsedStep: disk.TOTP.LastUsedStep,
			enabledAt:    disk.TOTP.EnabledAt,
		}
	}
	for _, item := range disk.Sessions {
		if item.TokenSHA256 == "" || !item.ExpiresAt.After(now) {
			continue
		}
		sid, perr := ParseSessionID(item.ID)
		if perr != nil {
			continue
		}
		method := AuthMethodPairCode
		if item.AuthMethod == string(AuthMethodTOTP) {
			method = AuthMethodTOTP
		}
		s.sessions[sid.String()] = &sessionRecord{
			id:              sid,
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

// LocalAuthMe 在单次持锁内生成本机控制面的完整身份快照（含 2FA 启用态）。
func (s *Service) LocalAuthMe() AuthMe {
	var totpEnabled bool
	lockscope.Do(&s.mu, func() { totpEnabled = s.totp.enabled() })
	return AuthMe{
		MobileMode:    false,
		Authenticated: true,
		AllowSummon:   true,
		TOTPEnabled:   totpEnabled,
	}
}

// verifyToken 在单次持锁内校验令牌哈希、读取 2FA 启用态并在跨过节流窗口时刷新落盘。
func (s *Service) verifyToken(rawToken string) (SessionView, bool, bool) {
	trimmed := strings.TrimSpace(rawToken)
	var incomingBytes []byte
	if trimmed != "" {
		incomingBytes = []byte(hashTokenHex(trimmed))
	}
	now := s.now().UTC()

	var (
		view        SessionView
		matchedOK   bool
		totpEnabled bool
		needPersist bool
	)
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		totpEnabled = s.totp.enabled()
		var matched *sessionRecord
		if len(incomingBytes) > 0 {
			for _, rec := range s.sessions {
				if len(rec.tokenHash) == len(incomingBytes) &&
					subtle.ConstantTimeCompare([]byte(rec.tokenHash), incomingBytes) == 1 &&
					rec.expiresAt.After(now) {
					matched = rec
				}
			}
		}
		if matched == nil {
			return
		}
		matched.lastSeenAt = now
		needPersist = now.Sub(matched.lastPersistedAt) >= lastSeenPersistInterval
		view = matched.view()
		matchedOK = true
	})
	if !matchedOK {
		return SessionView{}, false, totpEnabled
	}

	if needPersist {
		var err error
		lockscope.Do(&s.persistMu, func() { err = s.persistHoldingWriteLock() })
		if err != nil {
			log.Printf("persist mobile session last_seen: %v", err)
		}
	}
	return view, true, totpEnabled
}

// InspectMobileToken 原子校验移动端令牌并同步读取 2FA 启用态，返回无快照撕裂的完整 AuthMe 视图。
func (s *Service) InspectMobileToken(rawToken string) AuthMe {
	view, ok, totpEnabled := s.verifyToken(rawToken)
	if !ok {
		return AuthMe{
			MobileMode:    true,
			Authenticated: false,
			AllowSummon:   false,
			TOTPEnabled:   totpEnabled,
		}
	}
	return authenticatedMobileMe(view, totpEnabled)
}

// authenticatedMobileMe 将已验证移动设备视图与 2FA 状态装配为一致的 AuthMe 响应。
func authenticatedMobileMe(sess SessionView, totpEnabled bool) AuthMe {
	return AuthMe{
		MobileMode:    true,
		Authenticated: true,
		AllowSummon:   sess.AllowSummon,
		TOTPEnabled:   totpEnabled,
		SessionID:     sess.ID,
		Label:         sess.Label,
		AuthMethod:    sess.AuthMethod,
	}
}

// persistHoldingWriteLock 在调用方已持有 persistMu（且未持有 mu）的前提下短锁快照并原子写盘；
// 仅在磁盘替换成功后回写各会话的 lastPersistedAt，避免写盘失败误推进节流水位。
func (s *Service) persistHoldingWriteLock() error {
	if s.filePath == "" {
		return nil
	}

	var (
		snap          authDisk
		persistedSeen map[string]time.Time
	)
	lockscope.Do(&s.mu, func() {
		now := s.now().UTC()
		s.pruneExpiredLocked(now)
		snap = authDisk{
			Version:  1,
			Sessions: make([]sessionDisk, 0, len(s.sessions)),
		}
		if s.totp.enabled() {
			snap.TOTP = &totpDisk{
				SecretBase32: s.totp.secret,
				Account:      s.totp.account,
				AllowSummon:  s.totp.allowSummon,
				LastUsedStep: s.totp.lastUsedStep,
				EnabledAt:    s.totp.enabledAt,
			}
		}
		persistedSeen = make(map[string]time.Time, len(s.sessions))
		for _, rec := range s.sessions {
			persistedSeen[rec.id.String()] = rec.lastSeenAt
			snap.Sessions = append(snap.Sessions, sessionDisk{
				ID:          rec.id.String(),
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
	})

	if err := paths.WriteJSONAtomic(s.filePath, snap, 0o600); err != nil {
		return err
	}

	lockscope.Do(&s.mu, func() {
		for id, ts := range persistedSeen {
			if rec, ok := s.sessions[id]; ok && ts.After(rec.lastPersistedAt) {
				rec.lastPersistedAt = ts
			}
		}
	})
	return nil
}

// pruneExpiredLocked 清理已过期的会话、一次性配对码与限流桶，超阈值时重建映射交还底层内存。
func (s *Service) pruneExpiredLocked(now time.Time) {
	if len(s.sessions) > 0 {
		orig := len(s.sessions)
		for id, rec := range s.sessions {
			if !rec.expiresAt.After(now) {
				delete(s.sessions, id)
			}
		}
		if orig >= mapRebuildThreshold && len(s.sessions)*2 <= orig {
			rebuilt := make(map[string]*sessionRecord, len(s.sessions))
			maps.Copy(rebuilt, s.sessions)
			s.sessions = rebuilt
		}
	}
	for k, rec := range s.pairCodes {
		if !rec.expiresAt.After(now) {
			delete(s.pairCodes, k)
		}
	}
	s.limiter.prune(now)
	if s.pendingTOTP != nil && !s.pendingTOTP.expiresAt.After(now) {
		s.pendingTOTP = nil
	}
}

// CreatePairCode 签发一个 5 分钟有效的一次性配对码，并在提供 BaseURL 时拼接完整扫码地址。
func (s *Service) CreatePairCode(req CreatePairRequest) (CreatePairResponse, error) {
	allowSummon := true
	if req.AllowSummon != nil {
		allowSummon = *req.AllowSummon
	}
	label := sanitizeLabel(req.Label, "我的手机")

	code, err := generatePairCode()
	if err != nil {
		return CreatePairResponse{}, err
	}

	pairURL := ""
	formatted := formatPairCode(code)
	if strings.TrimSpace(req.BaseURL) != "" {
		built, uerr := buildPairURL(req.BaseURL, formatted)
		if uerr != nil {
			return CreatePairResponse{}, uerr
		}
		pairURL = built
	}

	now := s.now().UTC()
	expiresAt := now.Add(pairCodeTTL)

	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		if len(s.pairCodes) >= maxPendingPairs {
			s.evictOldestPairLocked()
		}
		s.pairCodes[code] = pendingPairRecord{
			label:       label,
			allowSummon: allowSummon,
			createdAt:   now,
			expiresAt:   expiresAt,
		}
	})

	return CreatePairResponse{
		Code:        formatted,
		Label:       label,
		AllowSummon: allowSummon,
		ExpiresAt:   expiresAt,
		PairURL:     pairURL,
	}, nil
}

// evictOldestPairLocked 在待兑换配对码达到容量上限时淘汰最早签发的记录。
func (s *Service) evictOldestPairLocked() {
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

// RedeemPairCode 在写事务串行与限流保护下校验并原子消耗一次性配对码，返回一致的 AuthMe 与新签发会话令牌。
func (s *Service) RedeemPairCode(rateKey string, req RedeemPairRequest) (AuthMe, string, error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	now := s.now().UTC()
	var (
		me        AuthMe
		rawToken  string
		sessKey   string
		redeemErr error
	)
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		if err := s.limiter.check(rateKey, now); err != nil {
			redeemErr = err
			return
		}

		parsed, parseErr := parsePairCode(req.Code)
		if parseErr != nil {
			s.limiter.recordFailure(rateKey, now)
			redeemErr = ErrUnauthorized
			return
		}

		rec, ok := s.pairCodes[parsed]
		if !ok || !rec.expiresAt.After(now) {
			delete(s.pairCodes, parsed)
			s.limiter.recordFailure(rateKey, now)
			redeemErr = ErrUnauthorized
			return
		}

		// 一次性配对码命中后立即销毁，防止并发或重复兑换。
		delete(s.pairCodes, parsed)
		s.limiter.reset(rateKey)
		label := sanitizeLabel(req.Label, rec.label)
		sess, tok, err := s.issueSessionLocked(label, rec.allowSummon, AuthMethodPairCode, now)
		if err != nil {
			redeemErr = err
			return
		}
		rawToken = tok
		sessKey = sess.id.String()
		me = authenticatedMobileMe(sess.view(), s.totp.enabled())
	})
	if redeemErr != nil {
		return AuthMe{}, "", redeemErr
	}

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() { delete(s.sessions, sessKey) })
		return AuthMe{}, "", err
	}
	return me, rawToken, nil
}

// StartTOTPSetup 在内存中生成一组 10 分钟有效的待确认 2FA 密钥与标准 otpauth URI。
func (s *Service) StartTOTPSetup(req TOTPSetupRequest) (TOTPSetupResponse, error) {
	account := sanitizeLabel(req.Account, defaultTOTPAccount())
	secretBytes := make([]byte, 20)
	if _, err := rand.Read(secretBytes); err != nil {
		return TOTPSetupResponse{}, fmt.Errorf("generate TOTP secret: %w", err)
	}
	secretB32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secretBytes)
	now := s.now().UTC()
	expiresAt := now.Add(pendingTOTPTTL)

	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		s.pendingTOTP = &pendingTOTPRecord{
			secret:    secretB32,
			account:   account,
			expiresAt: expiresAt,
		}
	})

	return TOTPSetupResponse{
		Secret:     secretB32,
		OTPAuthURI: buildOTPAuthURI(totpIssuer, account, secretB32),
		Issuer:     totpIssuer,
		Account:    account,
		ExpiresAt:  expiresAt,
	}, nil
}

// ConfirmTOTPSetup 在持久化写锁串行保护下校验 6 位动态码并激活 2FA，落盘失败无竞态地回滚内存。
func (s *Service) ConfirmTOTPSetup(req TOTPConfirmRequest) (TOTPStatus, error) {
	code, err := parseTOTPCode(req.Code)
	if err != nil {
		return TOTPStatus{}, err
	}
	allowSummon := true
	if req.AllowSummon != nil {
		allowSummon = *req.AllowSummon
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	now := s.now().UTC()
	var (
		resp        TOTPStatus
		prevTOTP    totpState
		prevPending *pendingTOTPRecord
		confirmErr  error
	)
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		if s.pendingTOTP == nil || !s.pendingTOTP.expiresAt.After(now) {
			s.pendingTOTP = nil
			confirmErr = fmt.Errorf("%w: no pending 2FA setup, start setup first", ErrInvalidInput)
			return
		}
		secretBytes, decErr := decodeTOTPSecret(s.pendingTOTP.secret)
		if decErr != nil {
			confirmErr = decErr
			return
		}
		matchedStep, ok := matchTOTPStep(secretBytes, code, now, -1)
		if !ok {
			confirmErr = fmt.Errorf("%w: invalid 2FA verification code", ErrUnauthorized)
			return
		}
		prevTOTP = s.totp
		prevPending = s.pendingTOTP
		// 记录确认时使用的时间片序号，防止同一 6 位码紧接着被重放登录。
		s.totp = totpState{
			secret:       s.pendingTOTP.secret,
			account:      s.pendingTOTP.account,
			allowSummon:  allowSummon,
			lastUsedStep: matchedStep,
			enabledAt:    now,
		}
		s.pendingTOTP = nil
		resp = TOTPStatus{
			Enabled:     true,
			AllowSummon: s.totp.allowSummon,
			Account:     s.totp.account,
		}
	})
	if confirmErr != nil {
		return TOTPStatus{}, confirmErr
	}

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() {
			s.totp = prevTOTP
			if s.pendingTOTP == nil {
				s.pendingTOTP = prevPending
			}
		})
		return TOTPStatus{}, err
	}
	return resp, nil
}

// DisableTOTP 在持久化写锁串行保护下停用并清除 2FA 密钥，落盘失败无竞态地回滚内存。
func (s *Service) DisableTOTP() (TOTPStatus, error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	var (
		prevPending *pendingTOTPRecord
		prevTOTP    totpState
	)
	lockscope.Do(&s.mu, func() {
		prevPending = s.pendingTOTP
		prevTOTP = s.totp
		s.pendingTOTP = nil
		s.totp = totpState{lastUsedStep: -1}
	})

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() {
			if s.pendingTOTP == nil {
				s.pendingTOTP = prevPending
			}
			s.totp = prevTOTP
		})
		return TOTPStatus{}, err
	}
	return TOTPStatus{Enabled: false}, nil
}

// TOTPStatus 返回当前 2FA 验证器的启用状态与权限配置。
func (s *Service) TOTPStatus() TOTPStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.totp.enabled() {
		return TOTPStatus{Enabled: false}
	}
	return TOTPStatus{
		Enabled:     true,
		AllowSummon: s.totp.allowSummon,
		Account:     s.totp.account,
	}
}

// VerifyTOTPAndLogin 在写事务串行、限流与防重放保护下校验 6 位 2FA 动态码，返回一致的 AuthMe 与新签发会话令牌。
func (s *Service) VerifyTOTPAndLogin(rateKey string, req VerifyTOTPRequest) (AuthMe, string, error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	now := s.now().UTC()
	var (
		me       AuthMe
		rawToken string
		sessKey  string
		prevStep int64
		loginErr error
	)
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		if err := s.limiter.check(rateKey, now); err != nil {
			loginErr = err
			return
		}
		if !s.totp.enabled() {
			loginErr = fmt.Errorf("%w: 2FA authenticator is not enabled", ErrForbidden)
			return
		}
		code, parseErr := parseTOTPCode(req.Code)
		if parseErr != nil {
			s.limiter.recordFailure(rateKey, now)
			loginErr = ErrUnauthorized
			return
		}
		secretBytes, decErr := decodeTOTPSecret(s.totp.secret)
		if decErr != nil {
			loginErr = decErr
			return
		}
		matchedStep, ok := matchTOTPStep(secretBytes, code, now, s.totp.lastUsedStep)
		if !ok {
			s.limiter.recordFailure(rateKey, now)
			loginErr = ErrUnauthorized
			return
		}

		label := sanitizeLabel(req.Label, "2FA 验证设备")
		sess, tok, err := s.issueSessionLocked(label, s.totp.allowSummon, AuthMethodTOTP, now)
		if err != nil {
			loginErr = err
			return
		}
		prevStep = s.totp.lastUsedStep
		s.totp.lastUsedStep = matchedStep
		s.limiter.reset(rateKey)
		rawToken = tok
		sessKey = sess.id.String()
		me = authenticatedMobileMe(sess.view(), true)
	})
	if loginErr != nil {
		return AuthMe{}, "", loginErr
	}

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() {
			delete(s.sessions, sessKey)
			s.totp.lastUsedStep = prevStep
		})
		return AuthMe{}, "", err
	}
	return me, rawToken, nil
}

// AuthenticateToken 使用 SHA-256 与常量时间比对校验会话令牌，并节流刷新设备活跃时间。
func (s *Service) AuthenticateToken(rawToken string) (SessionView, error) {
	view, ok, _ := s.verifyToken(rawToken)
	if !ok {
		return SessionView{}, ErrUnauthorized
	}
	return view, nil
}

// ListSessions 返回按最近活跃时间倒序排列的全部有效已配对移动设备。
func (s *Service) ListSessions() []SessionView {
	now := s.now().UTC()
	var out []SessionView
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		out = make([]SessionView, 0, len(s.sessions))
		for _, rec := range s.sessions {
			out = append(out, rec.view())
		}
	})

	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].LastSeenAt.After(out[j].LastSeenAt)
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out
}

// RevokeSession 在持久化写锁串行保护下按已铅封设备 ID 吊销单个移动设备会话，落盘失败无竞态回滚内存。
func (s *Service) RevokeSession(id SessionID) error {
	if id.IsZero() {
		return fmt.Errorf("%w: mobile session id is required", ErrInvalidInput)
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	key := id.String()
	var (
		prev  *sessionRecord
		found bool
	)
	lockscope.Do(&s.mu, func() {
		prev, found = s.sessions[key]
		if found {
			delete(s.sessions, key)
		}
	})
	if !found {
		return ErrNotFound
	}

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() { s.sessions[key] = prev })
		return err
	}
	lockscope.Do(&s.mu, s.notifyRevokeLocked)
	return nil
}

// RevokeAllSessions 在持久化写锁串行保护下吊销全部已配对移动设备会话，落盘失败无竞态回滚内存。
func (s *Service) RevokeAllSessions() (int, error) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	var (
		prev  map[string]*sessionRecord
		count int
	)
	lockscope.Do(&s.mu, func() {
		prev = s.sessions
		count = len(prev)
		s.sessions = make(map[string]*sessionRecord)
	})

	if err := s.persistHoldingWriteLock(); err != nil {
		lockscope.Do(&s.mu, func() { maps.Copy(s.sessions, prev) })
		return 0, err
	}
	if count > 0 {
		lockscope.Do(&s.mu, s.notifyRevokeLocked)
	}
	return count, nil
}

// notifyRevokeLocked 广播一次会话吊销事件并重建通道，唤醒正在监听的移动端 SSE 连接（调用方需已持有 mu）。
func (s *Service) notifyRevokeLocked() {
	close(s.revokedCh)
	s.revokedCh = make(chan struct{})
}

// WatchSession 在单次持锁内原子判定指定会话是否仍活跃并返回对应吊销广播通道，消除检查与订阅间的丢唤醒竞态。
func (s *Service) WatchSession(id SessionID) (<-chan struct{}, bool) {
	if id.IsZero() {
		return nil, false
	}
	now := s.now().UTC()
	var (
		ch     <-chan struct{}
		active bool
	)
	lockscope.Do(&s.mu, func() {
		rec, ok := s.sessions[id.String()]
		if !ok || !rec.expiresAt.After(now) {
			return
		}
		ch = s.revokedCh
		active = true
	})
	if !active {
		return nil, false
	}
	return ch, true
}

// Status 依据已铅封的移动端监听地址汇总启用状态、活跃设备数、2FA 配置与候选访问 URL。
func (s *Service) Status(listenAddr ListenAddr) Status {
	now := s.now().UTC()
	var (
		active   int
		totpSnap totpState
	)
	lockscope.Do(&s.mu, func() {
		s.pruneExpiredLocked(now)
		active = len(s.sessions)
		totpSnap = s.totp
	})

	enabled := !listenAddr.IsZero()
	suggested := []string{}
	if enabled {
		suggested = detectCandidateURLs(listenAddr.String())
	}
	return Status{
		Enabled:         enabled,
		ListenAddr:      listenAddr.String(),
		ActiveSessions:  active,
		TOTPEnabled:     totpSnap.enabled(),
		TOTPAllowSummon: totpSnap.allowSummon,
		TOTPAccount:     totpSnap.account,
		SuggestedURLs:   suggested,
	}
}

// issueSessionLocked 生成高熵随机设备令牌与已铅封会话 ID 并写入内存会话表（调用方需已持有 mu）。
func (s *Service) issueSessionLocked(label string, allowSummon bool, method AuthMethod, now time.Time) (*sessionRecord, string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, "", fmt.Errorf("generate session token: %w", err)
	}
	idBytes := make([]byte, 6)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, "", fmt.Errorf("generate session id: %w", err)
	}
	rawToken := hex.EncodeToString(tokenBytes)
	sid := SessionID{val: hex.EncodeToString(idBytes)}
	rec := &sessionRecord{
		id:              sid,
		label:           label,
		tokenHash:       hashTokenHex(rawToken),
		allowSummon:     allowSummon,
		authMethod:      method,
		createdAt:       now,
		lastSeenAt:      now,
		lastPersistedAt: now,
		expiresAt:       now.Add(sessionTTL),
	}
	s.sessions[sid.String()] = rec
	return rec, rawToken, nil
}

// view 将内部会话记录投影为不包含凭据的只读外部视图。
func (r *sessionRecord) view() SessionView {
	return SessionView{
		ID:          r.id,
		Label:       r.label,
		AllowSummon: r.allowSummon,
		AuthMethod:  r.authMethod,
		CreatedAt:   r.createdAt,
		LastSeenAt:  r.lastSeenAt,
		ExpiresAt:   r.expiresAt,
	}
}
