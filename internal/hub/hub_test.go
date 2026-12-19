package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
	"github.com/bdatdo0601/fleet-desktop/internal/ws"
)

func TestHubAuthRejection(t *testing.T) {
	t.Parallel()
	h := New(Options{WorkerToken: "secret-tok"})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWorkerWS))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestHubHandshakeRPCLeaseAndVNCRelay(t *testing.T) {
	t.Parallel()
	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	leaseMgr := lease.New(nil)
	h := New(Options{WorkerToken: "tok-123", Config: cfgMgr, Lease: leaseMgr})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWorkerWS))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wConn, err := ws.Dial(ctx, wsURL, nil, map[string]string{"Authorization": "Bearer tok-123"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer wConn.Close()

	helloData, _ := json.Marshal(protocol.WorkerHello{
		WorkerID: "lima-1",
		Hostname: "fleet-desktop",
		OS:       "linux",
		Arch:     "arm64",
		Display:  protocol.DisplayGeometry{Width: 1280, Height: 800},
		Browsers: []string{"chromium"},
	})
	helloEnv, _ := json.Marshal(protocol.Envelope{Type: protocol.MsgWorkerHello, ID: "h1", TS: 1, Data: helloData})
	if err := wConn.WriteText(helloEnv); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	op, raw, err := wConn.ReadMessage(ctx)
	if err != nil || op != ws.OpcodeText {
		t.Fatalf("read welcome: op=%d err=%v", op, err)
	}
	var welcomeEnv protocol.Envelope
	if err := json.Unmarshal(raw, &welcomeEnv); err != nil || welcomeEnv.Type != protocol.MsgPluginWelcome {
		t.Fatalf("unexpected welcome: %s", raw)
	}

	leaseCh := make(chan protocol.LeaseUpdate, 4)
	go func() {
		for {
			op, payload, rErr := wConn.ReadMessage(ctx)
			if rErr != nil {
				return
			}
			if op == ws.OpcodeText {
				var env protocol.Envelope
				if json.Unmarshal(payload, &env) != nil {
					continue
				}
				switch env.Type {
				case protocol.MsgLeaseUpdate:
					var lu protocol.LeaseUpdate
					_ = json.Unmarshal(env.Data, &lu)
					leaseCh <- lu
				case protocol.MsgBrowserOpenURL:
					var req protocol.OpenURLRequest
					_ = json.Unmarshal(env.Data, &req)
					resData, _ := json.Marshal(protocol.OpenURLResponse{OK: true, Browser: "chromium", URL: req.URL})
					replyData, _ := json.Marshal(protocol.RPCResponseEnvelope{OK: true, Data: resData})
					out, _ := json.Marshal(protocol.Envelope{Type: protocol.MsgRPCResponse, ID: env.ID, TS: 2, Data: replyData})
					_ = wConn.WriteText(out)
				case protocol.MsgVNCStream:
					var ctrl protocol.VNCStreamControl
					_ = json.Unmarshal(env.Data, &ctrl)
					if ctrl.Action == "open" {
						ackData, _ := json.Marshal(ctrl)
						replyData, _ := json.Marshal(protocol.RPCResponseEnvelope{OK: true, Data: ackData})
						out, _ := json.Marshal(protocol.Envelope{Type: protocol.MsgRPCResponse, ID: env.ID, TS: 3, Data: replyData})
						_ = wConn.WriteText(out)
					}
				}
			} else if op == ws.OpcodeBinary {
				kind, ts, seq, body, dErr := protocol.DecodeBinaryFrame(payload)
				if dErr == nil && kind == protocol.KindVNCClient {
					echo, _ := protocol.EncodeBinaryFrame(protocol.KindVNCServer, ts, seq, append([]byte("rfb:"), body...))
					_ = wConn.WriteBinary(echo)
				}
			}
		}
	}()

	select {
	case lu := <-leaseCh:
		if lu.Owner != lease.OwnerIdle {
			t.Fatalf("initial lease owner = %q, want idle", lu.Owner)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial lease")
	}

	var openResp protocol.OpenURLResponse
	if err := h.Call(ctx, "", protocol.MsgBrowserOpenURL, protocol.OpenURLRequest{URL: "https://resy.com"}, &openResp); err != nil {
		t.Fatalf("Call open_url: %v", err)
	}
	if !openResp.OK || openResp.URL != "https://resy.com" {
		t.Fatalf("unexpected openResp: %+v", openResp)
	}

	leaseMgr.PreemptHuman("user clicked")
	select {
	case lu := <-leaseCh:
		if lu.Owner != lease.OwnerHuman || lu.LeaseEpoch == 0 {
			t.Fatalf("preempt lease = %+v", lu)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for preempt lease broadcast")
	}

	vnc, err := h.OpenVNC(ctx, "lima-1")
	if err != nil {
		t.Fatalf("OpenVNC: %v", err)
	}
	defer vnc.Close()
	if err := vnc.Send([]byte("RFB 003.008\n")); err != nil {
		t.Fatalf("vnc.Send: %v", err)
	}
	select {
	case got := <-vnc.Recv():
		if !bytes.Equal(got, []byte("rfb:RFB 003.008\n")) {
			t.Fatalf("vnc recv = %q", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for VNC echo")
	}
}
