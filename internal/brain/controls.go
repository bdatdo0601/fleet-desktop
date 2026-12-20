package brain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/bdatdo0601/fleet-desktop/internal/audit"
	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

func newApprovalID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "apr_fallback"
	}
	return "apr_" + hex.EncodeToString(buf[:])
}

func (rc *runContext) recordObservation(turn int, hmap protocol.HomerowMap, kind, snippet string, e *Engine) {
	obs := audit.ObservationRecord{
		FrameSeq:   hmap.FrameSeq,
		FrameHash:  hmap.FrameHash,
		ToolbarURL: protocol.StripURLQuery(hmap.ToolbarURL),
		Kind:       kind,
		Snippet:    truncateSummary(strings.TrimSpace(snippet)),
		RecordedAt: e.nowFn(),
	}
	rc.record.Observations = append(rc.record.Observations, obs)
	rc.obsTurns[obsKey{frameSeq: obs.FrameSeq, kind: kind}] = turn
}

type obsKey struct {
	frameSeq uint32
	kind     string
}

func (rc *runContext) findEligibleObservation(frameSeq uint32) (audit.ObservationRecord, bool) {
	var matched *audit.ObservationRecord
	bestTurn := -1
	for i := range rc.record.Observations {
		obs := &rc.record.Observations[i]
		if obs.FrameSeq != frameSeq {
			continue
		}
		t := rc.obsTurns[obsKey{frameSeq: obs.FrameSeq, kind: obs.Kind}]
		// A "read" observation happens after earlier steps in the same turn, so it is eligible
		// even when lastActionTurn == t; a "map" observation must come from a turn strictly after
		// the last mutating action.
		if rc.lastActionTurn > 0 {
			if obs.Kind == "read" {
				if t < rc.lastActionTurn {
					continue
				}
			} else if t <= rc.lastActionTurn {
				continue
			}
		}
		if t >= bestTurn {
			bestTurn = t
			matched = obs
		}
	}
	if matched == nil {
		return audit.ObservationRecord{}, false
	}
	return *matched, true
}

func (e *Engine) verifyDoneEvidence(rc *runContext, a Action) (audit.ObservationRecord, string) {
	if rc.record.InFlightStep != nil {
		return audit.ObservationRecord{}, "done rejected: unresolved in-flight action"
	}
	if a.CiteFrame == 0 {
		return audit.ObservationRecord{}, "done rejected: missing cite=<frame_seq> evidence"
	}
	obs, ok := rc.findEligibleObservation(a.CiteFrame)
	if !ok {
		return audit.ObservationRecord{}, fmt.Sprintf("done rejected: cited frame %d is missing or predates last action", a.CiteFrame)
	}
	return obs, ""
}

func buildPendingApproval(a Action, target *protocol.Element, hmap protocol.HomerowMap, summary string, e *Engine) *audit.PendingApproval {
	pa := &audit.PendingApproval{
		ApprovalID: newApprovalID(),
		FrameSeq:   hmap.FrameSeq,
		FrameHash:  hmap.FrameHash,
		ToolbarURL: hmap.ToolbarURL,
		ActiveApp:  hmap.ActiveApp,
		Verb:       a.Verb,
		Tag:        a.Tag,
		Text:       a.Text,
		Dir:        a.Dir,
		Summary:    summary,
		CreatedAt:  e.nowFn(),
	}
	if target != nil {
		pa.TargetRole = target.Role
		pa.TargetName = target.Name
		pa.TargetBBox = target.BBox
	}
	return pa
}

func (e *Engine) beginInFlight(rc *runContext, turn int, hmap protocol.HomerowMap, summary string, isCommit bool) {
	rc.record.InFlightStep = &audit.InFlightStep{
		Turn:       turn,
		FrameSeq:   hmap.FrameSeq,
		FrameHash:  hmap.FrameHash,
		ToolbarURL: hmap.ToolbarURL,
		Summary:    truncateSummary(summary),
		StartedAt:  e.nowFn(),
		IsCommit:   isCommit,
	}
	e.audit.SaveRun(rc.record)
}

func (e *Engine) clearInFlight(rc *runContext) {
	rc.record.InFlightStep = nil
	e.audit.SaveRun(rc.record)
}

func (e *Engine) resumeCommittedAction(ctx context.Context, rc *runContext, req ResumeRequest) (audit.RunRecord, error) {
	if req.Approved != nil && !*req.Approved {
		rc.record.PendingApproval = nil
		rc.pendingCommit = nil
		rc.pendingCommitEl = nil
		return e.finishRun(rc, "stopped", "commit denied by user", ""), nil
	}
	pa := rc.record.PendingApproval
	if pa == nil {
		return rc.record, errors.New("no pending approval attached to run")
	}
	if pa.Used {
		return rc.record, errors.New("pending approval has already been consumed")
	}
	if strings.TrimSpace(req.ApprovalID) != pa.ApprovalID {
		return rc.record, fmt.Errorf("approval_id mismatch (expected %s)", pa.ApprovalID)
	}
	// Mark single-use immediately before executing any worker action.
	pa.Used = true
	e.audit.SaveRun(rc.record)

	if err := e.reacquireForResume(rc); err != nil {
		return rc.record, err
	}

	liveMap, err := e.worker.CompileMap(ctx, rc.req.WorkerID, protocol.CompileMapRequest{})
	if err != nil {
		return e.pauseRun(rc, "paused_human", "pending approval invalidated: failed to verify live screen"), nil
	}
	if !approvalMatchesLiveScreen(pa, liveMap) {
		rc.record.PendingApproval = nil
		rc.pendingCommit = nil
		rc.pendingCommitEl = nil
		e.appendStep(rc, len(rc.record.Steps)+1, liveMap.FrameSeq, protocol.StripURLQuery(liveMap.ToolbarURL), "approval_check", "", 0, "approval invalidated: target screen changed", config.VerdictBlock, 0)
		return e.pauseRun(rc, "paused_human", "pending approval invalidated: target screen changed"), nil
	}

	turn := len(rc.record.Steps) + 1
	rc.recordObservation(turn, liveMap, "map", "", e)

	if step, ok := approvalExecStep(pa); ok {
		e.beginInFlight(rc, turn, liveMap, pa.Summary, true)
		execResp, eErr := e.worker.ExecSequence(ctx, rc.req.WorkerID, protocol.ExecSequenceRequest{
			FrameSeq:   liveMap.FrameSeq,
			LeaseEpoch: rc.record.LeaseEpoch,
			Steps:      []protocol.ExecStep{step},
		})
		if eErr != nil {
			e.appendStep(rc, turn, liveMap.FrameSeq, protocol.StripURLQuery(liveMap.ToolbarURL), "resume_commit", "", 0, "exec uncertain: "+truncateSummary(eErr.Error()), config.VerdictAsk, 0)
			return e.pauseRun(rc, "paused_uncertain", fmt.Sprintf("approved action %q interrupted with uncertain outcome; resume to reconcile from live screen", pa.Summary)), nil
		}
		e.clearInFlight(rc)
		if execResp.StoppedReason == "human_takeover" {
			return e.pauseRun(rc, "paused_human", "human takeover preempted approved commit"), nil
		}
		if execResp.StoppedReason != "" {
			e.appendStep(rc, turn, liveMap.FrameSeq, protocol.StripURLQuery(liveMap.ToolbarURL), "resume_commit", "", 0, fmt.Sprintf("exec stopped: %s", execResp.StoppedReason), config.VerdictBlock, 0)
			return e.pauseRun(rc, "paused_human", fmt.Sprintf("approved action stopped (%s); inspect live screen", execResp.StoppedReason)), nil
		}
		rc.lastActionTurn = turn
		e.appendStep(rc, turn, liveMap.FrameSeq, protocol.StripURLQuery(liveMap.ToolbarURL), "resume_commit", "", 0, pa.Summary, config.VerdictAllow, 0)
	} else {
		e.appendStep(rc, turn, liveMap.FrameSeq, protocol.StripURLQuery(liveMap.ToolbarURL), "resume_commit", "", 0, pa.Summary, config.VerdictAllow, 0)
	}

	rc.record.PendingApproval = nil
	rc.pendingCommit = nil
	rc.pendingCommitEl = nil
	rc.record.Status = "running"
	rc.record.PausePrompt = ""
	e.audit.SaveRun(rc.record)
	return e.loop(ctx, rc, turn)
}

func approvalMatchesLiveScreen(pa *audit.PendingApproval, live protocol.HomerowMap) bool {
	if pa.ToolbarURL != "" && live.ToolbarURL != pa.ToolbarURL {
		return false
	}
	if pa.ActiveApp != "" && live.ActiveApp != "" && !strings.EqualFold(pa.ActiveApp, live.ActiveApp) {
		return false
	}
	if pa.Tag == "" {
		return true
	}
	el := findEl(live.Elements, pa.Tag)
	if el == nil {
		return false
	}
	if pa.TargetRole != "" && el.Role != pa.TargetRole {
		return false
	}
	if pa.TargetName != "" && el.Name != pa.TargetName {
		return false
	}
	if pa.TargetBBox != [4]int{} && el.BBox != [4]int{} {
		if absInt(el.BBox[0]-pa.TargetBBox[0]) > 16 || absInt(el.BBox[1]-pa.TargetBBox[1]) > 16 ||
			absInt(el.BBox[2]-pa.TargetBBox[2]) > 24 || absInt(el.BBox[3]-pa.TargetBBox[3]) > 24 {
			return false
		}
	}
	return true
}

func approvalExecStep(pa *audit.PendingApproval) (protocol.ExecStep, bool) {
	switch pa.Verb {
	case "click", "toggle", "select", "fill":
		if pa.Tag == "" {
			return protocol.ExecStep{}, false
		}
		return protocol.ExecStep{
			Op:   pa.Verb,
			Tag:  pa.Tag,
			Text: pa.Text,
			Dir:  pa.Dir,
		}, true
	default:
		return protocol.ExecStep{}, false
	}
}

func (e *Engine) reconcileUncertainRun(ctx context.Context, rc *runContext, req ResumeRequest) (audit.RunRecord, error) {
	if req.Approved != nil && !*req.Approved {
		rc.record.InFlightStep = nil
		return e.finishRun(rc, "stopped", "uncertain run aborted by user", ""), nil
	}
	if err := e.reacquireForResume(rc); err != nil {
		return rc.record, err
	}
	freshMap, err := e.worker.CompileMap(ctx, rc.req.WorkerID, protocol.CompileMapRequest{})
	if err != nil {
		return e.pauseRun(rc, "paused_uncertain", "cannot reconcile uncertain action: worker map unavailable"), nil
	}
	turn := len(rc.record.Steps) + 1
	rc.recordObservation(turn, freshMap, "map", "", e)

	ifs := rc.record.InFlightStep
	if ifs != nil && ifs.IsCommit && freshMap.ToolbarURL == ifs.ToolbarURL && freshMap.FrameHash == ifs.FrameHash && req.Approved == nil && strings.TrimSpace(req.Note) == "" {
		e.appendStep(rc, turn, freshMap.FrameSeq, protocol.StripURLQuery(freshMap.ToolbarURL), "reconcile", "", 0, "reconcile inconclusive: screen unchanged after commit", config.VerdictAsk, 0)
		return e.pauseRun(rc, "paused_human", fmt.Sprintf("uncertain commit %q and screen unchanged; verify via noVNC or resume with approved/note", ifs.Summary)), nil
	}

	note := "reconciled from fresh observation: verify state before repeating prior action"
	if ifs != nil {
		note = fmt.Sprintf("turn %d: reconciled interrupted action %q (prior_url=%s live_url=%s); do not replay blindly if effect already occurred",
			ifs.Turn, ifs.Summary, protocol.StripURLQuery(ifs.ToolbarURL), protocol.StripURLQuery(freshMap.ToolbarURL))
	}
	if strings.TrimSpace(req.Note) != "" {
		note += " | user_note: " + strings.TrimSpace(req.Note)
	}
	rc.rememberNote(note)
	rc.record.InFlightStep = nil
	rc.record.Status = "running"
	rc.record.PausePrompt = ""
	e.appendStep(rc, turn, freshMap.FrameSeq, protocol.StripURLQuery(freshMap.ToolbarURL), "reconcile", "", 0, "reconciled uncertain step from fresh observation", config.VerdictAllow, 0)
	return e.loop(ctx, rc, turn)
}

func (e *Engine) lookupOrLoadRun(runID string) (*runContext, bool) {
	e.mu.Lock()
	rc, ok := e.runs[runID]
	e.mu.Unlock()
	if ok {
		return rc, true
	}
	rec, ok := e.audit.GetRun(runID)
	if !ok {
		return nil, false
	}
	rc = &runContext{
		req: TaskRequest{
			Goal:          rec.Goal,
			WorkerID:      rec.WorkerID,
			Mode:          rec.Mode,
			CommitGate:    rec.CommitGate,
			TriggerSource: rec.TriggerSource,
			MaxTurns:      e.cfgMgr.Config().Brain.MaxTurns,
			MaxSec:        e.cfgMgr.Config().Brain.MaxSeconds,
		},
		record:    rec,
		seenLoops: make(map[string]int),
		obsTurns:  make(map[obsKey]int),
	}
	for _, obs := range rec.Observations {
		rc.obsTurns[obsKey{frameSeq: obs.FrameSeq, kind: obs.Kind}] = len(rec.Steps)
	}
	e.mu.Lock()
	e.runs[runID] = rc
	e.mu.Unlock()
	return rc, true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
