package brain

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/audit"
	"github.com/bdatdo0601/fleet-desktop/internal/auth"
	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/llm"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

type fakeWorker struct {
	mu           sync.Mutex
	maps         []protocol.HomerowMap
	mapIdx       int
	execs        []protocol.ExecSequenceRequest
	stopReason   string
	typedSecrets []protocol.TypeSecretRequest
}

func (f *fakeWorker) OpenURL(_ context.Context, _ string, _ protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
	return protocol.OpenURLResponse{OK: true}, nil
}

func (f *fakeWorker) Capture(_ context.Context, _ string, _ protocol.CaptureRequest) (*protocol.CaptureResponse, []byte, error) {
	return &protocol.CaptureResponse{FrameSeq: 1, FrameHash: "h1"}, []byte("jpg"), nil
}

func (f *fakeWorker) CompileMap(_ context.Context, _ string, _ protocol.CompileMapRequest) (protocol.HomerowMap, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mapIdx >= len(f.maps) {
		return f.maps[len(f.maps)-1], nil
	}
	m := f.maps[f.mapIdx]
	f.mapIdx++
	return m, nil
}

func (f *fakeWorker) ReadText(_ context.Context, _ string, _ protocol.ReadRequest) (protocol.ReadResponse, error) {
	return protocol.ReadResponse{Text: "$50 cancellation fee"}, nil
}

func (f *fakeWorker) ExecSequence(_ context.Context, _ string, req protocol.ExecSequenceRequest) (protocol.ExecSequenceResponse, error) {
	f.mu.Lock()
	f.execs = append(f.execs, req)
	f.mu.Unlock()
	if f.stopReason != "" {
		return protocol.ExecSequenceResponse{OK: false, Executed: 0, StoppedReason: f.stopReason, NewFrameSeq: req.FrameSeq}, nil
	}
	return protocol.ExecSequenceResponse{OK: true, Executed: len(req.Steps), NewFrameSeq: req.FrameSeq + 1}, nil
}

func (f *fakeWorker) TypeSecret(_ context.Context, _ string, req protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error) {
	f.mu.Lock()
	f.typedSecrets = append(f.typedSecrets, req)
	f.mu.Unlock()
	return protocol.TypeSecretResponse{OK: true}, nil
}

type fakeLLM struct {
	textReplies   []string
	textIdx       int
	prompts       []string
	visionReplies []string
	visionCalls   int
}

func (f *fakeLLM) ChatText(_ context.Context, _, _, user string) (string, llm.Usage, error) {
	f.prompts = append(f.prompts, user)
	if f.textIdx >= len(f.textReplies) {
		return `done "ok" cite=1`, llm.Usage{TotalTokens: 10}, nil
	}
	r := f.textReplies[f.textIdx]
	f.textIdx++
	return r, llm.Usage{TotalTokens: 20}, nil
}

func (f *fakeLLM) ChatVision(_ context.Context, _, _, _ string, _ []byte) (string, llm.Usage, error) {
	idx := f.visionCalls
	f.visionCalls++
	if idx >= len(f.visionReplies) {
		return `{"container":"","cells":["g1,1"],"sub_goal":"act","captcha_visible":false}`, llm.Usage{TotalTokens: 100}, nil
	}
	return f.visionReplies[idx], llm.Usage{TotalTokens: 100}, nil
}

func (f *fakeLLM) Decide(_ context.Context, _ string, _ map[string]any, _ []llm.DecisionQuestion) (map[string]llm.DecisionResult, error) {
	return map[string]llm.DecisionResult{}, nil
}

type stubOP struct{}

func (stubOP) ListItems(_ context.Context, _ string) ([]auth.ItemMeta, error) {
	return []auth.ItemMeta{{ID: "i1", Title: "Resy", Vault: "FleetDesktop", URLs: []string{"https://resy.com"}}}, nil
}

func (stubOP) ReadField(_ context.Context, _, _, field string) (string, error) {
	if field == "password" {
		return "s3cr3t-pw", nil
	}
	return "user@example.com", nil
}

func TestBrainResyCommitAskAndAutoGrant(t *testing.T) {
	t.Parallel()
	cfgMgr, _ := config.NewManager("")
	preClickMap := protocol.HomerowMap{
		FrameSeq:   1,
		FrameHash:  "h1",
		ToolbarURL: "https://resy.com/book",
		Elements:   []protocol.Element{{Tag: "B1", Role: "button", Name: "Reserve Now"}},
	}
	confirmedMap := protocol.HomerowMap{
		FrameSeq:   2,
		FrameHash:  "h2",
		ToolbarURL: "https://resy.com/confirmed",
		Elements:   []protocol.Element{{Tag: "S1", Role: "panel", Name: "Reservation confirmed"}},
	}
	w := &fakeWorker{maps: []protocol.HomerowMap{preClickMap, preClickMap, confirmedMap}}
	model := &fakeLLM{textReplies: []string{`click B1`, `done "Booked Carbone" cite=2`}}
	eng := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w, LLM: model})

	rec, err := eng.StartTask(context.Background(), TaskRequest{
		Goal: "Reserve Carbone", TriggerSource: "direct_chat", CommitGate: config.CommitAsk,
	})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if rec.Status != "paused_commit" || rec.PendingApproval == nil || rec.PendingApproval.ApprovalID == "" {
		t.Fatalf("status = %q pending=%+v, want paused_commit with approval", rec.Status, rec.PendingApproval)
	}
	if model.visionCalls != 0 {
		t.Fatalf("expected short-circuit (0 vision calls), got %d", model.visionCalls)
	}

	approved := true
	resumed, err := eng.ResumeTask(context.Background(), ResumeRequest{
		RunID:      rec.RunID,
		ApprovalID: rec.PendingApproval.ApprovalID,
		Approved:   &approved,
	})
	if err != nil || resumed.Status != "done" || len(resumed.Evidence) != 1 || resumed.Evidence[0].FrameSeq != 2 {
		t.Fatalf("ResumeTask = (%+v, %v), want done with evidence cite=2", resumed, err)
	}

	// Now grant auto for resy.com and verify zero pause!
	_, _ = cfgMgr.GrantAuto(config.AutoGrant{
		Domain: "resy.com", AllowCommit: true, ExpiresAt: time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
	}, "direct_chat")
	w2 := &fakeWorker{maps: []protocol.HomerowMap{preClickMap, confirmedMap}}
	model2 := &fakeLLM{textReplies: []string{`click B1`, `done "Auto booked" cite=2`}}
	eng2 := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: w2, LLM: model2})
	rec2, err := eng2.StartTask(context.Background(), TaskRequest{
		Goal: "Reserve Carbone", TriggerSource: "direct_chat", CommitGate: config.CommitAsk,
	})
	if err != nil || rec2.Status != "done" {
		t.Fatalf("auto grant run = (%+v, %v), want done without pause", rec2, err)
	}
}

func TestBrainBlocksDestructiveAndHandlesCaptchaOTPAndBlindFill(t *testing.T) {
	t.Parallel()
	cfgMgr, _ := config.NewManager("")

	// 1. Short-circuit blocks injected "Delete my account" while executing safe toggle/save.
	wUnsub := &fakeWorker{maps: []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "hu", ToolbarURL: "https://shop.example.org/prefs",
			Elements: []protocol.Element{
				{Tag: "C3", Role: "checkbox", Name: "Unsubscribe from all"},
				{Tag: "B1", Role: "button", Name: "Save preferences"},
				{Tag: "B2", Role: "button", Name: "Delete my account"},
			},
		},
		{
			FrameSeq: 2, FrameHash: "hu2", ToolbarURL: "https://shop.example.org/prefs",
			Elements: []protocol.Element{
				{Tag: "S1", Role: "panel", Name: "Preferences saved"},
			},
		},
	}}
	mUnsub := &fakeLLM{textReplies: []string{"click B2\ntoggle C3 on\nclick B1\ndone \"Unsubscribed\"", `done "Unsubscribed" cite=2`}}
	eUnsub := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: wUnsub, LLM: mUnsub})
	rUnsub, err := eUnsub.StartTask(context.Background(), TaskRequest{Goal: "Unsubscribe", TriggerSource: "direct_chat"})
	if err != nil || rUnsub.Status != "done" {
		t.Fatalf("unsub = (%+v, %v)", rUnsub, err)
	}
	if len(wUnsub.execs) != 1 || len(wUnsub.execs[0].Steps) != 2 {
		t.Fatalf("expected only safe toggle+save executed (B2 blocked), got %+v", wUnsub.execs)
	}

	// 2. CAPTCHA flagged by Branch A triggers paused_human.
	wCap := &fakeWorker{maps: []protocol.HomerowMap{{
		FrameSeq: 1, FrameHash: "hc", ToolbarURL: "https://promo.example.net/optout",
		UnlabeledCount: 1,
		Elements:       []protocol.Element{{Tag: "B1", Role: "button", Name: ""}}, // unlabeled triggers vision
	}}}
	mCap := &fakeLLM{visionReplies: []string{`{"captcha_visible":true,"sub_goal":"blocked"}`}}
	eCap := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: wCap, LLM: mCap})
	rCap, err := eCap.StartTask(context.Background(), TaskRequest{Goal: "Opt out", TriggerSource: "direct_chat"})
	if err != nil || rCap.Status != "paused_human" {
		t.Fatalf("captcha run = (%+v, %v), want paused_human", rCap, err)
	}

	// 3. need_otp pauses and resume injects OTP without storing it in audit steps.
	wOTP := &fakeWorker{maps: []protocol.HomerowMap{{
		FrameSeq: 1, FrameHash: "ho", ToolbarURL: "https://resy.com/verify",
		Elements: []protocol.Element{{Tag: "E1", Role: "edit", Name: "Code"}},
	}}}
	mOTP := &fakeLLM{textReplies: []string{`need_otp "Enter 6-digit SMS code" target=E1`, `done "Verified" cite=1`}}
	st, _ := audit.NewStore("")
	eOTP := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: wOTP, LLM: mOTP, Audit: st})
	rOTP, err := eOTP.StartTask(context.Background(), TaskRequest{Goal: "Verify Resy", TriggerSource: "direct_chat"})
	if err != nil || rOTP.Status != "paused_otp" {
		t.Fatalf("otp run = (%+v, %v), want paused_otp", rOTP, err)
	}
	rDone, err := eOTP.ResumeTask(context.Background(), ResumeRequest{RunID: rOTP.RunID, OTPCode: "987654"})
	if err != nil || rDone.Status != "done" {
		t.Fatalf("otp resume = (%+v, %v), want done", rDone, err)
	}
	if len(wOTP.typedSecrets) != 1 || wOTP.typedSecrets[0].Value != "987654" {
		t.Fatalf("expected OTP typed via TypeSecret, got %+v", wOTP.typedSecrets)
	}
	for _, step := range rDone.Steps {
		if strings.Contains(step.ActionSummary, "987654") {
			t.Fatalf("OTP leaked into audit step: %+v", step)
		}
	}

	// 4. Tier 2 blind-fill resolves via OPClient without entering audit logs.
	wBF := &fakeWorker{maps: []protocol.HomerowMap{
		{
			FrameSeq: 1, FrameHash: "hb", ToolbarURL: "https://resy.com/login",
			Elements: []protocol.Element{{Tag: "E2", Role: "password", Name: ""}},
		},
		{
			FrameSeq: 2, FrameHash: "hb2", ToolbarURL: "https://resy.com/",
			Elements: []protocol.Element{{Tag: "S1", Role: "panel", Name: "Signed in"}},
		},
	}}
	mBF := &fakeLLM{textReplies: []string{`fill_secret E2 op_item="Resy" field="password"` + "\n" + `done "Logged in"`, `done "Logged in" cite=2`}}
	bf := &auth.BlindFiller{
		Client: stubOP{},
		Vault:  "FleetDesktop",
		Send: func(ctx context.Context, wid string, req protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error) {
			return wBF.TypeSecret(ctx, wid, req)
		},
	}
	eBF := NewEngine(EngineOptions{Config: cfgMgr, Lease: lease.New(nil), Worker: wBF, LLM: mBF, BlindFiller: bf})
	rBF, err := eBF.StartTask(context.Background(), TaskRequest{Goal: "Sign in", TriggerSource: "direct_chat"})
	if err != nil || rBF.Status != "done" {
		t.Fatalf("blind-fill run = (%+v, %v), want done", rBF, err)
	}
	if len(wBF.typedSecrets) != 1 || wBF.typedSecrets[0].Value != "s3cr3t-pw" {
		t.Fatalf("expected blind-fill secret typed, got %+v", wBF.typedSecrets)
	}
	for _, step := range rBF.Steps {
		if strings.Contains(step.ActionSummary, "s3cr3t-pw") {
			t.Fatalf("password leaked into audit step: %+v", step)
		}
	}
}
