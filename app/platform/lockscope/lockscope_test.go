package lockscope_test

import (
	"sync"
	"testing"

	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
)

func TestDoUnlocksOnNormalReturnAndPanic(t *testing.T) {
	var mu sync.Mutex
	counter := 0
	lockscope.Do(&mu, func() { counter++ })
	if counter != 1 {
		t.Fatalf("expected counter=1, got %d", counter)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate out of lockscope.Do")
			}
		}()
		lockscope.Do(&mu, func() { panic("boom") })
	}()

	// If panic leaked the lock, TryLock would fail.
	if !mu.TryLock() {
		t.Fatal("mutex still locked after panic inside lockscope.Do")
	}
	mu.Unlock()
}

func TestDoWorksWithRWMutexReadLocker(t *testing.T) {
	var rw sync.RWMutex
	lockscope.Do(rw.RLocker(), func() {
		if rw.TryLock() {
			t.Fatal("write lock must not be acquirable while read lock is held")
		}
	})
	if !rw.TryLock() {
		t.Fatal("RWMutex still read-locked after lockscope.Do")
	}
	rw.Unlock()
}
