// Package worker implements the outbound desktop-worker daemon that runs inside
// the isolated Linux desktop VM (or standalone Linux desktop node).
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
	"github.com/bdatdo0601/fleet-desktop/internal/ws"
)

// Config configures one desktop-worker instance.
type Config struct {
	WorkerID    string
	Token       string
	PluginWSURL string
	Version     string
	Display     string
	VNCAddr     string
	ProfilesDir string
	BackoffMin  time.Duration
	BackoffMax  time.Duration
	OSBackend   OSBackend
	OpenURLFn   func(ctx context.Context, req protocol.OpenURLRequest) (protocol.OpenURLResponse, error)
}

func (c *Config) normalize() {
	if c.BackoffMin <= 0 {
		c.BackoffMin = time.Second
	}
	if c.BackoffMax < c.BackoffMin {
		c.BackoffMax = 30 * time.Second
	}
	if c.Display == "" {
		c.Display = ":1"
	}
	if c.VNCAddr == "" {
		c.VNCAddr = "127.0.0.1:5901"
	}
	if c.ProfilesDir == "" {
		c.ProfilesDir = "/var/lib/fleet-desktop/profiles"
	}
	if c.WorkerID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "desktop-worker"
		}
		c.WorkerID = host
	}
	if c.OSBackend == nil {
		c.OSBackend = NewLinuxOSBackend(c.Display)
	}
}

// Run maintains a persistent outbound WebSocket connection to the plugin hub
// with exponential reconnect backoff until ctx is cancelled.
func Run(ctx context.Context, cfg Config) error {
	cfg.normalize()
	if strings.TrimSpace(cfg.Token) == "" {
		return errors.New("WORKER_TOKEN is required")
	}
	if strings.TrimSpace(cfg.PluginWSURL) == "" {
		return errors.New("PLUGIN_WS_URL is required")
	}

	backoff := cfg.BackoffMin
	for {
		if ctx.Err() != nil {
			return nil
		}
		start := time.Now()
		err := runOnce(ctx, cfg)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > 10*time.Second {
			backoff = cfg.BackoffMin
		}
		log.Printf("desktop-worker: disconnected (%v); reconnecting in %s", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > cfg.BackoffMax {
			backoff = cfg.BackoffMax
		}
	}
}

type session struct {
	cfg       Config
	conn      *ws.Conn
	leaseMu   sync.RWMutex
	lease     protocol.LeaseUpdate
	mapMu     sync.RWMutex
	lastMap   protocol.HomerowMap
	frameSeq  atomic.Uint32
	vncMu     sync.Mutex
	vncConns  map[uint32]net.Conn
	writeDone chan struct{}
}

func (s *session) sendEnvelope(env protocol.Envelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return s.conn.WriteText(raw)
}

func (s *session) replyRPC(id string, ok bool, errMsg string, data any) {
	var rawData json.RawMessage
	if data != nil {
		if b, err := json.Marshal(data); err == nil {
			rawData = b
		}
	}
	respData, _ := json.Marshal(protocol.RPCResponseEnvelope{
		OK:    ok,
		Error: errMsg,
		Data:  rawData,
	})
	_ = s.sendEnvelope(protocol.Envelope{
		Type: protocol.MsgRPCResponse,
		ID:   id,
		TS:   float64(time.Now().UnixNano()) / 1e9,
		Data: respData,
	})
}

func (s *session) closeAllVNC() {
	s.vncMu.Lock()
	list := make([]net.Conn, 0, len(s.vncConns))
	for id, c := range s.vncConns {
		delete(s.vncConns, id)
		list = append(list, c)
	}
	s.vncMu.Unlock()
	for _, c := range list {
		_ = c.Close()
	}
}

func runOnce(ctx context.Context, cfg Config) error {
	headers := map[string]string{
		"Authorization": "Bearer " + cfg.Token,
	}
	conn, err := ws.Dial(ctx, cfg.PluginWSURL, nil, headers)
	if err != nil {
		return err
	}
	defer conn.Close()

	s := &session{
		cfg:       cfg,
		conn:      conn,
		vncConns:  make(map[uint32]net.Conn),
		writeDone: make(chan struct{}),
	}
	defer s.closeAllVNC()

	hostname, _ := os.Hostname()
	helloData, _ := json.Marshal(protocol.WorkerHello{
		WorkerID:   cfg.WorkerID,
		Hostname:   hostname,
		Arch:       runtime.GOARCH,
		OS:         runtime.GOOS,
		Version:    cfg.Version,
		Display:    protocol.DisplayGeometry{Width: 1280, Height: 800},
		Browsers:   DiscoverBrowsers(),
		ATSPIReady: probeATSPI(cfg.Display),
		XTestReady: runtime.GOOS == "linux" && cfg.Display != "" && findAnyExecutable("xdotool") != "",
	})
	if err := s.sendEnvelope(protocol.Envelope{
		Type: protocol.MsgWorkerHello,
		ID:   "hello_1",
		TS:   float64(time.Now().UnixNano()) / 1e9,
		Data: helloData,
	}); err != nil {
		return err
	}

	op, raw, err := conn.ReadMessage(ctx)
	if err != nil {
		return fmt.Errorf("read plugin.welcome: %w", err)
	}
	if op != ws.OpcodeText {
		return errors.New("expected text plugin.welcome frame")
	}
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != protocol.MsgPluginWelcome {
		return fmt.Errorf("unexpected handshake frame: %s", raw)
	}

	log.Printf("desktop-worker: connected to %s as %s (browsers=%v)", cfg.PluginWSURL, cfg.WorkerID, DiscoverBrowsers())

	for {
		op, payload, err := conn.ReadMessage(ctx)
		if err != nil {
			return err
		}
		switch op {
		case ws.OpcodeText:
			s.handleText(ctx, payload)
		case ws.OpcodeBinary:
			s.handleBinary(payload)
		}
	}
}

func (s *session) handleText(ctx context.Context, raw []byte) {
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	switch env.Type {
	case protocol.MsgLeaseUpdate:
		var lu protocol.LeaseUpdate
		if json.Unmarshal(env.Data, &lu) != nil {
			return
		}
		s.leaseMu.Lock()
		if lu.LeaseEpoch >= s.lease.LeaseEpoch {
			s.lease = lu
		}
		s.leaseMu.Unlock()
	case protocol.MsgWorkerPing:
		s.replyRPC(env.ID, true, "", map[string]any{"ok": true})
	case protocol.MsgBrowserOpenURL:
		var req protocol.OpenURLRequest
		if err := json.Unmarshal(env.Data, &req); err != nil {
			s.replyRPC(env.ID, false, "invalid browser.open_url payload: "+err.Error(), nil)
			return
		}
		fn := s.cfg.OpenURLFn
		if fn == nil {
			fn = func(c context.Context, r protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
				return launchBrowserURL(c, s.cfg, r)
			}
		}
		res, err := fn(ctx, req)
		if err != nil {
			s.replyRPC(env.ID, false, err.Error(), nil)
			return
		}
		s.replyRPC(env.ID, true, "", res)
	case protocol.MsgScreenCapture:
		var req protocol.CaptureRequest
		_ = json.Unmarshal(env.Data, &req)
		s.handleCapture(ctx, env.ID, req)
	case protocol.MsgScreenCompileMap:
		var req protocol.CompileMapRequest
		_ = json.Unmarshal(env.Data, &req)
		s.handleCompileMap(ctx, env.ID, req)
	case protocol.MsgScreenRead:
		var req protocol.ReadRequest
		_ = json.Unmarshal(env.Data, &req)
		s.handleRead(ctx, env.ID, req)
	case protocol.MsgExecSequence:
		var req protocol.ExecSequenceRequest
		if err := json.Unmarshal(env.Data, &req); err != nil {
			s.replyRPC(env.ID, false, "invalid exec_sequence payload: "+err.Error(), nil)
			return
		}
		s.handleExecSequence(ctx, env.ID, req)
	case protocol.MsgTypeSecret:
		var req protocol.TypeSecretRequest
		if err := json.Unmarshal(env.Data, &req); err != nil {
			s.replyRPC(env.ID, false, "invalid type_secret payload: "+err.Error(), nil)
			return
		}
		s.handleTypeSecret(ctx, env.ID, req)
	case protocol.MsgVNCStream:
		var ctrl protocol.VNCStreamControl
		if err := json.Unmarshal(env.Data, &ctrl); err != nil {
			s.replyRPC(env.ID, false, "invalid vnc.stream payload: "+err.Error(), nil)
			return
		}
		switch ctrl.Action {
		case "open":
			if err := s.openVNCStream(ctx, ctrl.StreamID); err != nil {
				s.replyRPC(env.ID, false, err.Error(), nil)
				return
			}
			s.replyRPC(env.ID, true, "", ctrl)
		case "close":
			s.closeVNCStream(ctrl.StreamID)
		}
	}
}

func (s *session) handleCapture(ctx context.Context, reqID string, req protocol.CaptureRequest) {
	jpg, hash, disp, err := s.cfg.OSBackend.Capture(ctx, req)
	if err != nil {
		s.replyRPC(reqID, false, err.Error(), nil)
		return
	}
	seq := s.frameSeq.Add(1)
	kind := protocol.KindScreenJPEG
	if req.Crop != nil {
		kind = protocol.KindCropJPEG
	}
	frame, err := protocol.EncodeBinaryFrame(kind, float64(time.Now().UnixNano())/1e9, seq, jpg)
	if err != nil {
		s.replyRPC(reqID, false, err.Error(), nil)
		return
	}
	if err := s.conn.WriteBinary(frame); err != nil {
		s.replyRPC(reqID, false, err.Error(), nil)
		return
	}
	s.replyRPC(reqID, true, "", protocol.CaptureResponse{
		FrameSeq:  seq,
		FrameHash: hash,
		Display:   disp,
		BinarySeq: seq,
		Kind:      kind,
	})
}

func (s *session) handleCompileMap(ctx context.Context, reqID string, req protocol.CompileMapRequest) {
	seq := s.frameSeq.Add(1)
	m, err := s.cfg.OSBackend.CompileMap(ctx, seq, "", req)
	if err != nil {
		s.replyRPC(reqID, false, err.Error(), nil)
		return
	}
	s.mapMu.Lock()
	s.lastMap = m
	s.mapMu.Unlock()
	s.replyRPC(reqID, true, "", m)
}

func (s *session) handleRead(ctx context.Context, reqID string, req protocol.ReadRequest) {
	resp, err := s.cfg.OSBackend.ReadText(ctx, req.Target)
	if err != nil {
		s.replyRPC(reqID, false, err.Error(), nil)
		return
	}
	resp.FrameSeq = s.frameSeq.Load()
	s.replyRPC(reqID, true, "", resp)
}

func (s *session) checkAgentLease(epoch uint64) string {
	s.leaseMu.RLock()
	defer s.leaseMu.RUnlock()
	if s.lease.Owner == "human" {
		return "human_takeover"
	}
	if s.lease.Owner != "agent" || s.lease.LeaseEpoch != epoch {
		return "lease_mismatch"
	}
	return ""
}

func findElementInSlice(elements []protocol.Element, tag string) (protocol.Element, bool) {
	for _, el := range elements {
		if strings.EqualFold(el.Tag, tag) {
			return el, true
		}
	}
	return protocol.Element{}, false
}

func (s *session) findElementLocked(tag string) (protocol.Element, bool) {
	return findElementInSlice(s.lastMap.Elements, tag)
}

func (s *session) preflightLiveScreen(ctx context.Context, curMap protocol.HomerowMap, target *protocol.Element, expectedRole, expectedOrigin string) string {
	if curMap.FrameSeq == 0 && len(curMap.Elements) == 0 && curMap.ToolbarURL == "" && expectedOrigin == "" {
		return ""
	}
	fresh, err := s.cfg.OSBackend.CompileMap(ctx, curMap.FrameSeq, curMap.FrameHash, protocol.CompileMapRequest{})
	if err != nil {
		return "screen_changed"
	}
	if curMap.ToolbarURL != "" && fresh.ToolbarURL != curMap.ToolbarURL {
		return "screen_changed"
	}
	if expectedOrigin != "" && !protocol.MatchHTTPSOrigin(fresh.ToolbarURL, []string{expectedOrigin}) {
		return "origin_mismatch"
	}
	if curMap.ActiveApp != "" && fresh.ActiveApp != "" && !strings.EqualFold(fresh.ActiveApp, curMap.ActiveApp) {
		return "focus_changed"
	}
	if target != nil {
		freshEl, ok := findElementInSlice(fresh.Elements, target.Tag)
		if !ok {
			return "node_mismatch"
		}
		if freshEl.Role != target.Role || freshEl.Name != target.Name {
			return "screen_changed"
		}
		if expectedRole == "password" && freshEl.Role != "password" {
			return "target element is not a password field"
		}
		if absInt(freshEl.Center[0]-target.Center[0]) > 16 || absInt(freshEl.Center[1]-target.Center[1]) > 16 ||
			absInt(freshEl.BBox[2]-target.BBox[2]) > 24 || absInt(freshEl.BBox[3]-target.BBox[3]) > 24 {
			return "geometry_changed"
		}
		if containsState(freshEl.States, "disabled") {
			return "element_disabled"
		}
	}
	return ""
}

func (s *session) handleExecSequence(ctx context.Context, reqID string, req protocol.ExecSequenceRequest) {
	if reason := s.checkAgentLease(req.LeaseEpoch); reason != "" {
		s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
			OK:            false,
			Executed:      0,
			StoppedReason: reason,
			NewFrameSeq:   s.frameSeq.Load(),
		})
		return
	}
	s.mapMu.RLock()
	curMap := s.lastMap
	s.mapMu.RUnlock()
	if req.FrameSeq != 0 && curMap.FrameSeq != req.FrameSeq {
		s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
			OK:            false,
			Executed:      0,
			StoppedReason: "stale_frame",
			NewFrameSeq:   curMap.FrameSeq,
		})
		return
	}

	executed := 0
	for _, step := range req.Steps {
		if reason := s.checkAgentLease(req.LeaseEpoch); reason != "" {
			s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
				OK:            false,
				Executed:      executed,
				StoppedReason: reason,
				NewFrameSeq:   s.frameSeq.Load(),
			})
			return
		}
		var target *protocol.Element
		if step.Tag != "" {
			s.mapMu.RLock()
			el, ok := s.findElementLocked(step.Tag)
			s.mapMu.RUnlock()
			if !ok {
				s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
					OK:            false,
					Executed:      executed,
					StoppedReason: "node_mismatch",
					NewFrameSeq:   s.frameSeq.Load(),
				})
				return
			}
			target = &el
		}

		// Observation-bound preflight before every interactive step (including step 0):
		// verify live URL, window focus, element identity, occlusion, and geometry.
		if !strings.EqualFold(strings.TrimSpace(step.Op), "wait") {
			if reason := s.preflightLiveScreen(ctx, curMap, target, "", ""); reason != "" {
				s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
					OK:            false,
					Executed:      executed,
					StoppedReason: reason,
					NewFrameSeq:   s.frameSeq.Add(1),
				})
				return
			}
		}

		if err := s.cfg.OSBackend.ExecStep(ctx, step, target); err != nil {
			s.replyRPC(reqID, false, err.Error(), nil)
			return
		}
		executed++
	}

	s.replyRPC(reqID, true, "", protocol.ExecSequenceResponse{
		OK:          true,
		Executed:    executed,
		NewFrameSeq: s.frameSeq.Add(1),
	})
}

func (s *session) handleTypeSecret(ctx context.Context, reqID string, req protocol.TypeSecretRequest) {
	val := []byte(req.Value)
	defer func() {
		for i := range val {
			val[i] = 0
		}
	}()
	if reason := s.checkAgentLease(req.LeaseEpoch); reason != "" {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: reason})
		return
	}
	s.mapMu.RLock()
	curMap := s.lastMap
	el, ok := s.findElementLocked(req.Tag)
	s.mapMu.RUnlock()
	if req.FrameSeq != 0 && curMap.FrameSeq != req.FrameSeq {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "stale_frame"})
		return
	}
	if !ok {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "target element not found"})
		return
	}
	if req.ExpectedRole == "password" && el.Role != "password" {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "target element is not a password field"})
		return
	}
	if el.Role != "edit" && el.Role != "password" {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "target element is not editable"})
		return
	}
	if !protocol.MatchHTTPSOrigin(curMap.ToolbarURL, []string{req.ExpectedOrigin}) {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "origin_mismatch"})
		return
	}
	if reason := s.preflightLiveScreen(ctx, curMap, &el, req.ExpectedRole, req.ExpectedOrigin); reason != "" {
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: reason})
		return
	}
	if err := s.cfg.OSBackend.TypeSecret(ctx, el, val); err != nil {
		// Never echo secret material in RPC errors.
		s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: false, Error: "type_secret failed"})
		return
	}
	s.replyRPC(reqID, true, "", protocol.TypeSecretResponse{OK: true})
}

func (s *session) handleBinary(raw []byte) {
	kind, _, seq, payload, err := protocol.DecodeBinaryFrame(raw)
	if err != nil || kind != protocol.KindVNCClient {
		return
	}
	s.vncMu.Lock()
	tc, ok := s.vncConns[seq]
	s.vncMu.Unlock()
	if !ok {
		return
	}
	if _, err := tc.Write(payload); err != nil {
		s.closeVNCStream(seq)
		s.notifyVNCClose(seq)
	}
}

func (s *session) openVNCStream(ctx context.Context, streamID uint32) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tc, err := dialer.DialContext(ctx, "tcp", s.cfg.VNCAddr)
	if err != nil {
		return fmt.Errorf("dial VNC %s: %w", s.cfg.VNCAddr, err)
	}
	s.vncMu.Lock()
	prev := s.vncConns[streamID]
	s.vncConns[streamID] = tc
	s.vncMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}

	go func() {
		defer func() {
			s.closeVNCStream(streamID)
			s.notifyVNCClose(streamID)
		}()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := tc.Read(buf)
			if n > 0 {
				frame, eErr := protocol.EncodeBinaryFrame(protocol.KindVNCServer, float64(time.Now().UnixNano())/1e9, streamID, buf[:n])
				if eErr != nil {
					return
				}
				if wErr := s.conn.WriteBinary(frame); wErr != nil {
					return
				}
			}
			if rErr != nil {
				if !errors.Is(rErr, io.EOF) {
					log.Printf("desktop-worker: vnc stream %d closed: %v", streamID, rErr)
				}
				return
			}
		}
	}()
	return nil
}

func (s *session) closeVNCStream(streamID uint32) {
	s.vncMu.Lock()
	tc, ok := s.vncConns[streamID]
	if ok {
		delete(s.vncConns, streamID)
	}
	s.vncMu.Unlock()
	if ok {
		_ = tc.Close()
	}
}

func (s *session) notifyVNCClose(streamID uint32) {
	data, _ := json.Marshal(protocol.VNCStreamControl{Action: "close", StreamID: streamID})
	_ = s.sendEnvelope(protocol.Envelope{
		Type: protocol.MsgVNCStream,
		TS:   float64(time.Now().UnixNano()) / 1e9,
		Data: data,
	})
}

// DiscoverBrowsers returns installed native browser names available on the worker host.
func DiscoverBrowsers() []string {
	var out []string
	if findAnyExecutable("chromium", "chromium-browser", "google-chrome") != "" {
		out = append(out, "chromium")
	}
	if findAnyExecutable("firefox-esr", "firefox") != "" {
		out = append(out, "firefox")
	}
	return out
}

func findAnyExecutable(names ...string) string {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

func probeATSPI(display string) bool {
	if runtime.GOOS != "linux" || strings.TrimSpace(display) == "" {
		return false
	}
	return os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" || findAnyExecutable("busctl") != ""
}

func validateBrowserURL(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	u, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("url must use http:// or https:// with a host")
	}
	return clean, nil
}

// chromiumArgs builds the Chromium command line for the persistent worker profile.
// Anti-bot hygiene: zero --enable-automation or --remote-debugging-port flags.
// --hide-crash-restore-bubble keeps the "Restore pages?" bubble from covering page
// controls after the worker restarts with the desktop session.
func chromiumArgs(profileDir, targetURL string) []string {
	return []string{
		"--user-data-dir=" + profileDir,
		"--force-renderer-accessibility",
		"--hide-crash-restore-bubble",
		"--no-first-run",
		"--no-default-browser-check",
		targetURL,
	}
}

func launchBrowserURL(ctx context.Context, cfg Config, req protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
	targetURL, err := validateBrowserURL(req.URL)
	if err != nil {
		return protocol.OpenURLResponse{}, err
	}
	browser := strings.ToLower(strings.TrimSpace(req.Browser))
	if browser == "" {
		browser = "chromium"
	}

	var (
		bin  string
		args []string
		env  = append(os.Environ(), "DISPLAY="+cfg.Display, "NO_AT_BRIDGE=0", "ACCESSIBILITY_ENABLED=1")
	)
	switch browser {
	case "chromium":
		bin = findAnyExecutable("chromium", "chromium-browser", "google-chrome")
		if bin == "" {
			return protocol.OpenURLResponse{}, errors.New("chromium binary not found on worker")
		}
		profileDir := filepath.Join(cfg.ProfilesDir, "chromium")
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			return protocol.OpenURLResponse{}, err
		}
		pid, _, err := openChromium(ctx, cfg.Display, profileDir, targetURL, chromiumOps{
			findPID:  findChromiumPID,
			navigate: navigateChromiumTab,
			launch:   func(a []string) (int, error) { return startProcess(bin, a, env) },
		})
		if err != nil {
			return protocol.OpenURLResponse{}, fmt.Errorf("launch %s: %w", browser, err)
		}
		return protocol.OpenURLResponse{OK: true, Browser: browser, PID: pid, URL: targetURL}, nil
	case "firefox":
		bin = findAnyExecutable("firefox-esr", "firefox")
		if bin == "" {
			return protocol.OpenURLResponse{}, errors.New("firefox binary not found on worker")
		}
		profileDir := filepath.Join(cfg.ProfilesDir, "firefox")
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			return protocol.OpenURLResponse{}, err
		}
		args = []string{
			"--profile", profileDir,
			"--no-remote",
			targetURL,
		}
	default:
		return protocol.OpenURLResponse{}, fmt.Errorf("unsupported browser %q (expected chromium or firefox)", browser)
	}

	pid, err := startProcess(bin, args, env)
	if err != nil {
		return protocol.OpenURLResponse{}, fmt.Errorf("launch %s: %w", browser, err)
	}
	return protocol.OpenURLResponse{OK: true, Browser: browser, PID: pid, URL: targetURL}, nil
}

// startProcess starts bin detached from the RPC and reaps it in the background.
func startProcess(bin string, args, env []string) (int, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() { _ = cmd.Wait() }()
	return cmd.Process.Pid, nil
}
