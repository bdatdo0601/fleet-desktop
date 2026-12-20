package brain

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/audit"
	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/hub"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

type controllableWorker struct {
	fakeWorker
	execErr error
}

func (c *controllableWorker) ExecSequence(ctx context.Context, wid string, req protocol.ExecSequenceRequest) (protocol.ExecSequenceResponse, error) {
	c.mu.Lock()
	err := c.execErr
	c.mu.Unlock()
	if err != nil {
		return protocol.ExecSequenceResponse{}, err
	}
	return c.fakeWorker.ExecSequence(ctx, wid, req)
}

func TestExactCallApprovalValidationAndInvalidation(t *testing.T) {
	t.Parallel()
	cfgMgr, _ := config.NewManager("")

	// 1. Missing/wrong ApprovalID is rejected without executing the commit.
	w := &fakeWorker{maps: []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/book", ActiveApp: "chromium",
			Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Reserve Now", BBox: [4]int{100, 160, 120, 40}}},
		},
		{
			FrameSeq: 2, FrameHash: "h2", ToolbarURL: "https://resy.com/other", ActiveApp: "chromium",
			Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Pay $500", BBox: [4]int{100, 160, 120, 40}}},
		},
	}}
	m := &fakeLLM{textReplies: []string{`click B1`}}
	eng := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: m})

	rec, err := eng.StartTask(context.Background(), TaskRequest{
		Goal: "Reserve Carbone", TriggerSource: "direct_chat", CommitGate: config.CommitAsk,
	})
	if err != nil || rec.Status != "paused_commit" || rec.PendingApproval == nil {
		t.Fatalf("StartTask = (%+v, %v), want paused_commit with PendingApproval", rec, err)
	}
	if !strings.Contains(rec.PausePrompt, rec.PendingApproval.ApprovalID) {
		t.Fatalf("PausePrompt %q must surface approval_id %s", rec.PausePrompt, rec.PendingApproval.ApprovalID)
	}

	approved := true
	if _, err := eng.ResumeTask(context.Background(), ResumeRequest{
		RunID: rec.RunID, ApprovalID: "apr_wrong", Approved: &approved,
	}); err == nil || !strings.Contains(err.Error(), "approval_id mismatch") {
		t.Fatalf("expected approval_id mismatch error, got %v", err)
	}
	if len(w.execs) != 0 {
		t.Fatalf("wrong approval_id must not execute worker steps, got %+v", w.execs)
	}

	// 2. Valid ApprovalID is single-use and invalidates when the live screen shifted.
	inv, err := eng.ResumeTask(context.Background(), ResumeRequest{
		RunID: rec.RunID, ApprovalID: rec.PendingApproval.ApprovalID, Approved: &approved,
	})
	if err != nil {
		t.Fatalf("ResumeTask invalidation path: %v", err)
	}
	if inv.Status != "paused_human" || !strings.Contains(inv.PausePrompt, "target screen changed") {
		t.Fatalf("expected paused_human invalidation, got (%s, %q)", inv.Status, inv.PausePrompt)
	}
	if len(w.execs) != 0 {
		t.Fatalf("invalidated approval must not execute commit click, got %+v", w.execs)
	}

	// 3. Replaying the same consumed ApprovalID on a paused_commit run fails closed.
	w3 := &fakeWorker{maps: []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/book", ActiveApp: "chromium",
			Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Reserve Now", BBox: [4]int{100, 160, 120, 40}}},
		},
		{
			FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/book", ActiveApp: "chromium",
			Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Reserve Now", BBox: [4]int{100, 160, 120, 40}}},
		},
		{
			FrameSeq: 2, FrameHash: "h2", ToolbarURL: "https://resy.com/confirmed", ActiveApp: "chromium",
			Elements: []protocol.Element{{Tag: "S1", Role: "panel", Name: "Confirmed"}},
		},
	}}
	m3 := &fakeLLM{textReplies: []string{`click B1`, `done "Booked" cite=2`}}
	eng3 := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w3, LLM: m3})
	rec3, err := eng3.StartTask(context.Background(), TaskRequest{
		Goal: "Reserve", TriggerSource: "direct_chat", CommitGate: config.CommitAsk,
	})
	if err != nil || rec3.PendingApproval == nil {
		t.Fatalf("StartTask 3: (%+v, %v)", rec3, err)
	}
	done3, err := eng3.ResumeTask(context.Background(), ResumeRequest{
		RunID: rec3.RunID, ApprovalID: rec3.PendingApproval.ApprovalID, Approved: &approved,
	})
	if err != nil || done3.Status != "done" {
		t.Fatalf("expected done on matching live screen, got (%+v, %v)", done3, err)
	}
	if _, err := eng3.ResumeTask(context.Background(), ResumeRequest{
		RunID: rec3.RunID, ApprovalID: rec3.PendingApproval.ApprovalID, Approved: &approved,
	}); err == nil {
		t.Fatal("expected error when replaying consumed approval on finished run")
	}
}

func TestReconciliationInsteadOfReplayAndCrashRecovery(t *testing.T) {
	t.Parallel()
	cfgMgr, _ := config.NewManager("")
	dir := t.TempDir()
	st, err := audit.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// 1. Mid-batch WebSocket drop marks run paused_uncertain without replaying.
	w := &controllableWorker{
		fakeWorker: fakeWorker{maps: []protocol.HomerowMap{
			{
				FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/",
				Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Search"}},
			},
			{
				FrameSeq: 2, FrameHash: "h2", ToolbarURL: "https://resy.com/results",
				Elements: []protocol.Element{{Tag: "S1", Role: "panel", Name: "Results"}},
			},
		}},
		execErr: hub.ErrWorkerClosed,
	}
	m := &fakeLLM{textReplies: []string{`click B1`, `done "Search results loaded" cite=2`}}
	eng := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: m, Audit: st})

	unc, err := eng.StartTask(context.Background(), TaskRequest{
		Goal: "Search Carbone", TriggerSource: "direct_chat",
	})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if unc.Status != "paused_uncertain" || unc.InFlightStep == nil {
		t.Fatalf("expected paused_uncertain with InFlightStep, got (%s, %+v)", unc.Status, unc.InFlightStep)
	}

	// 2. Simulate plugin restart: reload Audit store and resume on a brand-new Engine.
	reloadedStore, err := audit.NewStore(dir)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	w.mu.Lock()
	w.execErr = nil
	w.mu.Unlock()
	mAfterRestart := &fakeLLM{textReplies: []string{`done "Search results loaded" cite=2`}}
	engAfterRestart := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: mAfterRestart, Audit: reloadedStore})

	resumed, err := engAfterRestart.ResumeTask(context.Background(), ResumeRequest{RunID: unc.RunID})
	if err != nil || resumed.Status != "done" || resumed.InFlightStep != nil {
		t.Fatalf("expected reconciled done run, got (%+v, %v)", resumed, err)
	}
	if len(w.execs) != 0 {
		t.Fatalf("interrupted step must NOT be replayed blindly, got execs=%+v", w.execs)
	}
	if len(mAfterRestart.prompts) == 0 || !strings.Contains(mAfterRestart.prompts[0], "reconciled interrupted action") {
		t.Fatalf("expected reconciliation note in planner prompt, got %q", mAfterRestart.prompts)
	}

	// 3. Uncertain commit with unchanged screen pauses for human inspection rather than guessing.
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st.SaveRun(audit.RunRecord{
		RunID:      "run_uncertain_commit",
		Goal:       "Book table",
		Mode:       config.ModeScopedAuto,
		CommitGate: config.CommitAsk,
		Status:     "running",
		CreatedAt:  now,
		UpdatedAt:  now,
		InFlightStep: &audit.InFlightStep{
			Turn:       2,
			FrameSeq:   1,
			FrameHash:  "h1",
			ToolbarURL: "https://resy.com/",
			Summary:    "click B1",
			StartedAt:  now,
			IsCommit:   true,
		},
	})
	reloaded2, _ := audit.NewStore(dir)
	wSame := &fakeWorker{maps: []protocol.HomerowMap{{
		FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/",
		Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Reserve Now"}},
	}}}
	engSame := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: wSame, LLM: &fakeLLM{}, Audit: reloaded2})
	pausedCommitCheck, err := engSame.ResumeTask(context.Background(), ResumeRequest{RunID: "run_uncertain_commit"})
	if err != nil || pausedCommitCheck.Status != "paused_human" {
		t.Fatalf("expected paused_human for unchanged screen after uncertain commit, got (%+v, %v)", pausedCommitCheck, err)
	}
}

func TestEvidenceGatedCompletionRejectsMissingForgedAndStaleCitations(t *testing.T) {
	t.Parallel()
	cfgMgr, _ := config.NewManager("")
	w := &fakeWorker{maps: []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/",
			Elements: []protocol.Element{{Tag: "B1", Role: "button", Name: "Next"}},
		},
		{
			FrameSeq: 2, FrameHash: "h2", ToolbarURL: "https://resy.com/done",
			Elements: []protocol.Element{{Tag: "S1", Role: "panel", Name: "All set"}},
		},
	}}
	// Turn 1 clicks B1 (lastActionTurn=1).
	// Turn 2 tries: (a) missing cite, (b) forged cite=999, (c) stale pre-action cite=1, then (d) valid post-action cite=2.
	m := &fakeLLM{textReplies: []string{
		`click B1`,
		`done "No citation"`,
		`done "Forged citation" cite=999`,
		`done "Stale pre-action citation" cite=1`,
		`done "Verified completion" cite=2`,
	}}
	eng := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: m})
	rec, err := eng.StartTask(context.Background(), TaskRequest{
		Goal: "Finish flow", TriggerSource: "direct_chat",
	})
	if err != nil || rec.Status != "done" {
		t.Fatalf("StartTask = (%+v, %v), want done on valid cite=2", rec, err)
	}
	if len(rec.Evidence) != 1 || rec.Evidence[0].FrameSeq != 2 || rec.Evidence[0].FrameHash != "h2" {
		t.Fatalf("expected Evidence citing frame 2, got %+v", rec.Evidence)
	}
	var blocked []string
	for _, step := range rec.Steps {
		if step.Verdict == config.VerdictBlock {
			blocked = append(blocked, step.ActionSummary)
		}
	}
	if len(blocked) != 3 {
		t.Fatalf("expected 3 blocked done attempts (missing, forged, stale), got %+v", blocked)
	}
}
