package worker

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/hub"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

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
					if rErr != nil && rErr != io.EOF {
						return
					}
					if rErr == io.EOF {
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
	go func() {
		_ = Run(ctx, Config{
			WorkerID:    "test-vm",
			Token:       "tok-e2e",
			PluginWSURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
			VNCAddr:     vncAddr,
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
