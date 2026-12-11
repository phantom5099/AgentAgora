// Package httpapi 的本地回环守护进程发现、按需后台自启、断线自愈 HTTP 客户端与 SSE 实时尾随实现。
package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/app/platform/proc"
)

// maxClientResponseBytes 限制非流式守护响应体的最大读取字节数（16 MiB），防止异常大响应耗尽客户端内存。
const maxClientResponseBytes = 16 << 20

// RemoteError 保留本地守护进程返回的 HTTP 状态码与结构化错误文案。
type RemoteError struct {
	// StatusCode 为守护进程返回的 HTTP 状态码。
	StatusCode int
	// Message 为服务端解析出的错误消息正文。
	Message string
}

// Error 实现 error 接口，返回守护进程的结构化错误描述。
func (e *RemoteError) Error() string { return e.Message }

// Client 负责与本地回环 AgentAgora 守护进程通信，并支持在守护重启后按需自动重连自愈。
type Client struct {
	// mu 保护 baseURL 与 autoHeal 回调的并发读写。
	mu sync.RWMutex
	// baseURL 为当前连接的守护进程回环基础地址（无末尾斜杠）。
	baseURL string
	// autoHeal 为拨号失败时触发的守护进程重发现/自启恢复钩子。
	autoHeal func(ctx context.Context) (string, error)
	// httpClient 为常规短时 JSON API 请求客户端（15s 超时）。
	httpClient *http.Client
	// summonClient 为跨宿主召入长时请求客户端（60s 超时）。
	summonClient *http.Client
	// waitClient 为长轮询 room_wait 与 SSE 尾随流专用客户端（无客户端超时，由 ctx 控制）。
	waitClient *http.Client
}

// noRedirect 禁止本地回环 RPC 客户端自动跟随 3xx 重定向，防止 DELETE/POST 被静默降级为 GET 掩盖路径错误。
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewClient 构造指向指定 baseURL 的本地回环 HTTP 客户端。
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL:      strings.TrimRight(baseURL, "/"),
		httpClient:   &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect},
		summonClient: &http.Client{Timeout: 60 * time.Second, CheckRedirect: noRedirect},
		waitClient:   &http.Client{Timeout: 0, CheckRedirect: noRedirect},
	}
}

// BaseURL 线程安全地返回当前生效的守护进程回环基础地址。
func (c *Client) BaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

// SetAutoHeal 注册在回环拨号遇到失活守护进程时调用的自愈恢复钩子。
func (c *Client) SetAutoHeal(fn func(ctx context.Context) (string, error)) {
	c.mu.Lock()
	c.autoHeal = fn
	c.mu.Unlock()
}

// DiscoverClient 按显式 URL、daemon.json 与默认回环端口顺序探测已运行的本地守护进程，不触发后台拉起。
func DiscoverClient(ctx context.Context, dataDir, explicitURL string) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if explicitURL != "" {
		cli := NewClient(explicitURL)
		if err := cli.Health(ctx); err != nil {
			return nil, fmt.Errorf("connect to daemon %s: %w", explicitURL, err)
		}
		return cli, nil
	}

	if dataDir != "" {
		if info, err := paths.ReadDaemonInfo(dataDir); err == nil {
			cli := NewClient(info.BaseURL())
			if err := probeHealth(ctx, cli, 1500*time.Millisecond); err == nil {
				return cli, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
	}

	defaultURL := fmt.Sprintf("http://%s:%d", paths.DefaultHost, paths.DefaultPort)
	cli := NewClient(defaultURL)
	if err := probeHealth(ctx, cli, 1500*time.Millisecond); err == nil {
		return cli, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("agentagora daemon is not running")
}

// probeHealth 在限定短超时窗口内探测指定守护客户端的健康检查接口。
func probeHealth(ctx context.Context, cli *Client, timeout time.Duration) error {
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return cli.Health(hctx)
}

// EnsureDaemon 发现已运行的本地守护进程，或在未指定显式 URL 时透明后台自启、装配断线自愈钩子，
// 并尽力同步当前进程的白名单宿主环境变量（非取消错误仅告警不阻断，ctx 取消则立即返回）。
func EnsureDaemon(ctx context.Context, dataDir, explicitURL string, port int) (*Client, error) {
	cli, err := ensureDaemonOnce(ctx, dataDir, explicitURL, port)
	if err != nil {
		return nil, err
	}
	if explicitURL == "" {
		cli.SetAutoHeal(func(hctx context.Context) (string, error) {
			healed, err := ensureDaemonOnce(hctx, dataDir, "", port)
			if err != nil {
				return "", err
			}
			return healed.BaseURL(), nil
		})
	}
	if err := cli.SyncAmbientEnv(ctx); err != nil {
		return nil, err
	}
	return cli, nil
}

// ensureDaemonOnce 执行单次守护发现；若未运行则拉起脱离父会话的后台 serve 子进程并轮询等待就绪。
func ensureDaemonOnce(ctx context.Context, dataDir, explicitURL string, port int) (*Client, error) {
	cli, discErr := DiscoverClient(ctx, dataDir, explicitURL)
	if discErr == nil {
		return cli, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if explicitURL != "" {
		return nil, discErr
	}
	if err := paths.EnsureDir(dataDir); err != nil {
		return nil, err
	}
	if port <= 0 {
		port = paths.DefaultPort
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}
	args := []string{"serve", "--port", strconv.Itoa(port), "--data-dir", dataDir}
	if _, err := proc.StartDetached(exe, args, paths.DaemonLogFile(dataDir)); err != nil {
		return nil, fmt.Errorf("auto-start daemon: %w", err)
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cli, err := DiscoverClient(ctx, dataDir, ""); err == nil {
			return cli, nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, fmt.Errorf("timed out waiting for agentagora daemon to start (check %s)", paths.DaemonLogFile(dataDir))
}

// doJSON 发送带上限保护的 JSON 请求并在 TCP 拨号失败时执行一次自愈重试，确保归还 Keep-Alive 连接。
func (c *Client) doJSON(ctx context.Context, httpCli *http.Client, method, path string, reqBody any, respBody any) error {
	var rawReq []byte
	if reqBody != nil {
		var err error
		rawReq, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}

	attempt := func() (*http.Response, error) {
		var bodyReader io.Reader
		if rawReq != nil {
			bodyReader = bytes.NewReader(rawReq)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL()+path, bodyReader)
		if err != nil {
			return nil, err
		}
		if rawReq != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return httpCli.Do(req)
	}

	resp, err := attempt()
	// 仅在底层 TCP 拨号失败（请求字节尚未发出）时触发自愈重试，防止超时重发造成写操作副作用重复。
	if err != nil && ctx.Err() == nil && isDialFailure(err) {
		c.mu.RLock()
		heal := c.autoHeal
		c.mu.RUnlock()
		if heal != nil {
			newURL, herr := heal(ctx)
			if herr == nil && newURL != "" {
				c.mu.Lock()
				c.baseURL = strings.TrimRight(newURL, "/")
				c.mu.Unlock()
				resp, err = attempt()
			} else if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxClientResponseBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxClientResponseBytes {
		return fmt.Errorf("daemon response exceeds %d bytes", maxClientResponseBytes)
	}
	if resp.StatusCode >= 300 {
		var ae apiError
		if json.Unmarshal(data, &ae) == nil && ae.Error != "" {
			return &RemoteError{StatusCode: resp.StatusCode, Message: ae.Error}
		}
		return &RemoteError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data))),
		}
	}
	if respBody != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respBody); err != nil {
			return fmt.Errorf("decode daemon response: %w", err)
		}
	}
	return nil
}

// isDialFailure 判断网络错误是否源自 TCP 建连阶段（Op == "dial"），用以界定可安全重试的断连边界。
func isDialFailure(err error) bool {
	var netOp *net.OpError
	return errors.As(err, &netOp) && netOp.Op == "dial"
}

// callPost 封装泛型 JSON POST RPC 调用，复用统一请求编解码与错误映射逻辑。
func callPost[Req, Resp any](ctx context.Context, c *Client, httpCli *http.Client, path string, req Req) (Resp, error) {
	var out Resp
	err := c.doJSON(ctx, httpCli, http.MethodPost, path, req, &out)
	return out, err
}

// callGet 封装泛型 JSON GET 请求，用于拉取守护进程状态与驱动列表等只读数据。
func callGet[Resp any](ctx context.Context, c *Client, path string) (Resp, error) {
	var out Resp
	err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &out)
	return out, err
}

// Health 调用守护进程存活检查接口验证本地连接可用性。
func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodGet, "/api/v1/health", nil, nil)
}

// Status 查询本地守护进程的详细运行指标与开放房间列表。
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	return callGet[StatusResponse](ctx, c, "/api/v1/status")
}

// Stop 请求本地守护进程执行优雅停机。
func (c *Client) Stop(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/shutdown", nil, nil)
}

// ListDrivers 查询守护进程当前感知的全部驱动声明及就绪探测结果。
func (c *Client) ListDrivers(ctx context.Context) (harness.ListDriversResponse, error) {
	return callGet[harness.ListDriversResponse](ctx, c, "/api/v1/drivers")
}

// SyncEnv 将白名单宿主环境变量同步至本地守护进程；映射为空时直接跳过网络调用。
func (c *Client) SyncEnv(ctx context.Context, env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/env/sync", harness.SyncEnvRequest{Env: env}, nil)
}

// SyncAmbientEnv 采集当前进程的白名单宿主环境变量并尽力推送至守护进程：
// 上下文取消时原样返回取消错误，非取消类通信失败仅向 stderr 输出告警而不阻断主流程。
func (c *Client) SyncAmbientEnv(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	env := harness.CollectAmbientEnv()
	if len(env) == 0 {
		return nil
	}
	if err := c.SyncEnv(ctx, env); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		fmt.Fprintf(os.Stderr, "warning: ambient env sync skipped: %v\n", err)
	}
	return nil
}

// List 调用房间列表接口按条件检索协作房间。
func (c *Client) List(ctx context.Context, req room.ListRequest) (room.ListResponse, error) {
	return callPost[room.ListRequest, room.ListResponse](ctx, c, c.httpClient, "/api/v1/rooms/list", req)
}

// Join 调用入房接口加入、创建或重开指定协作房间。
func (c *Client) Join(ctx context.Context, req room.JoinRequest) (room.JoinResponse, error) {
	return callPost[room.JoinRequest, room.JoinResponse](ctx, c, c.httpClient, "/api/v1/rooms/join", req)
}

// Leave 调用离房接口将指定成员从房间在线列表中退出。
func (c *Client) Leave(ctx context.Context, req room.LeaveRequest) (room.LeaveResponse, error) {
	return callPost[room.LeaveRequest, room.LeaveResponse](ctx, c, c.httpClient, "/api/v1/rooms/leave", req)
}

// Close 调用关房接口非破坏性地归档指定协作房间。
func (c *Client) Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error) {
	return callPost[room.CloseRequest, room.CloseResponse](ctx, c, c.httpClient, "/api/v1/rooms/close", req)
}

// CloseInactive 调用批量清理接口归档所有已闲置的开放房间。
func (c *Client) CloseInactive(ctx context.Context) (room.CloseInactiveResponse, error) {
	var out room.CloseInactiveResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/close-inactive", nil, &out)
	return out, err
}

// Who 调用成员查询接口获取指定房间的成员状态列表。
func (c *Client) Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error) {
	return callPost[room.WhoRequest, room.WhoResponse](ctx, c, c.httpClient, "/api/v1/rooms/who", req)
}

// Detail 调用房间详情接口获取房间的完整成员、黑板与分页消息快照。
func (c *Client) Detail(ctx context.Context, req room.DetailRequest) (room.DetailResponse, error) {
	return callPost[room.DetailRequest, room.DetailResponse](ctx, c, c.httpClient, "/api/v1/rooms/detail", req)
}

// Post 调用发帖接口向房间发送消息并获取各目标成员的投递回执。
func (c *Client) Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error) {
	return callPost[room.PostRequest, room.PostResponse](ctx, c, c.httpClient, "/api/v1/rooms/post", req)
}

// Read 调用增量读取接口拉取未读消息并推进已读游标。
func (c *Client) Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error) {
	return callPost[room.ReadRequest, room.ReadResponse](ctx, c, c.httpClient, "/api/v1/rooms/read", req)
}

// Wait 使用无超时客户端发起长轮询等待，直至有新消息到达、房间关闭或上下文取消。
func (c *Client) Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error) {
	return callPost[room.WaitRequest, room.WaitResponse](ctx, c, c.waitClient, "/api/v1/rooms/wait", req)
}

// State 调用共享黑板接口读取、更新或删除房间结构化键值状态。
func (c *Client) State(ctx context.Context, req room.StateRequest) (room.StateResponse, error) {
	return callPost[room.StateRequest, room.StateResponse](ctx, c, c.httpClient, "/api/v1/rooms/state", req)
}

// Resume 调用恢复接口解除指定房间的循环熔断暂停状态。
func (c *Client) Resume(ctx context.Context, req room.ResumeRequest) (room.ResumeResponse, error) {
	return callPost[room.ResumeRequest, room.ResumeResponse](ctx, c, c.httpClient, "/api/v1/rooms/resume", req)
}

// Summon 使用长超时客户端调用跨宿主召入接口，等待外部预检与同步会话启动握手完成。
func (c *Client) Summon(ctx context.Context, req room.SummonRequest) (room.SummonResponse, error) {
	return callPost[room.SummonRequest, room.SummonResponse](ctx, c, c.summonClient, "/api/v1/rooms/summon", req)
}

// DisconnectSession 通知守护进程注销指定 MCP 会话的全部在线成员绑定。
func (c *Client) DisconnectSession(ctx context.Context, sessionID string) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/sessions/disconnect", disconnectSessionRequest{SessionID: sessionID}, nil)
}

// MobileStatus 查询守护进程独立移动端入口的启用状态、监听地址、活跃设备数与 2FA 状态。
func (c *Client) MobileStatus(ctx context.Context) (mobile.Status, error) {
	return callGet[mobile.Status](ctx, c, "/api/v1/mobile/status")
}

// MobileCreatePair 向本机控制面请求签发一次性手机配对码及可选完整扫码链接。
func (c *Client) MobileCreatePair(ctx context.Context, req mobile.CreatePairRequest) (mobile.CreatePairResponse, error) {
	return callPost[mobile.CreatePairRequest, mobile.CreatePairResponse](ctx, c, c.httpClient, "/api/v1/mobile/pair", req)
}

// MobileListSessions 查询当前全部有效已配对移动设备的只读列表。
func (c *Client) MobileListSessions(ctx context.Context) (mobile.SessionsResponse, error) {
	return callGet[mobile.SessionsResponse](ctx, c, "/api/v1/mobile/sessions")
}

// MobileRevokeSession 使用已铅封会话 ID 定向吊销指定移动设备会话，拦截零值避免命中批量吊销路径。
func (c *Client) MobileRevokeSession(ctx context.Context, id mobile.SessionID) error {
	if id.IsZero() {
		return fmt.Errorf("%w: mobile session id is required", mobile.ErrInvalidInput)
	}
	return c.doJSON(ctx, c.httpClient, http.MethodDelete, "/api/v1/mobile/sessions/"+url.PathEscape(id.String()), nil, nil)
}

// MobileRevokeAllSessions 一键吊销全部已配对移动设备会话并返回吊销数量。
func (c *Client) MobileRevokeAllSessions(ctx context.Context) (int, error) {
	var resp struct {
		// RevokedCount 为本次吊销的设备会话数量。
		RevokedCount int `json:"revoked_count"`
	}
	if err := c.doJSON(ctx, c.httpClient, http.MethodDelete, "/api/v1/mobile/sessions", nil, &resp); err != nil {
		return 0, err
	}
	return resp.RevokedCount, nil
}

// MobileTOTPStatus 查询 2FA 验证器自助登录的启用状态与权限配置。
func (c *Client) MobileTOTPStatus(ctx context.Context) (mobile.TOTPStatus, error) {
	return callGet[mobile.TOTPStatus](ctx, c, "/api/v1/mobile/totp")
}

// MobileTOTPSetup 启动 2FA 验证器绑定流程并返回一次性初始化密钥与 otpauth URI。
func (c *Client) MobileTOTPSetup(ctx context.Context, req mobile.TOTPSetupRequest) (mobile.TOTPSetupResponse, error) {
	return callPost[mobile.TOTPSetupRequest, mobile.TOTPSetupResponse](ctx, c, c.httpClient, "/api/v1/mobile/totp/setup", req)
}

// MobileTOTPConfirm 提交验证器生成的 6 位动态码以确认激活 2FA 登录能力。
func (c *Client) MobileTOTPConfirm(ctx context.Context, req mobile.TOTPConfirmRequest) (mobile.TOTPStatus, error) {
	return callPost[mobile.TOTPConfirmRequest, mobile.TOTPStatus](ctx, c, c.httpClient, "/api/v1/mobile/totp/confirm", req)
}

// MobileTOTPDisable 停用并清除持久化的 2FA 验证器密钥。
func (c *Client) MobileTOTPDisable(ctx context.Context) (mobile.TOTPStatus, error) {
	var resp mobile.TOTPStatus
	if err := c.doJSON(ctx, c.httpClient, http.MethodDelete, "/api/v1/mobile/totp", nil, &resp); err != nil {
		return mobile.TOTPStatus{}, err
	}
	return resp, nil
}

// Tail 通过 SSE 实时订阅并流式回调房间消息，直至上下文取消或连接断开。
func (c *Client) Tail(ctx context.Context, roomName string, onMsg func(room.Message)) error {
	endpoint := c.BaseURL() + "/api/v1/events"
	if strings.TrimSpace(roomName) != "" {
		rn, err := room.ParseRoomName(roomName)
		if err != nil {
			return err
		}
		endpoint += "?room=" + url.QueryEscape(rn.String())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.waitClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("tail HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	curEvent := ""
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			curEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		if curEvent != "" && curEvent != "message" {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var msg room.Message
		if err := json.Unmarshal([]byte(payload), &msg); err == nil && msg.Seq > 0 {
			onMsg(msg)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}
