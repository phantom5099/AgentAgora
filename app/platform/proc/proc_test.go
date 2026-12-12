package proc

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestHelperSleepProcess(t *testing.T) {
	if os.Getenv("AGORA_PROC_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

func startHelperProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSleepProcess$")
	cmd.Env = append(os.Environ(), "AGORA_PROC_HELPER=1")
	ConfigureBackground(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

func TestWatchParentCancelAndExit(t *testing.T) {
	// 1. Normal WatchParent cleans up promptly when canceled while current parent is alive.
	baseCtx, cancelBase := context.WithCancel(t.Context())
	watchedCtx, stop := WatchParent(baseCtx)
	if watchedCtx.Err() != nil {
		stop()
		t.Fatalf("expected WatchParent context active while parent lives, got %v", watchedCtx.Err())
	}
	cancelBase()
	select {
	case <-watchedCtx.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected WatchParent context to cancel with base context")
	}
	stop()

	if runtime.GOOS != "windows" {
		return
	}

	// 2. Windows kernel handle watcher cancels immediately when the watched process exits.
	helper := startHelperProcess(t)
	pid := helper.Process.Pid
	pCtx, stopWatch := watchParent(t.Context(), pid)
	defer stopWatch()

	if pCtx.Err() != nil {
		t.Fatalf("expected watched process context active before kill, got %v", pCtx.Err())
	}
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = helper.Wait()

	select {
	case <-pCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("expected watchParent to cancel promptly after watched process exited")
	}

	// 3. Canceling watchParent while target is still alive wakes WaitForMultipleObjects cleanly without hanging.
	helper2 := startHelperProcess(t)
	ctx2, cancel2 := context.WithCancel(t.Context())
	_, stop2 := watchParent(ctx2, helper2.Process.Pid)
	done := make(chan struct{})
	go func() {
		cancel2()
		stop2()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected watchParent stop cleanup to return promptly while target is alive")
	}
}
