// 本文件实现零状态的密码学与协议纯函数：RFC 6238 TOTP 动态码计算与防重放步进比对、
// otpauth URI 构造、一次性配对码生成与校验链接拼接、令牌 SHA-256 摘要及标签清洗。
package mobile

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// generatePairCode 使用加密随机源生成无易混淆字符的规范化一次性配对码。
func generatePairCode() (string, error) {
	buf := make([]byte, pairCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate pair code: %w", err)
	}
	var b strings.Builder
	b.Grow(pairCodeLength)
	for _, v := range buf {
		b.WriteByte(pairAlphabet[int(v)%len(pairAlphabet)])
	}
	return b.String(), nil
}

// parsePairCode 清洗并校验一次性配对码格式（支持带连字符与空白输入），返回规范化大写短码。
func parsePairCode(raw string) (string, error) {
	cleaned := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""), " ", ""))
	if len(cleaned) != pairCodeLength {
		return "", fmt.Errorf("%w: pair code must be %d characters", ErrInvalidInput, pairCodeLength)
	}
	for i := range len(cleaned) {
		if !strings.ContainsRune(pairAlphabet, rune(cleaned[i])) {
			return "", fmt.Errorf("%w: pair code contains invalid character", ErrInvalidInput)
		}
	}
	return cleaned, nil
}

// formatPairCode 将 10 位规范化配对码格式化为带连字符分组的可读文本（如 XXXXX-XXXXX）。
func formatPairCode(raw string) string {
	return raw[:5] + "-" + raw[5:]
}

// parseTOTPCode 去除空白与连字符分隔后校验输入是否为严格 6 位十进制数字。
func parseTOTPCode(raw string) (string, error) {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(raw), " ", ""), "-", "")
	if len(cleaned) != 6 {
		return "", fmt.Errorf("%w: 2FA code must be 6 digits", ErrInvalidInput)
	}
	for i := range len(cleaned) {
		if cleaned[i] < '0' || cleaned[i] > '9' {
			return "", fmt.Errorf("%w: 2FA code must contain only digits", ErrInvalidInput)
		}
	}
	return cleaned, nil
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
		return nil, fmt.Errorf("%w: invalid TOTP secret", ErrInvalidInput)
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
	curStep := now.Unix() / totpPeriodSeconds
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
	q.Set("period", strconv.Itoa(totpPeriodSeconds))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// buildPairURL 校验基准地址协议与主机名并安全附加一次性配对参数 ?pair=。
func buildPairURL(rawBaseURL, formattedCode string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return "", fmt.Errorf("%w: invalid base_url: %w", ErrInvalidInput, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("%w: base_url must use http:// or https:// with host", ErrInvalidInput)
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
