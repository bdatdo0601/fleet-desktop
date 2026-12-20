// Package mcp exposes a Streamable HTTP JSON-RPC 2.0 MCP server for fleet-desktop.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/brain"
	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/hub"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

const (
	// ProtocolVersion is the MCP protocol version advertised during initialize.
	ProtocolVersion = "2025-03-26"
	maxRequestBytes = 1 << 20
)

// Backend abstracts live desktop plugin operations used by MCP tool handlers.
type Backend interface {
	Status(ctx context.Context, runID, worker string) (map[string]any, error)
	RunTask(ctx context.Context, args map[string]any) (map[string]any, error)
	Resume(ctx context.Context, args map[string]any) (map[string]any, error)
	Stop(ctx context.Context, runID, reason string) (map[string]any, error)
	OpenURL(ctx context.Context, rawURL, browser, worker string) (map[string]any, error)
	GrantAuto(ctx context.Context, args map[string]any) (map[string]any, error)
}

// DefaultBackend wires MCP tools to live config, lease, worker hub, and staged Brain managers.
type DefaultBackend struct {
	Config  *config.Manager
	Lease   *lease.Manager
	Hub     *hub.Hub
	Brain   *brain.Engine
	Version string
	NowFn   func() time.Time
}

func (b *DefaultBackend) now() time.Time {
	if b.NowFn != nil {
		return b.NowFn()
	}
	return time.Now().UTC()
}

// Status returns plugin health, active lease, worker status, recent runs, and active grants.
func (b *DefaultBackend) Status(_ context.Context, runID, worker string) (map[string]any, error) {
	cfg := b.Config.Config()
	connected := false
	var workers []hub.WorkerInfo
	if b.Hub != nil {
		connected = b.Hub.Connected()
		workers = b.Hub.Workers()
	}
	res := map[string]any{
		"ok":               true,
		"version":          b.Version,
		"worker":           worker,
		"worker_connected": connected,
		"workers":          workers,
		"phase":            "e2e_v1",
		"lima_instance":    cfg.VM.LimaInstance,
		"default_browser":  cfg.VM.DefaultBrowser,
		"default_mode":     cfg.Policy.DefaultMode,
		"commit_gate":      cfg.Policy.DefaultCommitGate,
		"lease":            b.Lease.State(),
		"active_grants":    b.Config.ActiveGrants(b.now()),
	}
	if b.Brain != nil {
		if strings.TrimSpace(runID) != "" {
			if rec, ok := b.Brain.GetRun(runID); ok {
				res["run"] = rec
			}
		} else {
			res["recent_runs"] = b.Brain.ListRuns(5)
		}
	}
	return res, nil
}

// RunTask executes a staged desktop task through the Brain engine.
func (b *DefaultBackend) RunTask(ctx context.Context, args map[string]any) (map[string]any, error) {
	goal := strings.TrimSpace(stringArg(args, "goal"))
	if goal == "" {
		return nil, errors.New("goal is required")
	}
	if b.Brain == nil || b.Hub == nil || !b.Hub.Connected() {
		return nil, hub.ErrNoWorker
	}
	triggerSource := strings.TrimSpace(stringArg(args, "trigger_source"))
	if triggerSource == "" {
		triggerSource = "mcp_direct"
	}
	rec, err := b.Brain.StartTask(ctx, brain.TaskRequest{
		Goal:           goal,
		StartURL:       stringArg(args, "start_url"),
		WorkerID:       stringArg(args, "worker"),
		Mode:           stringArg(args, "mode"),
		Scope:          stringArg(args, "scope"),
		CommitGate:     stringArg(args, "commit_gate"),
		MaxTurns:       intArg(args, "max_turns"),
		MaxSec:         intArg(args, "max_sec"),
		AllowedOPItems: stringSliceArg(args, "allowed_op_items"),
		TriggerSource:  triggerSource,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": rec.Status != "failed", "run": rec}, nil
}

// Resume continues a paused desktop run (paused_otp, paused_commit, or paused_human).
func (b *DefaultBackend) Resume(ctx context.Context, args map[string]any) (map[string]any, error) {
	runID := strings.TrimSpace(stringArg(args, "run_id"))
	if runID == "" {
		return nil, errors.New("run_id is required")
	}
	if b.Brain == nil {
		return nil, hub.ErrNoWorker
	}
	var approved *bool
	if v, ok := args["approved"].(bool); ok {
		approved = &v
	}
	rec, err := b.Brain.ResumeTask(ctx, brain.ResumeRequest{
		RunID:      runID,
		ApprovalID: stringArg(args, "approval_id"),
		OTPCode:    stringArg(args, "otp_code"),
		Note:       stringArg(args, "note"),
		Approved:   approved,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": rec.Status != "failed", "run": rec}, nil
}

// Stop cancels an active run if present, releases agent lease, and broadcasts idle state.
func (b *DefaultBackend) Stop(_ context.Context, runID, reason string) (map[string]any, error) {
	if b.Brain != nil && strings.TrimSpace(runID) != "" {
		if rec, ok := b.Brain.StopTask(runID, reason); ok {
			if b.Hub != nil {
				b.Hub.BroadcastLease(b.Lease.State())
			}
			return map[string]any{"ok": true, "run": rec, "lease": b.Lease.State()}, nil
		}
	}
	st := b.Lease.State()
	if st.Owner == lease.OwnerAgent {
		next, err := b.Lease.Release(st.Epoch)
		if err != nil {
			return nil, err
		}
		st = next
		if b.Hub != nil {
			b.Hub.BroadcastLease(st)
		}
	}
	connected := b.Hub != nil && b.Hub.Connected()
	return map[string]any{
		"ok":               true,
		"worker_connected": connected,
		"reason":           reason,
		"lease":            st,
	}, nil
}

// OpenURL validates inputs and dispatches browser.open_url to the connected worker.
func (b *DefaultBackend) OpenURL(ctx context.Context, rawURL, browser, worker string) (map[string]any, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("url is required")
	}
	if browser != "" && browser != "chromium" && browser != "firefox" {
		return nil, fmt.Errorf("invalid browser %q (expected chromium or firefox)", browser)
	}
	if b.Hub == nil || !b.Hub.Connected() {
		return nil, hub.ErrNoWorker
	}
	if browser == "" {
		browser = b.Config.Config().VM.DefaultBrowser
	}
	var resp protocol.OpenURLResponse
	if err := b.Hub.Call(ctx, worker, protocol.MsgBrowserOpenURL, protocol.OpenURLRequest{
		URL:     strings.TrimSpace(rawURL),
		Browser: browser,
	}, &resp); err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":      resp.OK,
		"browser": resp.Browser,
		"pid":     resp.PID,
		"url":     resp.URL,
	}, nil
}

// GrantAuto manages user-authorized per-site and timed commit_gate: auto grants.
func (b *DefaultBackend) GrantAuto(_ context.Context, args map[string]any) (map[string]any, error) {
	action := strings.ToLower(strings.TrimSpace(stringArg(args, "action")))
	if action == "" {
		action = "list"
	}
	triggerSource := strings.TrimSpace(stringArg(args, "trigger_source"))
	now := b.now()

	switch action {
	case "list":
		return map[string]any{
			"ok":     true,
			"grants": b.Config.ActiveGrants(now),
		}, nil
	case "grant":
		domain := strings.TrimSpace(stringArg(args, "domain"))
		if domain == "" {
			return nil, errors.New("domain is required for grant action")
		}
		expiresAt, err := resolveDurationExpiry(stringArg(args, "duration"), now)
		if err != nil {
			return nil, err
		}
		allowCommit := true
		if v, ok := args["allow_commit"].(bool); ok {
			allowCommit = v
		}
		grant, err := b.Config.GrantAuto(config.AutoGrant{
			Domain:       domain,
			AllowCommit:  allowCommit,
			ExpiresAt:    expiresAt,
			AllowActions: stringSliceArg(args, "allow_actions"),
		}, triggerSource)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":    true,
			"grant": grant,
		}, nil
	case "revoke":
		domain := strings.TrimSpace(stringArg(args, "domain"))
		if domain == "" {
			return nil, errors.New("domain is required for revoke action")
		}
		removed, err := b.Config.RevokeAuto(domain, triggerSource)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":      true,
			"removed": removed,
			"domain":  domain,
		}, nil
	default:
		return nil, fmt.Errorf("invalid action %q (expected grant, list, or revoke)", action)
	}
}

func resolveDurationExpiry(duration string, now time.Time) (string, error) {
	switch strings.ToLower(strings.TrimSpace(duration)) {
	case "", "session", "topic":
		return "", nil
	case "ttl_15m":
		return now.Add(15 * time.Minute).Format(time.RFC3339), nil
	case "ttl_30m":
		return now.Add(30 * time.Minute).Format(time.RFC3339), nil
	case "ttl_2h":
		return now.Add(2 * time.Hour).Format(time.RFC3339), nil
	default:
		return "", fmt.Errorf("invalid duration %q (expected ttl_15m, ttl_30m, ttl_2h, topic, or session)", duration)
	}
}

// Server serves Streamable HTTP MCP JSON-RPC 2.0 requests.
type Server struct {
	backend Backend
	version string
}

// NewServer constructs an MCP HTTP handler backed by backend.
func NewServer(backend Backend, version string) *Server {
	return &Server{backend: backend, version: version}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// ServeHTTP handles POST /mcp JSON-RPC messages.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}
	if req.Method == "notifications/initialized" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "fleet-desktop",
					"version": s.version,
				},
			},
		})
	case "tools/list":
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
		})
	case "tools/call":
		s.handleToolCall(w, r, req)
	default:
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		})
	}
}

func (s *Server) handleToolCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
		})
		return
	}
	args := params.Arguments
	if args == nil {
		args = map[string]any{}
	}

	var (
		res map[string]any
		err error
	)
	switch params.Name {
	case "desktop_run_task":
		res, err = s.backend.RunTask(r.Context(), args)
	case "desktop_status":
		res, err = s.backend.Status(r.Context(), stringArg(args, "run_id"), stringArg(args, "worker"))
	case "desktop_resume":
		res, err = s.backend.Resume(r.Context(), args)
	case "desktop_stop":
		res, err = s.backend.Stop(r.Context(), stringArg(args, "run_id"), stringArg(args, "reason"))
	case "desktop_open_url":
		res, err = s.backend.OpenURL(r.Context(), stringArg(args, "url"), stringArg(args, "browser"), stringArg(args, "worker"))
	case "desktop_grant_auto":
		res, err = s.backend.GrantAuto(r.Context(), args)
	default:
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: "unknown tool: " + params.Name},
		})
		return
	}

	if err != nil {
		writeJSONRPC(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
			},
		})
		return
	}
	raw, _ := json.Marshal(res)
	writeJSONRPC(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"isError": false,
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
		},
	})
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "desktop_run_task",
			"description": "Start or queue a staged desktop task against an online desktop-worker.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"goal"},
				"properties": map[string]any{
					"goal":             map[string]any{"type": "string"},
					"start_url":        map[string]any{"type": "string"},
					"worker":           map[string]any{"type": "string"},
					"mode":             map[string]any{"type": "string", "enum": []string{"read_only", "scoped_auto", "auto"}},
					"scope":            map[string]any{"type": "string"},
					"commit_gate":      map[string]any{"type": "string", "enum": []string{"ask", "auto"}},
					"max_turns":        map[string]any{"type": "integer"},
					"max_sec":          map[string]any{"type": "integer"},
					"allowed_op_items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
			},
		},
		{
			"name":        "desktop_status",
			"description": "Return worker connection status, active control lease, grants, and run state.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"worker": map[string]any{"type": "string"},
				},
			},
		},
		{
			"name":        "desktop_resume",
			"description": "Resume a run paused for need_human, need_otp, confirm_commit (requires approval_id), or paused_uncertain.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"run_id"},
				"properties": map[string]any{
					"run_id":      map[string]any{"type": "string"},
					"approval_id": map[string]any{"type": "string"},
					"approved":    map[string]any{"type": "boolean"},
					"otp_code":    map[string]any{"type": "string"},
					"note":        map[string]any{"type": "string"},
				},
			},
		},
		{
			"name":        "desktop_stop",
			"description": "Cancel the active run, release held inputs, and return the desktop to idle.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"reason": map[string]any{"type": "string"},
				},
			},
		},
		{
			"name":        "desktop_open_url",
			"description": "Open a URL in the persistent VM browser profile for manual sign-in or inspection.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"url"},
				"properties": map[string]any{
					"url":     map[string]any{"type": "string"},
					"browser": map[string]any{"type": "string", "enum": []string{"chromium", "firefox"}},
					"worker":  map[string]any{"type": "string"},
				},
			},
		},
		{
			"name":        "desktop_grant_auto",
			"description": "Grant, list, or revoke user-authorized per-site or timed commit_gate: auto grants.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "enum": []string{"grant", "list", "revoke"}},
					"domain":         map[string]any{"type": "string"},
					"duration":       map[string]any{"type": "string", "enum": []string{"ttl_15m", "ttl_30m", "ttl_2h", "topic", "session"}},
					"allow_commit":   map[string]any{"type": "boolean"},
					"allow_actions":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"trigger_source": map[string]any{"type": "string"},
				},
			},
		},
	}
}

func stringArg(args map[string]any, key string) string {
	v, ok := args[key].(string)
	if !ok {
		return ""
	}
	return v
}

func intArg(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func stringSliceArg(args map[string]any, key string) []string {
	raw, ok := args[key].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func writeJSONRPC(w http.ResponseWriter, code int, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
}
