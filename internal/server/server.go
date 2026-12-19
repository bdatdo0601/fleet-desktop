// Package server implements the loopback HTTP server for the fleet-desktop Fleet plugin.
package server

import (
	"context"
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

const indexHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Fleet Desktop</title>
  <style>
    :root { color-scheme: dark; font-family: system-ui, -apple-system, sans-serif; }
    * { box-sizing: border-box; }
    html, body { margin: 0; padding: 0; height: 100%; background: #0f1115; color: #e6e8ee; }
    body { display: flex; flex-direction: column; }
    header {
      display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem;
      padding: 0.5rem 0.75rem; background: #171a21; border-bottom: 1px solid #2b303c;
      font-size: 0.85rem;
    }
    .pill {
      padding: 0.2rem 0.55rem; border-radius: 999px; font-weight: 600;
      background: #2b303c; color: #c7ccd8;
    }
    .pill.ok { background: #164e34; color: #6ee7b7; }
    .pill.human { background: #5c3d11; color: #fcd34d; }
    .pill.agent { background: #1e3a5f; color: #93c5fd; }
    button, input[type="text"], input[type="url"] {
      background: #20242e; color: #e6e8ee; border: 1px solid #353b4a;
      border-radius: 6px; padding: 0.35rem 0.6rem; font-size: 0.82rem;
    }
    button { cursor: pointer; }
    button:hover { background: #2a303d; }
    .spacer { flex: 1 1 auto; }
    #screen { flex: 1 1 auto; min-height: 0; display: flex; align-items: center; justify-content: center; background: #090b0f; overflow: hidden; }
    #drawer {
      display: none; padding: 0.6rem 0.75rem; background: #14171f;
      border-top: 1px solid #2b303c; font-size: 0.8rem; max-height: 220px; overflow: auto;
    }
    #drawer.open { display: block; }
    pre { margin: 0.25rem 0 0; font-family: ui-monospace, SFMono-Regular, monospace; }
    #placeholder { color: #8c95a6; text-align: center; padding: 1.5rem; }
  </style>
</head>
<body>
  <header>
    <strong>Fleet Desktop</strong>
    <span id="worker-pill" class="pill">worker: disconnected</span>
    <span id="lease-pill" class="pill">lease: idle (0)</span>
    <button id="btn-vnc" type="button">Connect VNC</button>
    <button id="btn-takeover" type="button">Human Takeover</button>
    <button id="btn-release" type="button">Release</button>
    <input id="open-url" type="url" placeholder="https://resy.com" size="22">
    <button id="btn-open" type="button">Open URL</button>
    <input id="clip-text" type="text" placeholder="Paste clipboard / OTP" size="18">
    <button id="btn-clip" type="button">Send</button>
    <span class="spacer"></span>
    <button id="btn-drawer" type="button">Runs & Grants</button>
  </header>
  <main id="screen">
    <div id="placeholder">Click <strong>Connect VNC</strong> once <code>desktop-worker</code> is connected.</div>
  </main>
  <section id="drawer">
    <strong id="meta"></strong>
    <div style="margin-top:0.5rem"><strong>Recent Runs</strong><pre id="runs">[]</pre></div>
    <div style="margin-top:0.5rem"><strong>Active Auto Grants</strong><pre id="grants">[]</pre></div>
  </section>
  <script type="module">
    import RFB from "/novnc/core/rfb.js";

    let rfb = null;
    const screenEl = document.getElementById("screen");
    const placeholderEl = document.getElementById("placeholder");
    const btnVnc = document.getElementById("btn-vnc");

    async function refresh() {
      try {
        const r = await fetch("/api/status");
        const data = await r.json();
        const wp = document.getElementById("worker-pill");
        wp.textContent = data.worker_connected ? "worker: connected" : "worker: disconnected";
        wp.className = data.worker_connected ? "pill ok" : "pill";

        const lp = document.getElementById("lease-pill");
        lp.textContent = "lease: " + data.lease.owner + " (" + data.lease.lease_epoch + ")";
        lp.className = data.lease.owner === "human" ? "pill human" : (data.lease.owner === "agent" ? "pill agent" : "pill");

        document.getElementById("meta").textContent =
          "VM: " + data.lima_instance + " | Browser: " + data.default_browser +
          " | Mode: " + data.default_mode + " | Commit gate: " + data.commit_gate;
        document.getElementById("runs").textContent = JSON.stringify(data.recent_runs || [], null, 2);
        document.getElementById("grants").textContent = JSON.stringify(data.active_grants || [], null, 2);
      } catch (_err) {
        // Keep polling gracefully.
      }
    }

    function disconnectVNC() {
      if (rfb) {
        rfb.disconnect();
        rfb = null;
      }
      placeholderEl.style.display = "block";
      btnVnc.textContent = "Connect VNC";
    }

    function connectVNC() {
      if (rfb) {
        disconnectVNC();
        return;
      }
      placeholderEl.style.display = "none";
      const proto = location.protocol === "https:" ? "wss://" : "ws://";
      rfb = new RFB(screenEl, proto + location.host + "/ws/vnc", { wsProtocols: ["binary"] });
      rfb.scaleViewport = true;
      rfb.resizeSession = false;
      rfb.addEventListener("connect", () => {
        btnVnc.textContent = "Disconnect VNC";
      });
      rfb.addEventListener("disconnect", () => {
        rfb = null;
        placeholderEl.style.display = "block";
        btnVnc.textContent = "Connect VNC";
      });
    }

    btnVnc.addEventListener("click", connectVNC);
    document.getElementById("btn-takeover").addEventListener("click", async () => {
      await fetch("/api/lease/takeover", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ reason: "console button" })
      });
      await refresh();
    });
    document.getElementById("btn-release").addEventListener("click", async () => {
      await fetch("/api/lease/release", { method: "POST" });
      await refresh();
    });
    document.getElementById("btn-open").addEventListener("click", async () => {
      const url = document.getElementById("open-url").value.trim();
      if (!url) return;
      await fetch("/api/browser/open", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ url })
      });
    });
    document.getElementById("btn-clip").addEventListener("click", () => {
      const el = document.getElementById("clip-text");
      if (!rfb || !el.value) return;
      rfb.clipboardPasteFrom(el.value);
      el.value = "";
    });
    document.getElementById("btn-drawer").addEventListener("click", () => {
      document.getElementById("drawer").classList.toggle("open");
    });

    refresh();
    setInterval(refresh, 3000);
  </script>
</body>
</html>
`
