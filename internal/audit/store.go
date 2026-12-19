// Package audit stores redacted desktop run records and per-step traces on disk or in memory.
package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

// StepRecord captures one redacted Brain turn or action evaluation.
type StepRecord struct {
	Turn          int       `json:"turn"`
	Timestamp     time.Time `json:"ts"`
	FrameSeq      uint32    `json:"frame_seq"`
	ToolbarOrigin string    `json:"toolbar_origin,omitempty"`
	BranchPath    string    `json:"branch_path"` // "short_circuit" | "parallel" | "visual_fallback"
	Model         string    `json:"model,omitempty"`
	Tokens        int       `json:"tokens,omitempty"`
	ActionSummary string    `json:"action_summary"`
	Verdict       string    `json:"verdict"` // "allow" | "ask" | "block"
	ElapsedMS     int64     `json:"elapsed_ms"`
}

// RunRecord tracks one desktop_run_task lifecycle and its redacted steps.
type RunRecord struct {
	RunID         string       `json:"run_id"`
	WorkerID      string       `json:"worker_id,omitempty"`
	Goal          string       `json:"goal"`
	Mode          string       `json:"mode"`
	CommitGate    string       `json:"commit_gate"`
	Status        string       `json:"status"` // "running" | "paused_human" | "paused_otp" | "paused_commit" | "done" | "stopped" | "failed"
	Summary       string       `json:"summary,omitempty"`
	PausePrompt   string       `json:"pause_prompt,omitempty"`
	TriggerSource string       `json:"trigger_source,omitempty"`
	LeaseEpoch    uint64       `json:"lease_epoch"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	Steps         []StepRecord `json:"steps,omitempty"`
}

// Store persists RunRecords safely across goroutines (and optionally to ${dir}/runs.json).
type Store struct {
	mu   sync.RWMutex
	dir  string
	runs map[string]*RunRecord
}

// NewStore creates an audit store rooted at dir (in-memory only when dir == "").
func NewStore(dir string) (*Store, error) {
	s := &Store{
		dir:  dir,
		runs: make(map[string]*RunRecord),
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := s.loadLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) path() string {
	return filepath.Join(s.dir, "runs.json")
}

func (s *Store) loadLocked() error {
	raw, err := os.ReadFile(s.path())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []*RunRecord
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, r := range list {
		s.runs[r.RunID] = r
	}
	return nil
}

func (s *Store) persistLocked() {
	if s.dir == "" {
		return
	}
	list := make([]*RunRecord, 0, len(s.runs))
	for _, r := range s.runs {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
	if len(list) > 200 {
		list = list[:200]
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		_ = os.Rename(tmp, s.path())
	}
}

func cloneRun(r *RunRecord) RunRecord {
	cp := *r
	cp.Steps = slices.Clone(r.Steps)
	return cp
}

// SaveRun creates or updates a RunRecord snapshot.
func (s *Store) SaveRun(rec RunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneRun(&rec)
	s.runs[cp.RunID] = &cp
	s.persistLocked()
}

// AppendStep appends one redacted step to an existing run.
func (s *Store) AppendStep(runID string, step StepRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return
	}
	r.Steps = append(r.Steps, step)
	r.UpdatedAt = step.Timestamp
	s.persistLocked()
}

// GetRun returns a copy of one RunRecord by ID.
func (s *Store) GetRun(runID string) (RunRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.runs[runID]
	if !ok {
		return RunRecord{}, false
	}
	return cloneRun(r), true
}

// ListRuns returns the newest runs up to limit (default 50).
func (s *Store) ListRuns(limit int) []RunRecord {
	if limit <= 0 {
		limit = 50
	}
	s.mu.RLock()
	out := make([]RunRecord, 0, len(s.runs))
	for _, r := range s.runs {
		out = append(out, cloneRun(r))
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
