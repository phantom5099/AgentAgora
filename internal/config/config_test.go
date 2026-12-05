package config

import (
	"testing"
	"time"
)

func TestNormalizeRoomAndHandle(t *testing.T) {
	if got, err := NormalizeRoom(" #Backend-API "); err != nil || got != "backend-api" {
		t.Fatalf("NormalizeRoom got=%q err=%v", got, err)
	}
	if _, err := NormalizeRoom("   "); err == nil {
		t.Fatalf("expected error on empty room")
	}
	if _, err := NormalizeRoom("bad room!"); err == nil {
		t.Fatalf("expected error on invalid room chars")
	}

	if got, err := NormalizeHandle(" @Codex_1 "); err != nil || got != "codex_1" {
		t.Fatalf("NormalizeHandle got=%q err=%v", got, err)
	}
	if _, err := NormalizeHandle("@all"); err == nil {
		t.Fatalf("expected error on reserved @all handle")
	}
}

func TestDaemonInfoRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := DaemonInfo{
		PID:       12345,
		Host:      DefaultHost,
		Port:      4318,
		StartedAt: time.Now().UTC().Truncate(time.Second),
		Version:   Version,
	}
	if err := WriteDaemonInfo(dir, want); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	got, err := ReadDaemonInfo(dir)
	if err != nil {
		t.Fatalf("ReadDaemonInfo: %v", err)
	}
	if got.PID != want.PID || got.Port != want.Port || got.BaseURL() != "http://127.0.0.1:4318" {
		t.Fatalf("round-trip mismatch: got=%+v want=%+v", got, want)
	}
	RemoveDaemonInfo(dir, 99999) // wrong PID should not remove
	if _, err := ReadDaemonInfo(dir); err != nil {
		t.Fatalf("wrong PID removed daemon.json unexpectedly")
	}
	RemoveDaemonInfo(dir, 12345)
	if _, err := ReadDaemonInfo(dir); err == nil {
		t.Fatalf("expected daemon.json to be removed")
	}
}
