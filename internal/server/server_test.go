package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
	"github.com/bdatdo0601/fleet-desktop/internal/worker"
	"github.com/bdatdo0601/fleet-desktop/internal/ws"
)

func TestHealthzStatusLeaseReloadAndNoVNCAsset(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	srv := New(Options{Config: cfgMgr, WorkerToken: "tok", Version: "0.1.0"})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("healthz unexpected: %d %s", rec.Code, rec.Body.String())
	}

	nvRec := httptest.NewRecorder()
	srv.ServeHTTP(nvRec, httptest.NewRequest(http.MethodGet, "/novnc/core/rfb.js", nil))
	if nvRec.Code != http.StatusOK {
		t.Fatalf("novnc rfb.js status = %d", nvRec.Code)
	}
	if ct := nvRec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("novnc rfb.js content-type = %q", ct)
	}

	idxRec := httptest.NewRecorder()
	srv.ServeHTTP(idxRec, httptest.NewRequest(http.MethodGet, "/", nil))
	idxBody := idxRec.Body.String()
	for _, want := range []string{
		"/novnc/core/rfb.js",
		"/novnc/core/input/keysym.js",
		"/novnc/core/input/keysymdef.js",
		`id="kb-input"`,
		`id="btn-kb"`,
		`id="btn-osk"`,
		`id="keybar"`,
		`id="osk"`,
		"100dvh",
	} {
		if idxRec.Code != http.StatusOK || !strings.Contains(idxBody, want) {
			t.Fatalf("index missing %q (status %d)", want, idxRec.Code)
		}
	}

	for _, asset := range []string{"/novnc/core/input/keysym.js", "/novnc/core/input/keysymdef.js"} {
		aRec := httptest.NewRecorder()
		srv.ServeHTTP(aRec, httptest.NewRequest(http.MethodGet, asset, nil))
		if aRec.Code != http.StatusOK {
			t.Fatalf("novnc asset %s status = %d", asset, aRec.Code)
		}
	}

	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, httptest.NewRequest(http.MethodPost, "/api/lease/takeover", bytes.NewBufferString(`{"reason":"sign in"}`)))
	if tkRec.Code != http.StatusOK || !strings.Contains(tkRec.Body.String(), `"owner":"human"`) {
		t.Fatalf("takeover unexpected: %d %s", tkRec.Code, tkRec.Body.String())
	}

	rlRec := httptest.NewRecorder()
	srv.ServeHTTP(rlRec, httptest.NewRequest(http.MethodPost, "/api/lease/release", nil))
	if rlRec.Code != http.StatusOK || !strings.Contains(rlRec.Body.String(), `"owner":"idle"`) {
		t.Fatalf("release unexpected: %d %s", rlRec.Code, rlRec.Body.String())
	}

	if err := os.WriteFile(cfgPath, []byte(`{"policy":{"defaultCommitGate":"auto"}}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfgRec := httptest.NewRecorder()
	srv.ServeHTTP(cfgRec, httptest.NewRequest(http.MethodPost, "/internal/config-reload", nil))
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("config reload unexpected: %d %s", cfgRec.Code, cfgRec.Body.String())
	}

	stRec := httptest.NewRecorder()
	srv.ServeHTTP(stRec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var st struct {
		CommitGate string `json:"commit_gate"`
	}
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.CommitGate != config.CommitAuto {
		t.Fatalf("commit_gate = %q, want auto", st.CommitGate)
	}
}

func TestEndToEndVNCRelayRFBPreemptionAndOpenURL(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock xvnc: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("RFB 003.008\n"))
				buf := make([]byte, 4096)
				for {
					n, rErr := conn.Read(buf)
					if n > 0 {
						_, _ = conn.Write(buf[:n])
					}
					if rErr == io.EOF || rErr != nil {
						return
					}
				}
			}(c)
		}
	}()

	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	leaseMgr := lease.New(nil)
	s := New(Options{Config: cfgMgr, Lease: leaseMgr, WorkerToken: "tok-e2e", Version: "0.1.0"})
	httpSrv := httptest.NewServer(s)
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	baseWS := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	go func() {
		_ = worker.Run(ctx, worker.Config{
			WorkerID:    "lima-e2e",
			Token:       "tok-e2e",
			PluginWSURL: baseWS + "/ws/worker",
			VNCAddr:     ln.Addr().String(),
			BackoffMin:  20 * time.Millisecond,
			BackoffMax:  100 * time.Millisecond,
			OpenURLFn: func(_ context.Context, req protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
				return protocol.OpenURLResponse{OK: true, Browser: req.Browser, PID: 1001, URL: req.URL}, nil
			},
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !s.Hub().Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.Hub().Connected() {
		t.Fatal("worker did not connect to /ws/worker")
	}

	// Acquire agent lease before opening passive VNC viewer.
	if _, err := leaseMgr.AcquireAgent("run_1", "book resy"); err != nil {
		t.Fatalf("AcquireAgent: %v", err)
	}

	vncClient, err := ws.Dial(ctx, baseWS+"/ws/vnc?worker=lima-e2e", nil, map[string]string{"Sec-WebSocket-Protocol": "binary"})
	if err != nil {
		t.Fatalf("dial /ws/vnc: %v", err)
	}
	defer vncClient.Close()
	if vncClient.Subprotocol() != "binary" {
		t.Fatalf("vnc subprotocol = %q, want binary", vncClient.Subprotocol())
	}

	op, greet, err := vncClient.ReadMessage(ctx)
	if err != nil || op != ws.OpcodeBinary || string(greet) != "RFB 003.008\n" {
		t.Fatalf("greet = (%d, %q, %v)", op, greet, err)
	}

	// Passive FramebufferUpdateRequest and hover PointerEvent must NOT preempt agent lease.
	fbReq := []byte{3, 1, 0, 0, 0, 0, 5, 0, 3, 32}
	if err := vncClient.WriteBinary(fbReq); err != nil {
		t.Fatalf("write fbReq: %v", err)
	}
	_, _, _ = vncClient.ReadMessage(ctx)
	hover := []byte{5, 0, 0, 50, 0, 50}
	if err := vncClient.WriteBinary(hover); err != nil {
		t.Fatalf("write hover: %v", err)
	}
	_, _, _ = vncClient.ReadMessage(ctx)
	if got := leaseMgr.State().Owner; got != lease.OwnerAgent {
		t.Fatalf("passive RFB traffic preempted lease: owner=%q, want agent", got)
	}

	// KeyEvent MUST preempt agent -> human.
	keyEv := []byte{4, 1, 0, 0, 0, 0, 0, 'x'}
	if err := vncClient.WriteBinary(keyEv); err != nil {
		t.Fatalf("write keyEv: %v", err)
	}
	_, _, _ = vncClient.ReadMessage(ctx)
	if got := leaseMgr.State().Owner; got != lease.OwnerHuman {
		t.Fatalf("KeyEvent did not preempt lease: owner=%q, want human", got)
	}

	// Clicked PointerEvent also preempts agent -> human after release + reacquire.
	leaseMgr.ForceRelease("reset")
	if _, err := leaseMgr.AcquireAgent("run_2", "retry"); err != nil {
		t.Fatalf("AcquireAgent run_2: %v", err)
	}
	click := []byte{5, 1, 0, 100, 0, 120}
	if err := vncClient.WriteBinary(click); err != nil {
		t.Fatalf("write click: %v", err)
	}
	_, _, _ = vncClient.ReadMessage(ctx)
	if got := leaseMgr.State().Owner; got != lease.OwnerHuman {
		t.Fatalf("click PointerEvent did not preempt lease: owner=%q, want human", got)
	}

	// Live MCP desktop_open_url dispatches to connected worker.
	mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"desktop_open_url","arguments":{"url":"https://resy.com","worker":"lima-e2e"}}}`
	mcpResp, err := http.Post(httpSrv.URL+"/mcp", "application/json", strings.NewReader(mcpBody))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer mcpResp.Body.Close()
	raw, _ := io.ReadAll(mcpResp.Body)
	if !strings.Contains(string(raw), `"isError":false`) || !strings.Contains(string(raw), "1001") {
		t.Fatalf("unexpected MCP open_url response: %s", raw)
	}
}
