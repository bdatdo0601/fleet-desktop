package brain

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

func loginMaps() []protocol.HomerowMap {
	return []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "h1", ToolbarURL: "https://resy.com/", ActiveApp: "Chromium",
			Elements: []protocol.Element{{Tag: "B22", Role: "button", Name: "Log in"}},
		},
		{
			FrameSeq: 2, FrameHash: "h2", ToolbarURL: "https://resy.com/", ActiveApp: "Chromium",
			Elements: []protocol.Element{{Tag: "E1", Role: "edit", Name: "Email"}},
		},
	}
}

func newLoopEngine(t *testing.T, w *fakeWorker, m *fakeLLM, sleeps *int) *Engine {
	t.Helper()
	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return NewEngine(EngineOptions{
		Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: m,
		SleepFn: func(context.Context, time.Duration) error {
			*sleeps++
			return nil
		},
	})
}

func hasStep(rec []string, want string) bool {
	for _, s := range rec {
		if s == want {
			return true
		}
	}
	return false
}

func TestLoopDefersDoneUntilClickIsObserved(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: loginMaps()}
	m := &fakeLLM{textReplies: []string{
		"I can see the homepage. I need to click the \"Log in\" button (B22).\n\nclick B22\nwait settle\ndone \"Sign-in dialog is now visible\"",
		`done "Sign-in dialog visible" cite=2`,
	}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{Goal: "Open sign in", TriggerSource: "direct_chat"})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if rec.Status != "done" || rec.Summary != "Sign-in dialog visible" {
		t.Fatalf("run = (%s, %q), want done after observing turn 2", rec.Status, rec.Summary)
	}
	if len(m.prompts) != 2 || !strings.Contains(m.prompts[1], `E1 edit "Email"`) {
		t.Fatalf("turn 2 prompt must show the post-click screen, got %q", m.prompts)
	}
	if !strings.Contains(m.prompts[1], "PreviousActions:\nturn 1: click B22 (button \"Log in\")") {
		t.Fatalf("turn 2 prompt must list the turn-1 click, got %q", m.prompts[1])
	}
	if len(w.execs) != 1 || len(w.execs[0].Steps) != 2 || w.execs[0].Steps[0].Tag != "B22" {
		t.Fatalf("execs = %+v, want one click B22 + wait batch", w.execs)
	}
	var summaries []string
	for _, st := range rec.Steps {
		summaries = append(summaries, st.ActionSummary)
	}
	if !hasStep(summaries, "done deferred: observe result first") {
		t.Fatalf("steps = %q, want deferred done step", summaries)
	}
}

func TestLoopFeedsReadTextBeforeDone(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: loginMaps()[:1]}
	m := &fakeLLM{textReplies: []string{
		"read page\ndone \"Main heading text read from page\"",
		`done "$50 cancellation fee" cite=1`,
	}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{Goal: "Read fee", TriggerSource: "direct_chat"})
	if err != nil || rec.Status != "done" || rec.Summary != "$50 cancellation fee" {
		t.Fatalf("run = (%+v, %v), want done with read text", rec, err)
	}
	if len(m.prompts) != 2 || !strings.Contains(m.prompts[1], "ReadText (frame=1):\n$50 cancellation fee") {
		t.Fatalf("turn 2 prompt must include ReadText, got %q", m.prompts)
	}
}

func TestLoopOpenEndsTurnBeforeStaleTags(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: loginMaps()}
	m := &fakeLLM{textReplies: []string{
		"open \"https://resy.com\"\nwait settle\nclick B22",
		`done "opened" cite=2`,
	}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{Goal: "Open Resy", TriggerSource: "direct_chat"})
	if err != nil || rec.Status != "done" {
		t.Fatalf("run = (%+v, %v), want done", rec, err)
	}
	if len(w.execs) != 0 {
		t.Fatalf("click on the pre-navigation map must not run, execs = %+v", w.execs)
	}
}

func TestLoopWaitsForBrowserInTreeAfterStartURL(t *testing.T) {
	t.Parallel()
	empty := protocol.HomerowMap{FrameSeq: 1, FrameHash: "e"}
	w := &fakeWorker{maps: append([]protocol.HomerowMap{empty, empty}, loginMaps()...)}
	m := &fakeLLM{textReplies: []string{`done "Log in visible" cite=1`}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{
		Goal: "Open Resy", StartURL: "https://resy.com", TriggerSource: "direct_chat",
	})
	if err != nil || rec.Status != "done" {
		t.Fatalf("run = (%+v, %v), want done", rec, err)
	}
	if sleeps != 2 {
		t.Fatalf("sleeps = %d, want 2 polls before the browser appeared", sleeps)
	}
	if len(m.prompts) != 1 || !strings.Contains(m.prompts[0], `B22 button "Log in"`) {
		t.Fatalf("planner must see the settled map, got %q", m.prompts)
	}
}

func TestLoopPausesWhenTreeStaysEmptyAfterStartURL(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: []protocol.HomerowMap{{FrameSeq: 1, FrameHash: "e"}}}
	m := &fakeLLM{}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{
		Goal: "Open Resy", StartURL: "https://resy.com", TriggerSource: "direct_chat",
	})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if rec.Status != "paused_human" || rec.PausePrompt != emptyTreePrompt {
		t.Fatalf("run = (%s, %q), want paused_human with empty-tree prompt", rec.Status, rec.PausePrompt)
	}
	if len(m.prompts) != 0 {
		t.Fatalf("planner must not run on an empty tree, got %d calls", len(m.prompts))
	}
	if want := int(pageSettleTimeout / pageSettlePoll); sleeps != want {
		t.Fatalf("sleeps = %d, want %d", sleeps, want)
	}
}

func TestLoopRecordsParseErrorForInvalidPlan(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: loginMaps()[:1]}
	m := &fakeLLM{textReplies: []string{"click <TAG>"}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{Goal: "Open sign in", TriggerSource: "direct_chat"})
	if err != nil || rec.Status != "paused_human" {
		t.Fatalf("run = (%+v, %v), want paused_human", rec, err)
	}
	got := rec.Steps[len(rec.Steps)-1].ActionSummary
	if !strings.HasPrefix(got, "invalid_plan: ") || !strings.Contains(got, "not a Homerow tag") {
		t.Fatalf("summary = %q, want parse error detail", got)
	}
	if len(w.execs) != 0 {
		t.Fatalf("placeholder click must not run, execs = %+v", w.execs)
	}
}

func TestLoopReportsWorkerExecStopToPlanner(t *testing.T) {
	t.Parallel()
	w := &fakeWorker{maps: loginMaps(), stopReason: "node_mismatch"}
	m := &fakeLLM{textReplies: []string{"click B22\nwait settle", `done "gave up" cite=2`}}
	sleeps := 0
	rec, err := newLoopEngine(t, w, m, &sleeps).StartTask(context.Background(), TaskRequest{Goal: "Open sign in", TriggerSource: "direct_chat"})
	if err != nil || rec.Status != "done" {
		t.Fatalf("run = (%+v, %v), want done", rec, err)
	}
	const want = "exec stopped: node_mismatch after 0 of 2 steps"
	found := false
	for _, st := range rec.Steps {
		if st.ActionSummary == want && st.Verdict == config.VerdictBlock {
			found = true
		}
	}
	if !found {
		t.Fatalf("steps = %+v, want blocked %q step", rec.Steps, want)
	}
	if len(m.prompts) != 2 || !strings.Contains(m.prompts[1], "turn 1: "+want+" (a target tag is not on the current screen)") {
		t.Fatalf("turn 2 prompt must report the stop, got %q", m.prompts)
	}
}
