// Package lease implements a monotonic-epoch control lease enforcing mutual exclusion
// between autonomous agent runs and human noVNC takeovers.
package lease

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// OwnerIdle means neither an agent run nor a human controls the desktop.
	OwnerIdle = "idle"
	// OwnerAgent means an autonomous agent run currently holds the desktop lease.
	OwnerAgent = "agent"
	// OwnerHuman means a human operator preempted control via noVNC or the takeover toggle.
	OwnerHuman = "human"
)

var (
	// ErrLeaseBusy indicates another owner currently holds the lease.
	ErrLeaseBusy = errors.New("desktop lease is currently held")
	// ErrEpochMismatch indicates a caller presented a stale or invalid lease epoch.
	ErrEpochMismatch = errors.New("lease epoch mismatch")
)

// State is an immutable snapshot of the desktop control lease.
type State struct {
	Epoch     uint64    `json:"lease_epoch"`
	Owner     string    `json:"owner"`
	RunID     string    `json:"run_id,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Manager guards control transitions across concurrent HTTP, MCP, and worker calls.
type Manager struct {
	mu        sync.Mutex
	state     State
	nowFn     func() time.Time
	onPreempt func(State)
	onChange  func(State)
}

// New creates a Manager starting in the idle state at epoch 0.
func New(nowFn func() time.Time) *Manager {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Manager{
		state: State{
			Epoch:     0,
			Owner:     OwnerIdle,
			UpdatedAt: nowFn(),
		},
		nowFn: nowFn,
	}
}

// SetPreemptHook registers a callback invoked after a human takeover advances the epoch.
func (m *Manager) SetPreemptHook(fn func(State)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onPreempt = fn
}

// SetChangeHook registers a callback invoked after any lease state transition.
func (m *Manager) SetChangeHook(fn func(State)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onChange = fn
}

// State returns a snapshot of the current lease state.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// AcquireAgent transitions idle -> agent and increments the monotonic epoch.
func (m *Manager) AcquireAgent(runID, reason string) (State, error) {
	m.mu.Lock()
	if m.state.Owner != OwnerIdle {
		st := m.state
		m.mu.Unlock()
		return st, fmt.Errorf("%w by %s (epoch %d)", ErrLeaseBusy, st.Owner, st.Epoch)
	}
	m.state = State{
		Epoch:     m.state.Epoch + 1,
		Owner:     OwnerAgent,
		RunID:     runID,
		Reason:    reason,
		UpdatedAt: m.nowFn(),
	}
	snap := m.state
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb(snap)
	}
	return snap, nil
}

// PreemptHuman unconditionally switches ownership to human, incrementing the epoch.
func (m *Manager) PreemptHuman(reason string) State {
	m.mu.Lock()
	m.state = State{
		Epoch:     m.state.Epoch + 1,
		Owner:     OwnerHuman,
		Reason:    reason,
		UpdatedAt: m.nowFn(),
	}
	snap := m.state
	cbPreempt := m.onPreempt
	cbChange := m.onChange
	m.mu.Unlock()
	if cbPreempt != nil {
		cbPreempt(snap)
	}
	if cbChange != nil {
		cbChange(snap)
	}
	return snap
}

// Release transitions the active lease back to idle when the caller holds the current epoch.
func (m *Manager) Release(epoch uint64) (State, error) {
	m.mu.Lock()
	if m.state.Epoch != epoch {
		st := m.state
		m.mu.Unlock()
		return st, fmt.Errorf("%w: got %d, current %d", ErrEpochMismatch, epoch, st.Epoch)
	}
	if m.state.Owner == OwnerIdle {
		st := m.state
		m.mu.Unlock()
		return st, nil
	}
	m.state = State{
		Epoch:     m.state.Epoch + 1,
		Owner:     OwnerIdle,
		UpdatedAt: m.nowFn(),
	}
	snap := m.state
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb(snap)
	}
	return snap, nil
}

// ForceRelease returns the lease to idle unconditionally (used by explicit admin release controls).
func (m *Manager) ForceRelease(reason string) State {
	m.mu.Lock()
	m.state = State{
		Epoch:     m.state.Epoch + 1,
		Owner:     OwnerIdle,
		Reason:    reason,
		UpdatedAt: m.nowFn(),
	}
	snap := m.state
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb(snap)
	}
	return snap
}

// ValidateAgentEpoch returns nil only when owner is agent and epoch matches the current epoch.
func (m *Manager) ValidateAgentEpoch(epoch uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Owner != OwnerAgent || m.state.Epoch != epoch {
		return fmt.Errorf("%w: owner=%s current=%d got=%d", ErrEpochMismatch, m.state.Owner, m.state.Epoch, epoch)
	}
	return nil
}
