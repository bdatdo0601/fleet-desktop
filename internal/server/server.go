// Package server implements the loopback HTTP server for the fleet-desktop Fleet plugin.
package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/mcp"
)

// Server serves health, MCP, lease control, config reload, and the Phase 1 admin console.
type Server struct {
	cfgMgr    *config.Manager
	leaseMgr  *lease.Manager
	mcpSrv    *mcp.Server
	version   string
	startedAt time.Time
	nowFn     func() time.Time
	mux       *http.ServeMux
}

// Options configures a Server instance.
type Options struct {
	Config  *config.Manager
	Lease   *lease.Manager
	Version string
	NowFn   func() time.Time
}

// New constructs a Server with all Phase 1 routes registered.
func New(opts Options) *Server {
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	leaseMgr := opts.Lease
	if leaseMgr == nil {
		leaseMgr = lease.New(nowFn)
	}
	backend := &mcp.DefaultBackend{
		Config:  opts.Config,
		Lease:   leaseMgr,
		Version: opts.Version,
		NowFn:   nowFn,
	}
	s := &Server{
		cfgMgr:    opts.Config,
		leaseMgr:  leaseMgr,
		mcpSrv:    mcp.NewServer(backend, opts.Version),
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
	s.mux.HandleFunc("POST /api/lease/takeover", s.handleLeaseTakeover)
	s.mux.HandleFunc("POST /api/lease/release", s.handleLeaseRelease)
	s.mux.HandleFunc("POST /internal/config-reload", s.handleConfigReload)
	s.mux.Handle("POST /mcp", s.mcpSrv)
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
}

// ServeHTTP dispatches incoming requests to the plugin mux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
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
		"worker_connected": false,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	cfg := s.cfgMgr.Config()
	now := s.nowFn()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.version,
		"phase":            "phase1_scaffold",
		"worker_connected": false,
		"lima_instance":    cfg.VM.LimaInstance,
		"default_browser":  cfg.VM.DefaultBrowser,
		"default_mode":     cfg.Policy.DefaultMode,
		"commit_gate":      cfg.Policy.DefaultCommitGate,
		"op_vault":         cfg.Auth.OPVault,
		"lease":            s.leaseMgr.State(),
		"active_grants":    s.cfgMgr.ActiveGrants(now),
	})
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
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lease": st})
}

func (s *Server) handleConfigReload(w http.ResponseWriter, _ *http.Request) {
	if err := s.cfgMgr.Reload(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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

const indexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Fleet Desktop</title>
  <style>
    :root { color-scheme: dark light; font-family: system-ui, -apple-system, sans-serif; }
    body { max-width: 760px; margin: 2rem auto; padding: 0 1rem; line-height: 1.5; }
    .card { border: 1px solid #8884; border-radius: 10px; padding: 1rem 1.25rem; margin: 1rem 0; }
    .row { display: flex; gap: 0.75rem; flex-wrap: wrap; align-items: center; }
    button { padding: 0.5rem 0.9rem; border-radius: 6px; border: 1px solid #8886; cursor: pointer; }
    code, pre { font-family: ui-monospace, SFMono-Regular, monospace; font-size: 0.9rem; }
  </style>
</head>
<body>
  <h1>Fleet Desktop</h1>
  <p>Isolated Linux desktop control console (Phase 1 scaffold). Embedded noVNC attaches once <code>desktop-worker</code> connects.</p>
  <div class="card">
    <div class="row">
      <strong>Lease:</strong> <span id="lease-owner">loading</span>
      <span>(epoch <code id="lease-epoch">-</code>)</span>
      <strong>Worker:</strong> <span id="worker-state">disconnected</span>
    </div>
    <p id="meta"></p>
    <div class="row">
      <button id="btn-takeover" type="button">Human Takeover</button>
      <button id="btn-release" type="button">Release to Idle</button>
      <button id="btn-refresh" type="button">Refresh</button>
    </div>
  </div>
  <div class="card">
    <strong>Active Auto Grants</strong>
    <pre id="grants">[]</pre>
  </div>
  <script>
    async function refresh() {
      const r = await fetch("/api/status");
      const data = await r.json();
      document.getElementById("lease-owner").textContent = data.lease.owner;
      document.getElementById("lease-epoch").textContent = String(data.lease.lease_epoch);
      document.getElementById("worker-state").textContent = data.worker_connected ? "connected" : "disconnected";
      document.getElementById("meta").textContent =
        "VM: " + data.lima_instance + " | Browser: " + data.default_browser +
        " | Mode: " + data.default_mode + " | Commit gate: " + data.commit_gate;
      document.getElementById("grants").textContent = JSON.stringify(data.active_grants || [], null, 2);
    }
    document.getElementById("btn-takeover").addEventListener("click", async () => {
      await fetch("/api/lease/takeover", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ reason: "console button" }) });
      await refresh();
    });
    document.getElementById("btn-release").addEventListener("click", async () => {
      await fetch("/api/lease/release", { method: "POST" });
      await refresh();
    });
    document.getElementById("btn-refresh").addEventListener("click", refresh);
    refresh();
  </script>
</body>
</html>
`
