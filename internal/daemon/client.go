package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agentagora/agentagora/internal/model"
)

// Client talks to the local AgentAgora daemon over loopback HTTP.
// It implements the same Backend interface as *broker.Broker.
type Client struct {
	mu         sync.RWMutex
	baseURL    string
	autoHeal   func(ctx context.Context) (string, error)
	httpClient *http.Client
	waitClient *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		// No client-level timeout for long-polling / SSE; governed by request ctx & server timeout.
		waitClient: &http.Client{
			Timeout: 0,
		},
	}
}

func (c *Client) BaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL
}

// SetAutoHeal registers a recovery hook that rediscovers/respawns the local daemon
// when a loopback connection fails.
func (c *Client) SetAutoHeal(fn func(ctx context.Context) (string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.autoHeal = fn
}

type apiError struct {
	Error string `json:"error"`
}

func (c *Client) doJSON(ctx context.Context, cli *http.Client, method, path string, reqBody any, respBody any) error {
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
		return cli.Do(req)
	}

	resp, err := attempt()
	if err != nil && ctx.Err() == nil {
		c.mu.RLock()
		heal := c.autoHeal
		c.mu.RUnlock()
		if heal != nil {
			if newURL, herr := heal(ctx); herr == nil && newURL != "" {
				c.mu.Lock()
				c.baseURL = strings.TrimRight(newURL, "/")
				c.mu.Unlock()
				resp, err = attempt()
			}
		}
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var ae apiError
		if json.Unmarshal(data, &ae) == nil && ae.Error != "" {
			return errors.New(ae.Error)
		}
		return fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if respBody != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respBody); err != nil {
			return fmt.Errorf("decode daemon response: %w", err)
		}
	}
	return nil
}

func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodGet, "/api/v1/health", nil, nil)
}

func (c *Client) Status(ctx context.Context) (model.StatusResponse, error) {
	var out model.StatusResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodGet, "/api/v1/status", nil, &out)
	return out, err
}

func (c *Client) Stop(ctx context.Context) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/shutdown", nil, nil)
}

func (c *Client) ListRooms(ctx context.Context, req model.ListRoomsRequest) (model.ListRoomsResponse, error) {
	var out model.ListRoomsResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/list", req, &out)
	return out, err
}

func (c *Client) JoinRoom(ctx context.Context, req model.JoinRoomRequest) (model.JoinRoomResponse, error) {
	var out model.JoinRoomResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/join", req, &out)
	return out, err
}

func (c *Client) LeaveRoom(ctx context.Context, req model.LeaveRoomRequest) (model.LeaveRoomResponse, error) {
	var out model.LeaveRoomResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/leave", req, &out)
	return out, err
}

func (c *Client) Who(ctx context.Context, req model.WhoRequest) (model.WhoResponse, error) {
	var out model.WhoResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/who", req, &out)
	return out, err
}

func (c *Client) PostMessage(ctx context.Context, req model.PostMessageRequest) (model.PostMessageResponse, error) {
	var out model.PostMessageResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/post", req, &out)
	return out, err
}

func (c *Client) ReadMessages(ctx context.Context, req model.ReadMessagesRequest) (model.ReadMessagesResponse, error) {
	var out model.ReadMessagesResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/read", req, &out)
	return out, err
}

func (c *Client) Wait(ctx context.Context, req model.WaitRequest) (model.WaitResponse, error) {
	var out model.WaitResponse
	err := c.doJSON(ctx, c.waitClient, http.MethodPost, "/api/v1/rooms/wait", req, &out)
	return out, err
}

func (c *Client) State(ctx context.Context, req model.StateRequest) (model.StateResponse, error) {
	var out model.StateResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/state", req, &out)
	return out, err
}

func (c *Client) FileClaim(ctx context.Context, req model.FileClaimRequest) (model.FileClaimResponse, error) {
	var out model.FileClaimResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/claim", req, &out)
	return out, err
}

func (c *Client) ResumeRoom(ctx context.Context, req model.ResumeRoomRequest) (model.ResumeRoomResponse, error) {
	var out model.ResumeRoomResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/resume", req, &out)
	return out, err
}

func (c *Client) DisconnectSession(ctx context.Context, sessionID string) error {
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/sessions/disconnect", model.DisconnectSessionRequest{
		SessionID: sessionID,
	}, nil)
}

func (c *Client) ListDrivers(ctx context.Context) (model.ListDriversResponse, error) {
	var out model.ListDriversResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodGet, "/api/v1/drivers", nil, &out)
	return out, err
}

func (c *Client) SyncEnv(ctx context.Context, env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	return c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/env/sync", model.SyncEnvRequest{Env: env}, nil)
}

func (c *Client) Summon(ctx context.Context, req model.SummonRequest) (model.SummonResponse, error) {
	var out model.SummonResponse
	err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/api/v1/rooms/summon", req, &out)
	return out, err
}

// Tail streams real-time messages via SSE for read-only CLI inspection (`agora tail`).
func (c *Client) Tail(ctx context.Context, room string, onMsg func(model.Message)) error {
	url := c.baseURL + "/api/v1/events"
	if strings.TrimSpace(room) != "" {
		url += "?room=" + strings.TrimPrefix(strings.TrimSpace(room), "#")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.waitClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("tail HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var msg model.Message
		if err := json.Unmarshal([]byte(payload), &msg); err == nil {
			onMsg(msg)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}
