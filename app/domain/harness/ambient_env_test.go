package harness_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

func TestConcurrentSyncEnvPersistsFinalMergedSnapshot(t *testing.T) {
	dir := t.TempDir()
	svc := harness.NewService(t.Context(), dir)
	t.Cleanup(svc.Close)

	const workers = 32
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			errCh <- svc.SyncEnv(map[string]string{fmt.Sprintf("ANTIGRAVITY_KEY_%02d", n): fmt.Sprintf("v%02d", n)})
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("SyncEnv: %v", err)
		}
	}

	// The last disk write must carry the full merged in-memory snapshot (no stale overwrite).
	onDisk := paths.ReadAmbientEnv(dir)
	for i := 0; i < workers; i++ {
		key := fmt.Sprintf("ANTIGRAVITY_KEY_%02d", i)
		if got := onDisk[key]; got != fmt.Sprintf("v%02d", i) {
			t.Fatalf("ambient_env.json lost or corrupted %s: got %q (disk has %d keys)", key, got, len(onDisk))
		}
	}
}
