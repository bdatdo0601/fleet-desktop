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
		XTestReady: runtime.GOOS == "linux" && cfg.Display != "",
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

func launchBrowserURL(_ context.Context, cfg Config, req protocol.OpenURLRequest) (protocol.OpenURLResponse, error) {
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
		// Anti-bot hygiene: zero --enable-automation or --remote-debugging-port flags.
		args = []string{
			"--user-data-dir=" + profileDir,
			"--force-renderer-accessibility",
			"--no-first-run",
			"--no-default-browser-check",
			targetURL,
		}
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

	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return protocol.OpenURLResponse{}, fmt.Errorf("launch %s: %w", browser, err)
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	return protocol.OpenURLResponse{OK: true, Browser: browser, PID: pid, URL: targetURL}, nil
}
