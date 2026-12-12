// Package httpapi 的移动端 HTTP 鉴权中间件、HttpOnly Cookie 传输编解码与双端口路由处理器实现。
// 纯业务规则（一次性配对码、RFC 6238 TOTP、限流防爆破与 0600 原子持久化）统一归属 app/domain/mobile。
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/phantom5099/AgentAgora/app/domain/mobile"
)

// mobileSessionCookieName 是独立移动端入口签发的 HttpOnly 会话 Cookie 名称。
const mobileSessionCookieName = "agora_mobile_session"

// mobileSessionCtxKey 用于在受鉴权移动端请求上下文中传递已验证的设备会话视图。
type mobileSessionCtxKey struct{}

// withMobileSession 将已认证的移动设备会话写入请求上下文。
func withMobileSession(ctx context.Context, sess mobile.SessionView) context.Context {
	return context.WithValue(ctx, mobileSessionCtxKey{}, sess)
}

// mobileSessionFromContext 从请求上下文读取已认证的移动设备会话视图。
func mobileSessionFromContext(ctx context.Context) (mobile.SessionView, bool) {
	sess, ok := ctx.Value(mobileSessionCtxKey{}).(mobile.SessionView)
	return sess, ok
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
func (s *Server) setMobileSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     mobileSessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(s.mobiles.SessionTTL().Seconds()),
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

// withMobileService 统一施加禁止缓存响应头并校验移动端领域服务是否已装配。
func (s *Server) withMobileService(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if s.mobiles == nil {
			writeErr(w, errors.New("mobile auth service unavailable"))
			return
		}
		next(w, r)
	}
}

// requireMobileAuth 校验独立移动端端口请求的 HttpOnly 会话 Cookie，失败默认拒绝返回 401。
func (s *Server) requireMobileAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.mobiles == nil {
			writeErr(w, errors.New("mobile auth service unavailable"))
			return
		}
		ck, err := r.Cookie(mobileSessionCookieName)
		if err != nil {
			writeErr(w, mobile.ErrUnauthorized)
			return
		}
		sess, err := s.mobiles.AuthenticateToken(ck.Value)
		if err != nil {
			writeErr(w, err)
			return
		}
		next(w, r.WithContext(withMobileSession(r.Context(), sess)))
	}
}

// requireMobileSummonAuth 在基础移动端会话鉴权之上追加校验 allow_summon 设备级权限。
func (s *Server) requireMobileSummonAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireMobileAuth(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := mobileSessionFromContext(r.Context())
		if !ok || !sess.AllowSummon {
			writeErr(w, fmt.Errorf("%w: this mobile device is not authorized to summon agents", mobile.ErrForbidden))
			return
		}
		next(w, r)
	})
}

// handleSyncPost 将无 context 同步业务方法包装为统一 JSON POST 处理器，复用解码、错误映射与编码逻辑。
func handleSyncPost[Req, Resp any](fn func(Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := decodeJSON(w, r, &req); err != nil {
			writeErr(w, err)
			return
		}
		resp, err := fn(req)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleMobileLogin 封装移动端登录端点（一次性配对码兑换与 2FA 动态码验证）的解码、限流键提取与 Cookie 下发流程。
func handleMobileLogin[Req any](s *Server, fn func(string, Req) (mobile.AuthMe, string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := decodeJSON(w, r, &req); err != nil {
			writeErr(w, err)
			return
		}
		me, token, err := fn(rateLimitKeyFromRequest(r), req)
		if err != nil {
			writeErr(w, err)
			return
		}
		s.setMobileSessionCookie(w, r, token)
		writeJSON(w, http.StatusOK, me)
	}
}

// handleLocalAuthMe 在本机控制面端口响应前端身份探测，始终返回非移动模式且具备完整本机权限。
func (s *Server) handleLocalAuthMe(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.mobiles == nil {
		writeJSON(w, http.StatusOK, mobile.AuthMe{Authenticated: true, AllowSummon: true})
		return
	}
	writeJSON(w, http.StatusOK, s.mobiles.LocalAuthMe())
}

// handleMobileAuthMe 在移动端端口响应前端身份探测，经领域单锁深方法一次返回一致的登录态与 2FA 视图。
func (s *Server) handleMobileAuthMe(w http.ResponseWriter, r *http.Request) {
	rawToken := ""
	if ck, err := r.Cookie(mobileSessionCookieName); err == nil {
		rawToken = ck.Value
	}
	writeJSON(w, http.StatusOK, s.mobiles.InspectMobileToken(rawToken))
}

// handleMobileLogout 先吊销服务端移动设备会话，确认持久化成功后再清除客户端浏览器中的会话 Cookie。
func (s *Server) handleMobileLogout(w http.ResponseWriter, r *http.Request) {
	if sess, ok := mobileSessionFromContext(r.Context()); ok {
		if err := s.mobiles.RevokeSession(sess.ID); err != nil && !errors.Is(err, mobile.ErrNotFound) {
			writeErr(w, err)
			return
		}
	}
	clearMobileSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleMobileStatus 仅在本机控制面汇报移动端监听状态、活跃设备数、2FA 配置及局域网候选地址。
func (s *Server) handleMobileStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.mobiles.Status(s.mobileListenAddr()))
}

// handleMobileListSessions 仅在本机控制面列出全部有效已配对移动设备元数据。
func (s *Server) handleMobileListSessions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, mobile.SessionsResponse{Sessions: s.mobiles.ListSessions()})
}

// handleMobileRevokeSession 仅在本机控制面校验会话 ID 边界后定向吊销指定移动设备。
func (s *Server) handleMobileRevokeSession(w http.ResponseWriter, r *http.Request) {
	sid, err := mobile.ParseSessionID(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.mobiles.RevokeSession(sid); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// handleMobileRevokeAllSessions 仅在本机控制面一键吊销全部已配对移动设备。
func (s *Server) handleMobileRevokeAllSessions(w http.ResponseWriter, _ *http.Request) {
	count, err := s.mobiles.RevokeAllSessions()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked_count": count})
}

// handleMobileTOTPStatus 仅在本机控制面查询当前 2FA 验证器启用状态。
func (s *Server) handleMobileTOTPStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.mobiles.TOTPStatus())
}

// handleMobileTOTPDisable 仅在本机控制面停用并清除持久化的 2FA 密钥。
func (s *Server) handleMobileTOTPDisable(w http.ResponseWriter, _ *http.Request) {
	resp, err := s.mobiles.DisableTOTP()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
