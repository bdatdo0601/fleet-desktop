package worker

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/hub"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

type mockOS struct {
	mu           sync.Mutex
	toolbarURL   string
	activeApp    string
	elements     []protocol.Element
	execCount    int
	lastSecret   string
	shiftURLAt   int
	onExecBefore func(step protocol.ExecStep)
}

func (m *mockOS) Capture(_ context.Context, _ protocol.CaptureRequest) ([]byte, string, protocol.DisplayGeometry, error) {
	return []byte("fake-jpeg"), "sha256:fake", protocol.DisplayGeometry{Width: 1280, Height: 800}, nil
}

func (m *mockOS) CompileMap(_ context.Context, frameSeq uint32, frameHash string, _ protocol.CompileMapRequest) (protocol.HomerowMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	app := m.activeApp
	if app == "" {
		app = "chromium"
	}
	els := m.elements
	if els == nil {
		els = []protocol.Element{
			{Tag: "E1", Role: "password", Name: "", BBox: [4]int{100, 100, 200, 36}, Center: [2]int{200, 118}},
			{Tag: "B1", Role: "button", Name: "Submit", BBox: [4]int{100, 160, 100, 36}, Center: [2]int{150, 178}},
		}
	}
	return protocol.HomerowMap{
		FrameSeq:   frameSeq,
		FrameHash:  frameHash,
		Viewport:   [2]int{1280, 800},
		ActiveApp:  app,
		ToolbarURL: m.toolbarURL,
		Elements:   els,
	}, nil
}

func (m *mockOS) ReadText(_ context.Context, _ string) (protocol.ReadResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return protocol.ReadResponse{ToolbarURL: m.toolbarURL, Text: "Reservation confirmed"}, nil
}

func (m *mockOS) ExecStep(_ context.Context, step protocol.ExecStep, _ *protocol.Element) error {
	m.mu.Lock()
	cb := m.onExecBefore
	m.mu.Unlock()
	if cb != nil {
		cb(step)
	}
	m.mu.Lock()
	m.execCount++
	if m.shiftURLAt > 0 && m.execCount == m.shiftURLAt {
		m.toolbarURL = "https://other.example.com/shifted"
	}
	m.mu.Unlock()
	return nil
}

func (m *mockOS) TypeSecret(_ context.Context, _ protocol.Element, value []byte) error {
	m.mu.Lock()
	m.lastSecret = string(value)
	m.mu.Unlock()
	return nil
}

func startMockVNC(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock VNC: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("RFB 003.008\n"))
				buf := make([]byte, 4096)
				for {
					n, rErr := conn.Read(buf)
					if n > 0 {
						_, _ = conn.Write(append([]byte("echo:"), buf[:n]...))
					}
					if rErr == io.EOF || rErr != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestWorkerConnectsHandlesOpenURLAndVNCRelay(t *testing.T) {
	t.Parallel()
	vncAddr := startMockVNC(t)
	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	leaseMgr := lease.New(nil)
	h := hub.New(hub.Options{WorkerToken: "tok-e2e", Config: cfgMgr, Lease: leaseMgr})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWorkerWS))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var opened protocol.OpenURLRequest
	osMock := &mockOS{toolbarURL: "https://resy.com/login"}
	go func() {
		_ = Run(ctx, Config{
			WorkerID:    "test-vm",
			Token:       "tok-e2e",
			PluginWSURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
			VNCAddr:     vncAddr,
			OSBackend:   osMock,
			BackoffMin:  20 * time.Millisecond,
			BackoffMax:  100 * time.Millisecond,
			OpenURLFn: func(_ context.Context, req protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
				opened = req
				return protocol.OpenURLResponse{OK: true, Browser: "chromium", PID: 4242, URL: req.URL}, nil
			},
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !h.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !h.Connected() {
		t.Fatal("worker did not connect")
	}

	// Capture screen binary frame correlation.
	capResp, jpg, err := h.CaptureScreen(ctx, "test-vm", protocol.CaptureRequest{MaxWidth: 800})
	if err != nil || string(jpg) != "fake-jpeg" || capResp.FrameHash != "sha256:fake" {
		t.Fatalf("CaptureScreen unexpected: resp=%+v jpg=%q err=%v", capResp, jpg, err)
	}

	// CompileMap & ReadText.
	var hmap protocol.HomerowMap
	if err := h.Call(ctx, "test-vm", protocol.MsgScreenCompileMap, protocol.CompileMapRequest{}, &hmap); err != nil {
		t.Fatalf("compile_map: %v", err)
	}
	if hmap.ToolbarURL != "https://resy.com/login" || len(hmap.Elements) != 2 {
		t.Fatalf("unexpected hmap: %+v", hmap)
	}
	var readResp protocol.ReadResponse
	if err := h.Call(ctx, "test-vm", protocol.MsgScreenRead, protocol.ReadRequest{Target: "page"}, &readResp); err != nil {
		t.Fatalf("read: %v", err)
	}
	if readResp.Text != "Reservation confirmed" {
		t.Fatalf("unexpected readResp: %+v", readResp)
	}

	// TypeSecret origin mismatch rejected.
	agentLease, err := leaseMgr.AcquireAgent("r1", "login")
	if err != nil {
		t.Fatalf("AcquireAgent: %v", err)
	}
	time.Sleep(30 * time.Millisecond) // allow lease.update delivery
	var secResp protocol.TypeSecretResponse
	if err := h.Call(ctx, "test-vm", protocol.MsgTypeSecret, protocol.TypeSecretRequest{
		FrameSeq:       hmap.FrameSeq,
		LeaseEpoch:     agentLease.Epoch,
		Tag:            "E1",
		ExpectedRole:   "password",
		ExpectedOrigin: "https://evil.com",
		Value:          "super-secret",
	}, &secResp); err != nil || secResp.OK || secResp.Error != "origin_mismatch" {
		t.Fatalf("expected origin_mismatch, got resp=%+v err=%v", secResp, err)
	}

	// TypeSecret valid origin succeeds and clears secret after call.
	if err := h.Call(ctx, "test-vm", protocol.MsgTypeSecret, protocol.TypeSecretRequest{
		FrameSeq:       hmap.FrameSeq,
		LeaseEpoch:     agentLease.Epoch,
		Tag:            "E1",
		ExpectedRole:   "password",
		ExpectedOrigin: "https://resy.com",
		Value:          "pw-123",
	}, &secResp); err != nil || !secResp.OK {
		t.Fatalf("expected type_secret ok, got resp=%+v err=%v", secResp, err)
	}

	// ExecSequence aborts mid-sequence on screen_changed.
	osMock.mu.Lock()
	osMock.shiftURLAt = 1
	osMock.execCount = 0
	osMock.mu.Unlock()
	var execResp protocol.ExecSequenceResponse
	if err := h.Call(ctx, "test-vm", protocol.MsgExecSequence, protocol.ExecSequenceRequest{
		FrameSeq:   hmap.FrameSeq,
		LeaseEpoch: agentLease.Epoch,
		Steps:      []protocol.ExecStep{{Op: "click", Tag: "B1"}, {Op: "click", Tag: "B1"}},
	}, &execResp); err != nil {
		t.Fatalf("exec_sequence: %v", err)
	}
	if execResp.OK || execResp.Executed != 1 || execResp.StoppedReason != "screen_changed" {
		t.Fatalf("expected screen_changed after 1 step, got %+v", execResp)
	}

	// ExecSequence rejected after human takeover.
	leaseMgr.PreemptHuman("user clicked")
	time.Sleep(30 * time.Millisecond)
	if err := h.Call(ctx, "test-vm", protocol.MsgExecSequence, protocol.ExecSequenceRequest{
		FrameSeq:   hmap.FrameSeq,
		LeaseEpoch: agentLease.Epoch,
		Steps:      []protocol.ExecStep{{Op: "click", Tag: "B1"}},
	}, &execResp); err != nil || execResp.StoppedReason != "human_takeover" {
		t.Fatalf("expected human_takeover, got resp=%+v err=%v", execResp, err)
	}

	// OpenURL & VNC relay.
	var openResp protocol.OpenURLResponse
	if err := h.Call(ctx, "test-vm", protocol.MsgBrowserOpenURL, protocol.OpenURLRequest{URL: "https://resy.com", Browser: "chromium"}, &openResp); err != nil {
		t.Fatalf("open_url RPC failed: %v", err)
	}
	if !openResp.OK || openResp.PID != 4242 || opened.URL != "https://resy.com" {
		t.Fatalf("unexpected openResp=%+v opened=%+v", openResp, opened)
	}

	vnc, err := h.OpenVNC(ctx, "test-vm")
	if err != nil {
		t.Fatalf("OpenVNC: %v", err)
	}
	defer vnc.Close()
	select {
	case greet := <-vnc.Recv():
		if !bytes.Equal(greet, []byte("RFB 003.008\n")) {
			t.Fatalf("greeting = %q", greet)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for RFB greeting")
	}
	if err := vnc.Send([]byte("ping")); err != nil {
		t.Fatalf("vnc.Send: %v", err)
	}
	select {
	case echo := <-vnc.Recv():
		if !bytes.Equal(echo, []byte("echo:ping")) {
			t.Fatalf("echo = %q", echo)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for RFB echo")
	}
}

func TestChromiumArgsKeepAccessibilityAndHideCrashBubble(t *testing.T) {
	t.Parallel()
	args := chromiumArgs("/var/lib/fleet-desktop/profiles/chromium", "https://resy.com")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--force-renderer-accessibility", "--hide-crash-restore-bubble", "--user-data-dir=/var/lib/fleet-desktop/profiles/chromium"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("chromiumArgs = %q, missing %s", args, want)
		}
	}
	for _, banned := range []string{"--enable-automation", "--remote-debugging-port"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("chromiumArgs = %q, must not contain %s", args, banned)
		}
	}
	if args[len(args)-1] != "https://resy.com" {
		t.Fatalf("URL must be the last argument, got %q", args)
	}
}

func TestWorkerPreflightChecksStepZeroFocusGeometryOcclusionAndTypeSecret(t *testing.T) {
	t.Parallel()
	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	leaseMgr := lease.New(nil)
	h := hub.New(hub.Options{WorkerToken: "tok-preflight", Config: cfgMgr, Lease: leaseMgr})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWorkerWS))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	osMock := &mockOS{toolbarURL: "https://resy.com/login", activeApp: "chromium"}
	go func() {
		_ = Run(ctx, Config{
			WorkerID:    "pf-vm",
			Token:       "tok-preflight",
			PluginWSURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
			OSBackend:   osMock,
			BackoffMin:  20 * time.Millisecond,
			BackoffMax:  100 * time.Millisecond,
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !h.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !h.Connected() {
		t.Fatal("worker did not connect")
	}

	var hmap protocol.HomerowMap
	if err := h.Call(ctx, "pf-vm", protocol.MsgScreenCompileMap, protocol.CompileMapRequest{}, &hmap); err != nil {
		t.Fatalf("compile_map: %v", err)
	}
	agentLease, err := leaseMgr.AcquireAgent("r-pf", "preflight")
	if err != nil {
		t.Fatalf("AcquireAgent: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	// 1. Focus switched to another app before step 0 -> focus_changed.
	osMock.mu.Lock()
	osMock.activeApp = "xterm"
	osMock.mu.Unlock()
	var execResp protocol.ExecSequenceResponse
	if err := h.Call(ctx, "pf-vm", protocol.MsgExecSequence, protocol.ExecSequenceRequest{
		FrameSeq: hmap.FrameSeq, LeaseEpoch: agentLease.Epoch,
		Steps: []protocol.ExecStep{{Op: "click", Tag: "B1"}},
	}, &execResp); err != nil || execResp.StoppedReason != "focus_changed" || execResp.Executed != 0 {
		t.Fatalf("expected focus_changed at step 0, got resp=%+v err=%v", execResp, err)
	}

	// 2. Geometry shifted (>16px) before step 0 -> geometry_changed.
	osMock.mu.Lock()
	osMock.activeApp = "chromium"
	osMock.elements = []protocol.Element{
		{Tag: "E1", Role: "password", Name: "", BBox: [4]int{100, 100, 200, 36}, Center: [2]int{200, 118}},
		{Tag: "B1", Role: "button", Name: "Submit", BBox: [4]int{100, 260, 100, 36}, Center: [2]int{150, 278}},
	}
	osMock.mu.Unlock()
	if err := h.Call(ctx, "pf-vm", protocol.MsgExecSequence, protocol.ExecSequenceRequest{
		FrameSeq: hmap.FrameSeq, LeaseEpoch: agentLease.Epoch,
		Steps: []protocol.ExecStep{{Op: "click", Tag: "B1"}},
	}, &execResp); err != nil || execResp.StoppedReason != "geometry_changed" || execResp.Executed != 0 {
		t.Fatalf("expected geometry_changed at step 0, got resp=%+v err=%v", execResp, err)
	}

	// 3. Target disappeared (occluded by modal) before step 0 -> node_mismatch.
	osMock.mu.Lock()
	osMock.elements = []protocol.Element{
		{Tag: "E1", Role: "password", Name: "", BBox: [4]int{100, 100, 200, 36}, Center: [2]int{200, 118}},
	}
	osMock.mu.Unlock()
	if err := h.Call(ctx, "pf-vm", protocol.MsgExecSequence, protocol.ExecSequenceRequest{
		FrameSeq: hmap.FrameSeq, LeaseEpoch: agentLease.Epoch,
		Steps: []protocol.ExecStep{{Op: "click", Tag: "B1"}},
	}, &execResp); err != nil || execResp.StoppedReason != "node_mismatch" || execResp.Executed != 0 {
		t.Fatalf("expected node_mismatch at step 0, got resp=%+v err=%v", execResp, err)
	}

	// 4. TypeSecret live origin shift fails closed.
	osMock.mu.Lock()
	osMock.elements = nil
	osMock.toolbarURL = "https://phish.example.com/login"
	osMock.mu.Unlock()
	var secResp protocol.TypeSecretResponse
	if err := h.Call(ctx, "pf-vm", protocol.MsgTypeSecret, protocol.TypeSecretRequest{
		FrameSeq: hmap.FrameSeq, LeaseEpoch: agentLease.Epoch,
		Tag: "E1", ExpectedRole: "password", ExpectedOrigin: "https://resy.com", Value: "secret",
	}, &secResp); err != nil || secResp.OK || secResp.Error != "screen_changed" {
		t.Fatalf("expected TypeSecret screen_changed on live URL shift, got resp=%+v err=%v", secResp, err)
	}
}
