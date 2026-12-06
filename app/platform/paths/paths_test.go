package paths_test

import (
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

func TestDaemonAndAmbientEnvPersistence(t *testing.T) {
	dir := t.TempDir()
	info := paths.DaemonInfo{
		PID:       4242,
		Host:      "127.0.0.1",
		Port:      4318,
		StartedAt: time.Now().UTC().Truncate(time.Second),
		Version:   paths.Version,
	}
	if err := paths.WriteDaemonInfo(dir, info); err != nil {
		t.Fatalf("WriteDaemonInfo: %v", err)
	}
	got, err := paths.ReadDaemonInfo(dir)
	if err != nil {
		t.Fatalf("ReadDaemonInfo: %v", err)
	}
	if got.PID != 4242 || got.BaseURL() != "http://127.0.0.1:4318" {
		t.Fatalf("unexpected daemon info: %+v", got)
	}

	paths.RemoveDaemonInfo(dir, 9999)
	if _, err := paths.ReadDaemonInfo(dir); err != nil {
		t.Fatalf("mismatched PID should not remove daemon.json: %v", err)
	}
	paths.RemoveDaemonInfo(dir, 4242)
	if _, err := paths.ReadDaemonInfo(dir); err == nil {
		t.Fatalf("expected daemon.json to be removed for matching PID")
	}

	if err := paths.WriteAmbientEnv(dir, map[string]string{"ANTIGRAVITY_LS_ADDRESS": "localhost:51234"}); err != nil {
		t.Fatalf("WriteAmbientEnv: %v", err)
	}
	env := paths.ReadAmbientEnv(dir)
	if env["ANTIGRAVITY_LS_ADDRESS"] != "localhost:51234" {
		t.Fatalf("unexpected ambient env: %+v", env)
	}
}
