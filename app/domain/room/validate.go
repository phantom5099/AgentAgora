// Package room 实现协议无关的跨 Harness 协同房间核心领域模型：
// 涵盖成员生命周期与在线态、单调递增消息日志、L1/L2 实时唤醒等待器与共享黑板状态。
//
// 独占设计秘密：
//   - 成员租约与在线态（waiting/busy/active/offline）推导规则；
//   - 闲置可归档房间的判定口径、软关闭与 Waiter 唤醒联动；
//   - 共享黑板乐观锁版本校验、消息回执持久化与成员退出因果时间线。
package room

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultMaxHops 为房间 Loop Guard 默认允许的最大连续唤醒次数。
	DefaultMaxHops = 50
	// DefaultLease 为成员在线租约的默认有效期，超期未续约且无等待器则推导为离线。
	DefaultLease = 15 * time.Minute
)

var (
	// ErrRoomNotFound 表示目标房间不存在（对外映射为 404）。
	ErrRoomNotFound = errors.New("room not found")
	// ErrMemberNotFound 表示目标成员尚未加入指定房间（对外映射为 404）。
	ErrMemberNotFound = errors.New("member not found")
	// ErrStateNotFound 表示房间共享黑板中不存在指定键（对外映射为 404）。
	ErrStateNotFound = errors.New("state entry not found")
	// ErrHandleInUse 表示目标成员句柄正被另一活跃会话占用（对外映射为 409）。
	ErrHandleInUse = errors.New("handle already active in room")
	// ErrVersionConflict 表示共享黑板乐观锁写入时版本号不匹配（对外映射为 409）。
	ErrVersionConflict = errors.New("state version conflict")
	// ErrRoomPaused 表示房间已触发 Loop Guard 熔断并暂停唤醒（对外映射为 409）。
	ErrRoomPaused = errors.New("room loop guard paused")
	// ErrInvalidArgument 表示调用方传入的标识符、策略或动作参数不合法（对外映射为 400）。
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrDriverUnavailable 表示外部驱动运行时未装配或当前不可用（对外映射为 503）。
	ErrDriverUnavailable = errors.New("driver runtime unavailable")
)

var (
	// slugRe 校验规范化后的房间名与成员句柄（1~64 位小写字母/数字开头，可含 . _ -）。
	slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// mentionRe 从消息正文中提取合法的 @handle 提及，支持 ASCII 分隔符及中文等非 ASCII 字符或标点前导，避免误匹配邮箱、反引号代码与路径中的 @。
	mentionRe = regexp.MustCompile(`(?i)(?:^|[\s(\[{"',;:!?]|\P{ASCII})@([a-z0-9][a-z0-9._-]{0,63})`)
)

// RoomName 是经过边界校验与规范化的真铅封房间标识符，仅能通过 ParseRoomName 构造。
type RoomName struct {
	// val 保存规范化后的小写房间名（不含前导 #），包外不可直接篡改。
	val string
}

// ParseRoomName 校验并规范化房间名（如 "#Auth-Refactor" -> "auth-refactor"），非法时返回 ErrInvalidArgument。
func ParseRoomName(raw string) (RoomName, error) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if s == "" {
		return RoomName{}, fmt.Errorf("%w: room name cannot be empty", ErrInvalidArgument)
	}
	if !slugRe.MatchString(s) {
		return RoomName{}, fmt.Errorf("%w: invalid room name %q (use 1-64 lowercase alphanumeric, '.', '_' or '-')", ErrInvalidArgument, raw)
	}
	return RoomName{val: s}, nil
}

// String 返回规范化后的房间名字符串。
func (r RoomName) String() string { return r.val }

// IsZero 报告该房间名是否为未初始化的零值。
func (r RoomName) IsZero() bool { return r.val == "" }

// Handle 是经过边界校验与规范化的真铅封成员句柄，仅能通过 ParseHandle 构造。
type Handle struct {
	// val 保存规范化后的小写成员句柄（不含前导 @），包外不可直接篡改。
	val string
}

// ParseHandle 校验并规范化成员句柄（如 "@Codex" -> "codex"），拒绝保留字 "all" 与非法字符。
func ParseHandle(raw string) (Handle, error) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	if s == "" {
		return Handle{}, fmt.Errorf("%w: handle cannot be empty", ErrInvalidArgument)
	}
	if s == "all" {
		return Handle{}, fmt.Errorf("%w: handle 'all' is reserved for room-wide mentions", ErrInvalidArgument)
	}
	if !slugRe.MatchString(s) {
		return Handle{}, fmt.Errorf("%w: invalid handle %q (use 1-64 lowercase alphanumeric, '.', '_' or '-')", ErrInvalidArgument, raw)
	}
	return Handle{val: s}, nil
}

// String 返回规范化后的成员句柄字符串。
func (h Handle) String() string { return h.val }

// IsZero 报告该成员句柄是否为未初始化的零值。
func (h Handle) IsZero() bool { return h.val == "" }

// WakePolicy 是真铅封的 L3 自动唤醒策略（仅允许 "auto" 或 "manual"），经包内解析构造。
type WakePolicy struct {
	// val 保存策略规范值（"auto" 或 "manual"），包外不可直接篡改。
	val string
}

var (
	// WakePolicyManual 表示仅响应在线 L1/L2 等待，不主动触发 L3 外部驱动唤醒。
	WakePolicyManual = WakePolicy{val: "manual"}
	// WakePolicyAuto 表示目标离线或未挂起等待器时，允许委派外部驱动自动唤醒。
	WakePolicyAuto = WakePolicy{val: "auto"}
)

// parseWakePolicy 严格解析唤醒策略字符串；入参为空时回退至 fallback，非法值返回 ErrInvalidArgument。
func parseWakePolicy(raw string, fallback WakePolicy) (WakePolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		if fallback.val == WakePolicyAuto.val {
			return WakePolicyAuto, nil
		}
		return WakePolicyManual, nil
	case "auto":
		return WakePolicyAuto, nil
	case "manual":
		return WakePolicyManual, nil
	default:
		return WakePolicy{}, fmt.Errorf("%w: wake_policy must be 'auto' or 'manual', got %q", ErrInvalidArgument, raw)
	}
}

// String 返回唤醒策略的字符串表示（"auto" 或 "manual"）。
func (p WakePolicy) String() string { return p.val }

// normalizePath 统一路径分隔符为正斜杠并折叠重复斜杠，供跨平台工作区过滤比对。
func normalizePath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.TrimPrefix(s, "./")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}

// parseMentions 合并并去重显式提及列表与消息正文中的 @handle 提及；正文中自动忽略发送者自我提及。
func parseMentions(body string, explicit []string, senderHandle Handle) []string {
	seen := make(map[string]struct{})
	var out []string
	sender := senderHandle.String()
	add := func(raw string, allowSelf bool) {
		s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
		if s == "" || (s == sender && !allowSelf) {
			return
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, m := range explicit {
		add(m, true)
	}
	for _, match := range mentionRe.FindAllStringSubmatch(body, -1) {
		if len(match) >= 2 {
			add(match[1], false)
		}
	}
	return out
}
