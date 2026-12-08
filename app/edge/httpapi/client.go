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
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/app/platform/proc"
)

const maxClientResponseBytes = 16 << 20

// RemoteError preserves the daemon HTTP status code alongside its structured error message.
type RemoteError struct {
	StatusCode int
	Message    string
}

func (e *RemoteError) Error() string { return e.Message }

// Client communicates with the local loopback AgentAgora daemon and self-heals across restarts.
type Client struct {
	mu           sync.RWMutex
	baseURL      string
	autoHeal     func(ctx context.Context) (string, error)
	httpClient   *http.Client
	summonClient *http.Client
	waitClient   *http.Client
}

// NewClient constructs a loopback HTTP client targeting baseURL.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL:      strings.TrimRight(baseURL, "/"),
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		summonClient: &http.Client{Timeout: 60 * time.Second},
		waitClient:   &http.Client{Timeout: 0},
	}
}

func (c *Client) BaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

// SetAutoHeal registers a recovery hook invoked when loopback requests hit a dead daemon.
func (c *Client) SetAutoHeal(fn func(ctx context.Context) (string, error)) {
	c.mu.Lock()
	c.autoHeal = fn
	c.mu.Unlock()
}

// DiscoverClient connects to an already-running local daemon without spawning a new process.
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

func probeHealth(ctx context.Context, cli *Client, timeout time.Duration) error {
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return cli.Health(hctx)
}

// EnsureDaemon discovers a running daemon or transparently auto-starts one in the background.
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
	return cli, nil
}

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
	if _, err := proc.StartDetached(exe, args, "", nil, paths.DaemonLogFile(dataDir)); err != nil {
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
	// Only auto-heal when TCP dial to the daemon itself failed (request bytes were never sent),
	// preventing duplicate side effects on client-side HTTP timeouts.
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
	if resp.StatusCode >= 400 {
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

func isDialFailure(err error) bool {
	var netOp *net.OpError
	return errors.As(err, &netOp) && netOp.Op == "dial"
}

func callPost[Req, Resp any](ctx context.Context, c *Client, httpCli *http.Client, path string, req Req) (Resp, error) {
	var out Resp
	err := c.doJSON(ctx, httpCli, http.MethodPost, path, req, &out)
	return out, err
}

func callGet[Resp any](ctx context.Context, c *Client, path string) (Resp, error) {
	var out Resp
	err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodGet, "/api/v1/health", nil, nil)
}

func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	return callGet[StatusResponse](ctx, c, "/api/v1/status")
}

func (c *Client) Stop(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/shutdown", nil, nil)
}

func (c *Client) ListDrivers(ctx context.Context) (harness.ListDriversResponse, error) {
	return callGet[harness.ListDriversResponse](ctx, c, "/api/v1/drivers")
}

func (c *Client) SyncEnv(ctx context.Context, env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/env/sync", harness.SyncEnvRequest{Env: env}, nil)
}

func (c *Client) List(ctx context.Context, req room.ListRequest) (room.ListResponse, error) {
	return callPost[room.ListRequest, room.ListResponse](ctx, c, c.httpClient, "/api/v1/rooms/list", req)
}

func (c *Client) Join(ctx context.Context, req room.JoinRequest) (room.JoinResponse, error) {
	return callPost[room.JoinRequest, room.JoinResponse](ctx, c, c.httpClient, "/api/v1/rooms/join", req)
}

func (c *Client) Leave(ctx context.Context, req room.LeaveRequest) (room.LeaveResponse, error) {
	return callPost[room.LeaveRequest, room.LeaveResponse](ctx, c, c.httpClient, "/api/v1/rooms/leave", req)
}

func (c *Client) Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error) {
	return callPost[room.CloseRequest, room.CloseResponse](ctx, c, c.httpClient, "/api/v1/rooms/close", req)
}

func (c *Client) CloseInactive(ctx context.Context) (room.CloseInactiveResponse, error) {
	return callPost[room.CloseInactiveRequest, room.CloseInactiveResponse](ctx, c, c.httpClient, "/api/v1/rooms/close-inactive", room.CloseInactiveRequest{})
}

func (c *Client) Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error) {
	return callPost[room.WhoRequest, room.WhoResponse](ctx, c, c.httpClient, "/api/v1/rooms/who", req)
}

func (c *Client) Detail(ctx context.Context, req room.DetailRequest) (room.DetailResponse, error) {
	return callPost[room.DetailRequest, room.DetailResponse](ctx, c, c.httpClient, "/api/v1/rooms/detail", req)
}

func (c *Client) Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error) {
	return callPost[room.PostRequest, room.PostResponse](ctx, c, c.httpClient, "/api/v1/rooms/post", req)
}

func (c *Client) Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error) {
	return callPost[room.ReadRequest, room.ReadResponse](ctx, c, c.httpClient, "/api/v1/rooms/read", req)
}

func (c *Client) Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error) {
	return callPost[room.WaitRequest, room.WaitResponse](ctx, c, c.waitClient, "/api/v1/rooms/wait", req)
}

func (c *Client) State(ctx context.Context, req room.StateRequest) (room.StateResponse, error) {
	return callPost[room.StateRequest, room.StateResponse](ctx, c, c.httpClient, "/api/v1/rooms/state", req)
}

func (c *Client) Resume(ctx context.Context, req room.ResumeRequest) (room.ResumeResponse, error) {
	return callPost[room.ResumeRequest, room.ResumeResponse](ctx, c, c.httpClient, "/api/v1/rooms/resume", req)
}

func (c *Client) Summon(ctx context.Context, req harness.SummonRequest) (harness.SummonResponse, error) {
	return callPost[harness.SummonRequest, harness.SummonResponse](ctx, c, c.summonClient, "/api/v1/rooms/summon", req)
}

func (c *Client) DisconnectSession(ctx context.Context, sessionID string) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/sessions/disconnect", DisconnectSessionRequest{SessionID: sessionID}, nil)
}

// Tail streams real-time SSE room messages until ctx is canceled.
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
