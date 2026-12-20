package audit

import (
	"testing"
	"time"
)

func TestStorePersistReloadAndAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 19, 0, 30, 0, 0, time.UTC)

	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	st.SaveRun(RunRecord{
		RunID:     "run_1",
		Goal:      "Check Resy",
		Status:    "running",
		CreatedAt: now,
		UpdatedAt: now,
	})
	st.AppendStep("run_1", StepRecord{
		Turn:          1,
		Timestamp:     now.Add(time.Second),
		FrameSeq:      2,
		ToolbarOrigin: "https://resy.com",
		BranchPath:    "short_circuit",
		ActionSummary: "fill_secret E1 op_item=\"Resy\" field=\"username\"",
		Verdict:       "allow",
		ElapsedMS:     45,
	})

	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	got, ok := reloaded.GetRun("run_1")
	if !ok || len(got.Steps) != 1 || got.Steps[0].ToolbarOrigin != "https://resy.com" {
		t.Fatalf("unexpected reloaded run: ok=%v got=%+v", ok, got)
	}
	if len(reloaded.ListRuns(10)) != 1 {
		t.Fatalf("expected 1 run in ListRuns")
	}

	// An interrupted in-flight run reloads as paused_uncertain for reconciliation.
	reloaded.SaveRun(RunRecord{
		RunID:     "run_inflight",
		Goal:      "Book table",
		Status:    "running",
		CreatedAt: now,
		UpdatedAt: now,
		InFlightStep: &InFlightStep{
			Turn:       2,
			FrameSeq:   4,
			ToolbarURL: "https://resy.com/book",
			Summary:    "click B1",
			StartedAt:  now,
			IsCommit:   true,
		},
	})
	afterRestart, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload after crash: %v", err)
	}
	unc, ok := afterRestart.GetRun("run_inflight")
	if !ok || unc.Status != "paused_uncertain" || unc.InFlightStep == nil {
		t.Fatalf("expected paused_uncertain with InFlightStep preserved, got ok=%v run=%+v", ok, unc)
	}
}
