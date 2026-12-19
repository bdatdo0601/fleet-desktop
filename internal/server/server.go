// Package server implements the loopback HTTP server for the fleet-desktop Fleet plugin.
package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/audit"
	"github.com/bdatdo0601/fleet-desktop/internal/auth"
	"github.com/bdatdo0601/fleet-desktop/internal/brain"
	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/hub"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/llm"
	"github.com/bdatdo0601/fleet-desktop/internal/mcp"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
	"github.com/bdatdo0601/fleet-desktop/internal/ws"
)

// Server serves health, MCP, worker WS, multiplexed noVNC WS, lease control, runs API, and the embedded console.
type Server struct {
	cfgMgr    *config.Manager
	leaseMgr  *lease.Manager
	hub       *hub.Hub
	brain     *brain.Engine
	mcpSrv    *mcp.Server
	novncSrv  http.Handler
	version   string
	startedAt time.Time
	nowFn     func() time.Time
	mux       *http.ServeMux
}

// Options configures a Server instance.
type Options struct {
	Config      *config.Manager
	Lease       *lease.Manager
	Hub         *hub.Hub
	LLM         llm.Provider
	OPClient    auth.OPClient
	Audit       *audit.Store
	WorkerToken string
	Version     string
	NowFn       func() time.Time
}

// New constructs a Server with all end-to-end routes registered.
func New(opts Options) *Server {
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	leaseMgr := opts.Lease
	if leaseMgr == nil {
		leaseMgr = lease.New(nowFn)
	}
	workerHub := opts.Hub
	if workerHub == nil {
		workerHub = hub.New(hub.Options{
			WorkerToken: opts.WorkerToken,
			Config:      opts.Config,
			Lease:       leaseMgr,
			NowFn:       nowFn,
		})
	}
	var bf *auth.BlindFiller
	if opts.OPClient != nil {
		bf = &auth.BlindFiller{
			Client: opts.OPClient,
			Vault:  opts.Config.Config().Auth.OPVault,
			Send: func(ctx context.Context, workerID string, req protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error) {
				var resp protocol.TypeSecretResponse
				err := workerHub.Call(ctx, workerID, protocol.MsgTypeSecret, req, &resp)
				return resp, err
			},
		}
	}
	brainEng := brain.NewEngine(brain.EngineOptions{
		Config:      opts.Config,
		Lease:       leaseMgr,
		Worker:      brain.HubWorkerClient{Hub: workerHub},
		LLM:         opts.LLM,
		BlindFiller: bf,
		Audit:       opts.Audit,
		NowFn:       nowFn,
	})
	backend := &mcp.DefaultBackend{
		Config:  opts.Config,
		Lease:   leaseMgr,
		Hub:     workerHub,
		Brain:   brainEng,
		Version: opts.Version,
		NowFn:   nowFn,
	}
	s := &Server{
		cfgMgr:    opts.Config,
		leaseMgr:  leaseMgr,
		hub:       workerHub,
		brain:     brainEng,
		mcpSrv:    mcp.NewServer(backend, opts.Version),
		novncSrv:  newNoVNCHandler(),
		version:   opts.Version,
		startedAt: nowFn(),
		nowFn:     nowFn,
		mux:       http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/runs", s.handleListRuns)
	s.mux.HandleFunc("POST /api/runs/{id}/resume", s.handleResumeRun)
	s.mux.HandleFunc("POST /api/runs/{id}/stop", s.handleStopRun)
	s.mux.HandleFunc("POST /api/lease/takeover", s.handleLeaseTakeover)
	s.mux.HandleFunc("POST /api/lease/release", s.handleLeaseRelease)
	s.mux.HandleFunc("POST /api/browser/open", s.handleBrowserOpen)
	s.mux.HandleFunc("POST /internal/config-reload", s.handleConfigReload)
	s.mux.HandleFunc("GET /ws/worker", s.hub.ServeWorkerWS)
	s.mux.HandleFunc("GET /ws/vnc", s.handleVNCWS)
	s.mux.Handle("GET /novnc/", s.novncSrv)
	s.mux.Handle("POST /mcp", s.mcpSrv)
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
}

// ServeHTTP dispatches incoming requests to the plugin mux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Hub returns the worker hub managed by this server.
func (s *Server) Hub() *hub.Hub {
	return s.hub
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	uptime := int64(s.nowFn().Sub(s.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.version,
		"uptime_sec":       uptime,
		"worker_connected": s.hub.Connected(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	cfg := s.cfgMgr.Config()
	now := s.nowFn()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.version,
		"phase":            "e2e_v1",
		"worker_connected": s.hub.Connected(),
		"workers":          s.hub.Workers(),
		"lima_instance":    cfg.VM.LimaInstance,
		"default_browser":  cfg.VM.DefaultBrowser,
		"default_mode":     cfg.Policy.DefaultMode,
		"commit_gate":      cfg.Policy.DefaultCommitGate,
		"op_vault":         cfg.Auth.OPVault,
		"lease":            s.leaseMgr.State(),
		"active_grants":    s.cfgMgr.ActiveGrants(now),
		"recent_runs":      s.brain.ListRuns(10),
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runs": s.brain.ListRuns(50)})
}

func (s *Server) handleResumeRun(w http.ResponseWriter, r *http.Request) {
	var req brain.ResumeRequest
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
	}
	req.RunID = r.PathValue("id")
	rec, err := s.brain.ResumeTask(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

func (s *Server) handleStopRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.brain.StopTask(id, "admin UI stop")
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "run not found"})
		return
	}
	s.hub.BroadcastLease(s.leaseMgr.State())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": rec})
}

func (s *Server) handleLeaseTakeover(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	}
	reason := body.Reason
	if reason == "" {
		reason = "admin UI takeover"
	}
	st := s.leaseMgr.PreemptHuman(reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lease": st})
}

func (s *Server) handleLeaseRelease(w http.ResponseWriter, _ *http.Request) {
	st := s.leaseMgr.ForceRelease("admin UI release")
	s.hub.BroadcastLease(st)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lease": st})
}

func (s *Server) handleBrowserOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string `json:"url"`
		Browser string `json:"browser"`
		Worker  string `json:"worker"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request body"})
		return
	}
	if req.Browser == "" {
		req.Browser = s.cfgMgr.Config().VM.DefaultBrowser
	}
	var resp protocol.OpenURLResponse
	if err := s.hub.Call(r.Context(), req.Worker, protocol.MsgBrowserOpenURL, protocol.OpenURLRequest{
		URL:     req.URL,
		Browser: req.Browser,
	}, &resp); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleConfigReload(w http.ResponseWriter, _ *http.Request) {
	if err := s.cfgMgr.Reload(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVNCWS(w http.ResponseWriter, r *http.Request) {
	if !s.hub.Connected() {
		http.Error(w, hub.ErrNoWorker.Error(), http.StatusServiceUnavailable)
		return
	}
	conn, err := ws.Upgrade(w, r, "binary")
	if err != nil {
		http.Error(w, "websocket upgrade failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	vnc, err := s.hub.OpenVNC(ctx, r.URL.Query().Get("worker"))
	if err != nil {
		return
	}
	defer vnc.Close()

	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case data, ok := <-vnc.Recv():
				if !ok {
					return
				}
				if wErr := conn.WriteBinary(data); wErr != nil {
					return
				}
			}
		}
	}()

	for {
		op, payload, rErr := conn.ReadMessage(ctx)
		if rErr != nil {
			return
		}
		if op != ws.OpcodeBinary {
			continue
		}
		if protocol.IsRFBHumanInput(payload) && s.leaseMgr.State().Owner != lease.OwnerHuman {
			s.leaseMgr.PreemptHuman("noVNC input")
		}
		if sErr := vnc.Send(payload); sErr != nil {
			return
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(indexHTML))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

//go:embed index.html
var indexHTML string
