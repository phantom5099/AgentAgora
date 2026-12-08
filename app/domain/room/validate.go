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
	ErrStateNotFound   = errors.New("state entry not found")
	ErrHandleInUse     = errors.New("handle already active in room")
	ErrVersionConflict = errors.New("state version conflict")
	ErrRoomPaused      = errors.New("room loop guard paused")
	ErrInvalidArgument = errors.New("invalid argument")
)

var (
	slugRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	mentionRe = regexp.MustCompile(`(?i)(?:^|[\s(\[{"',;:])@([a-z0-9][a-z0-9._-]{0,63})`)
)

// RoomName is a sealed, canonical room identifier constructed exclusively via ParseRoomName.
type RoomName struct {
	val string
}

// ParseRoomName validates and canonicalizes a room identifier (e.g. "#Auth-Refactor" -> "auth-refactor").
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

func (r RoomName) String() string { return r.val }
func (r RoomName) IsZero() bool   { return r.val == "" }

// Handle is a sealed, canonical member handle constructed exclusively via ParseHandle.
type Handle struct {
	val string
}

// ParseHandle validates and canonicalizes a member handle (e.g. "@Codex" -> "codex").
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

func (h Handle) String() string { return h.val }
func (h Handle) IsZero() bool   { return h.val == "" }

// WakePolicy is a sealed L3 wakeup policy ("auto" or "manual") constructed via ParseWakePolicy.
type WakePolicy struct {
	val string
}

var (
	WakePolicyManual = WakePolicy{val: "manual"}
	WakePolicyAuto   = WakePolicy{val: "auto"}
)

// ParseWakePolicy strictly parses "auto", "manual", or empty (falling back to fallback).
func ParseWakePolicy(raw string, fallback WakePolicy) (WakePolicy, error) {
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

func (p WakePolicy) String() string { return p.val }

// normalizePath canonicalizes path separators for cross-platform workspace matching.
func normalizePath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.TrimPrefix(s, "./")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}

// ParseMentions extracts deduplicated @mentions from message text and explicit targets, excluding self-mentions in text.
func ParseMentions(body string, explicit []string, senderHandle Handle) []string {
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
