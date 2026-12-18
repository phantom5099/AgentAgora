// 本文件实现底层驱动动作执行器（无窗口子进程 io.Pipe 采集、HTTP/SSE 流排空）、
// Go 模板渲染以及基于正则与点分 JSON 路径的外部会话 ID 提取（均为包内私有实现）。
package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/phantom5099/AgentAgora/app/platform/proc"
)

// maxDriverBodyBytes 限制非流式驱动 HTTP 响应最大读取字节数（4 MiB），防止无界内存膨胀。
const maxDriverBodyBytes = 4 << 20

// templateFuncs 提供模板内按需调用的 JSON 字符串转义函数（如 {{json .Prompt}}）。
var templateFuncs = template.FuncMap{"json": mustJSONString}

// templateData 聚合驱动 URL、命令行参数与请求体 Go 模板渲染所需的原始变量。
type templateData struct {
	// Room 为规范化后的目标协同房间名。
	Room string
	// Handle 为目标成员在房间内的规范化句柄。
	Handle string
	// CWD 为目标会话的工作目录路径。
	CWD string
	// SessionID 为 L3 唤醒时引用的外部宿主会话 ID。
	SessionID string
	// UUID 为召入阶段生成的随机 UUIDv4，供支持预分配会话 ID 的驱动使用。
	UUID string
	// Prompt 为渲染后的完整召入或唤醒提示词原文。
	Prompt string
	// BaseURL 为显式传入或驱动默认配置的本地 HTTP 驱动基准地址。
	BaseURL string
	// Model 为可选的模型覆盖参数。
	Model string
	// Env 为当前进程环境与已同步宿主环境变量合并后的映射。
	Env map[string]string
}

// compileExtractRegex 编译驱动声明的会话 ID 提取正则，语法错误原发标记为 ErrDriverConfig。
func compileExtractRegex(expr string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("%w: compile extract_regex: %w", ErrDriverConfig, err)
	}
	return re, nil
}

// extractSID 依次尝试正则捕获组与点分 JSON 路径，从单条文本载荷中提取外部会话 ID。
func extractSID(raw string, re *regexp.Regexp, jsonPath string) string {
	if re != nil {
		if m := re.FindStringSubmatch(raw); len(m) >= 2 {
			return m[1]
		}
	}
	if jsonPath != "" {
		return extractJSONPath([]byte(raw), jsonPath)
	}
	return ""
}

// outputSeen 丢弃事件正文，仅记录子进程是否已开始输出。
type outputSeen bool

// Write 由 os/exec 的单个复制协程调用，Wait 返回后才读取标记。
func (seen *outputSeen) Write(p []byte) (int, error) {
	*seen = true
	return len(p), nil
}

// runExecAction 渲染参数并在无窗口后台模式下运行子进程，透传合并环境变量、
// 通过零缓冲 io.Pipe 安全采集输出并提取外部会话 ID，同时设置 WaitDelay 防止孙进程继承句柄挂死。
func (s *Service) runExecAction(ctx context.Context, bin string, act actionSpec, td templateData, onSID func(string)) error {
	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		var err error
		re, err = compileExtractRegex(act.ExtractRegex)
		if err != nil {
			return err
		}
	}

	args := make([]string, 0, len(act.Args))
	for _, rawArg := range act.Args {
		rendered, rerr := renderString(rawArg, td)
		if rerr != nil {
			return rerr
		}
		args = append(args, rendered)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 3 * time.Second
	if td.CWD != "" {
		if info, serr := os.Stat(td.CWD); serr == nil && info.IsDir() {
			cmd.Dir = td.CWD
		}
	}
	if len(td.Env) > 0 {
		cmd.Env = envMapToSlice(td.Env)
	}
	proc.ConfigureBackground(cmd)

	if act.StdinPrompt {
		cmd.Stdin = strings.NewReader(td.Prompt)
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	var stdoutSeen outputSeen
	if act.fallbackWhen != nil {
		cmd.Stdout = &stdoutSeen
	}

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: start %s: %w", ErrDriverUnavailable, filepath.Base(bin), err)
	}

	var captured bytes.Buffer
	var lastLine string
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			lastLine = line
			if captured.Len() < 16*1024 {
				captured.WriteString(line)
				captured.WriteByte('\n')
			}
			if onSID != nil {
				if sid := extractSID(line, re, act.ExtractJSON); sid != "" {
					onSID(sid)
				}
			}
		}
		if sc.Err() != nil {
			lastLine = ""
		}
		// 若 Scanner 因超长行（>2MB）提前退出则继续排空管道，避免零缓冲写端阻塞导致 cmd.Wait 死锁。
		_, _ = io.Copy(io.Discard, pr)
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-scanDone
	_ = pr.Close()

	if onSID != nil && act.ExtractJSON != "" {
		if v := extractJSONPath(captured.Bytes(), act.ExtractJSON); v != "" {
			onSID(v)
		}
	}

	if waitErr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		// 仅在首个事件之前提供完整的末行诊断，避免按截断后的展示文案判断能否重投。
		if act.fallbackWhen != nil && !stdoutSeen {
			if exit, ok := errors.AsType[*exec.ExitError](waitErr); ok {
				exit.Stderr = []byte(lastLine)
			}
		}
		tail := truncateUTF8Tail(strings.TrimSpace(captured.String()), 400)
		if tail != "" {
			return fmt.Errorf("%w: %s failed: %w (%s)", ErrDriverUnavailable, filepath.Base(bin), waitErr, tail)
		}
		return fmt.Errorf("%w: %s failed: %w", ErrDriverUnavailable, filepath.Base(bin), waitErr)
	}
	return nil
}

// runHTTPAction 渲染并发送驱动 HTTP 动作请求，按响应类型执行有界响应体读取或完整 SSE 流排空，并提取外部会话 ID。
func (s *Service) runHTTPAction(ctx context.Context, act actionSpec, td templateData, onSID func(string)) error {
	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		var err error
		re, err = compileExtractRegex(act.ExtractRegex)
		if err != nil {
			return err
		}
	}

	method := strings.ToUpper(strings.TrimSpace(act.Method))
	if method == "" {
		method = http.MethodPost
	}
	u, err := renderString(act.URL, td)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if act.BodyTemplate != "" {
		renderedBody, berr := renderString(act.BodyTemplate, td)
		if berr != nil {
			return berr
		}
		bodyReader = strings.NewReader(renderedBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return err
	}
	for hk, hv := range act.Headers {
		rv, herr := renderString(hv, td)
		if herr != nil {
			return herr
		}
		req.Header.Set(hk, rv)
	}

	cli := s.httpClient
	if act.DrainSSE {
		cli = s.sseClient
	}

	resp, err := cli.Do(req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: %w", ErrDriverUnavailable, err)
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isSSE := act.DrainSSE && strings.Contains(ct, "text/event-stream")
	defer func() {
		if !isSSE {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		}
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("%w: HTTP %d from %s: %s", ErrDriverUnavailable, resp.StatusCode, u, strings.TrimSpace(string(raw)))
	}

	// 持续排空 SSE 流直至 EOF，避免将回合生命周期绑定到 HTTP 连接存续的运行时提前中止执行。
	if isSSE {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if onSID == nil {
				continue
			}
			if sid := extractSID(line, re, ""); sid != "" {
				onSID(sid)
			} else if act.ExtractJSON != "" && strings.HasPrefix(line, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if sid := extractJSONPath([]byte(payload), act.ExtractJSON); sid != "" {
					onSID(sid)
				}
			}
		}
		if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}

	raw, err := readBoundedBody(resp.Body, maxDriverBodyBytes)
	if err != nil {
		return err
	}
	if onSID != nil {
		if sid := extractSID(string(raw), re, act.ExtractJSON); sid != "" {
			onSID(sid)
		}
	}
	return nil
}

// mustJSONString 将字符串编码为合法 JSON 字符串字面量，供模板函数 {{json ...}} 调用。
func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// renderString 使用 missingkey=zero 与 json 辅助函数渲染 Go text/template 驱动模板，错误标记为 ErrDriverConfig。
func renderString(tmplStr string, td templateData) (string, error) {
	t, err := template.New("drv").Funcs(templateFuncs).Option("missingkey=zero").Parse(tmplStr)
	if err != nil {
		return "", fmt.Errorf("%w: parse template: %w", ErrDriverConfig, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, td); err != nil {
		return "", fmt.Errorf("%w: execute template: %w", ErrDriverConfig, err)
	}
	return buf.String(), nil
}

// truncateUTF8Tail 按最大字节数截取字符串尾部，并向后对齐至合法 UTF-8 字符边界避免截断乱码。
func truncateUTF8Tail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// extractJSONPath 按点分字段路径从 JSON 字节切片提取标量值（支持 string 与整数形式 float64）。
func extractJSONPath(raw []byte, dotPath string) string {
	var cur any
	if err := json.Unmarshal(raw, &cur); err != nil {
		return ""
	}
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[seg]
		if !ok {
			return ""
		}
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return ""
	}
}

// readBoundedBody 在 limit 字节硬上界内读取响应体，超出上界时立即报错以防内存耗尽。
func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes limit", limit)
	}
	return data, nil
}
