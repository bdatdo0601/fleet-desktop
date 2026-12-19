package lease

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestLeaseLifecycleAndPreemption(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)
	mgr := New(func() time.Time { return now })

	var preempted []State
	mgr.SetPreemptHook(func(s State) {
		preempted = append(preempted, s)
	})

	st := mgr.State()
	if st.Owner != OwnerIdle || st.Epoch != 0 {
		t.Fatalf("initial state = %+v, want idle epoch 0", st)
	}

	agent, err := mgr.AcquireAgent("run_1", "book resy")
	if err != nil {
		t.Fatalf("AcquireAgent failed: %v", err)
	}
	if agent.Owner != OwnerAgent || agent.Epoch != 1 || agent.RunID != "run_1" {
		t.Fatalf("agent state = %+v", agent)
	}

	if _, err := mgr.AcquireAgent("run_2", "concurrent"); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("expected ErrLeaseBusy, got %v", err)
	}

	if err := mgr.ValidateAgentEpoch(agent.Epoch); err != nil {
		t.Fatalf("ValidateAgentEpoch failed: %v", err)
	}

	human := mgr.PreemptHuman("noVNC pointer input")
	if human.Owner != OwnerHuman || human.Epoch <= agent.Epoch || human.RunID != "" {
		t.Fatalf("human state = %+v", human)
	}
	if len(preempted) != 1 || preempted[0].Epoch != human.Epoch {
		t.Fatalf("expected preempt callback with epoch %d, got %+v", human.Epoch, preempted)
	}

	if err := mgr.ValidateAgentEpoch(agent.Epoch); !errors.Is(err, ErrEpochMismatch) {
		t.Fatalf("expected ErrEpochMismatch after preemption, got %v", err)
	}

	if _, err := mgr.Release(agent.Epoch); !errors.Is(err, ErrEpochMismatch) {
		t.Fatalf("expected ErrEpochMismatch for stale release, got %v", err)
	}

	idle := mgr.ForceRelease("admin resumed")
	if idle.Owner != OwnerIdle || idle.Epoch <= human.Epoch {
		t.Fatalf("idle state = %+v", idle)
	}
}

func TestLeaseConcurrentPreemption(t *testing.T) {
	t.Parallel()
	mgr := New(nil)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = mgr.AcquireAgent("r", "work")
		}()
		go func() {
			defer wg.Done()
			mgr.PreemptHuman("takeover")
			mgr.ForceRelease("done")
		}()
	}
	wg.Wait()
	if mgr.State().Epoch == 0 {
		t.Fatal("expected monotonic epoch > 0")
	}
}
