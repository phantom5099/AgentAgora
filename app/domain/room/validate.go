// Package room implements the protocol-agnostic collaboration room domain:
// memberships, monotonic message logs, L1/L2 wakeup waiters, and shared blackboard state.
package room

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultMaxHops = 20
	DefaultLease   = 15 * time.Minute
)

var (
	ErrRoomNotFound    = errors.New("room not found")
	ErrMemberNotFound  = errors.New("member not found")
	ErrHandleInUse     = errors.New("handle already active in room")
	ErrVersionConflict = errors.New("state version conflict")
	ErrRoomPaused      = errors.New("room loop guard paused")
	ErrInvalidArgument = errors.New("invalid argument")
)

var (
	slugRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	mentionRe = regexp.MustCompile(`(?i)(?:^|[\s(\[{"',;:])@([a-z0-9][a-z0-9._-]{0,63})`)
)

// NormalizeRoom validates and canonicalizes a room identifier (e.g. "#Auth-Refactor" -> "auth-refactor").
func NormalizeRoom(raw string) (string, error) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if s == "" {
		return "", fmt.Errorf("%w: room name cannot be empty", ErrInvalidArgument)
	}
	if !slugRe.MatchString(s) {
		return "", fmt.Errorf("%w: invalid room name %q (use 1-64 lowercase alphanumeric, '.', '_' or '-')", ErrInvalidArgument, raw)
	}
	return s, nil
}

// NormalizeHandle validates and canonicalizes a member handle (e.g. "@Codex" -> "codex").
func NormalizeHandle(raw string) (string, error) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	if s == "" {
		return "", fmt.Errorf("%w: handle cannot be empty", ErrInvalidArgument)
	}
	if s == "all" {
		return "", fmt.Errorf("%w: handle 'all' is reserved for room-wide mentions", ErrInvalidArgument)
	}
	if !slugRe.MatchString(s) {
		return "", fmt.Errorf("%w: invalid handle %q (use 1-64 lowercase alphanumeric, '.', '_' or '-')", ErrInvalidArgument, raw)
	}
	return s, nil
}

// NormalizePath canonicalizes path separators for cross-platform workspace matching.
func NormalizePath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.TrimPrefix(s, "./")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}

// NormalizeWakePolicy normalizes wake policy values to "auto" or "manual".
func NormalizeWakePolicy(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return "auto"
	case "manual":
		return "manual"
	default:
		if fallback == "auto" {
			return "auto"
		}
		return "manual"
	}
}

// ParseMentions extracts deduplicated @mentions from message text and explicit targets, excluding self-mentions in text.
func ParseMentions(body string, explicit []string, senderHandle string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string, allowSelf bool) {
		s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
		if s == "" || (s == senderHandle && !allowSelf) {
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
