package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/lease"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	cfgMgr, err := config.NewManager("")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	now := time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC)
	backend := &DefaultBackend{
		Config:  cfgMgr,
		Lease:   lease.New(func() time.Time { return now }),
		Version: "0.1.0-test",
		NowFn:   func() time.Time { return now },
	}
	return NewServer(backend, "0.1.0-test")
}

func postRPC(t *testing.T, srv *Server, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestInitializeAndToolsList(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	rec := postRPC(t, srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ProtocolVersion) {
		t.Fatalf("initialize unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}

	noteRec := postRPC(t, srv, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if noteRec.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", noteRec.Code)
	}

	listRec := postRPC(t, srv, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(parsed.Result.Tools) != 6 {
		t.Fatalf("got %d tools, want 6", len(parsed.Result.Tools))
	}
}

func decodeToolText(t *testing.T, body []byte) (isError bool, text string) {
	t.Helper()
	var parsed struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("decode tool response: %v (body=%s)", err, body)
	}
	if len(parsed.Result.Content) > 0 {
		text = parsed.Result.Content[0].Text
	}
	return parsed.Result.IsError, text
}

func TestToolCallsStatusNotConnectedAndAutoGrants(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)

	stRec := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "desktop_status", "arguments": map[string]any{}},
	})
	stErr, stText := decodeToolText(t, stRec.Body.Bytes())
	if stErr || !strings.Contains(stText, `"worker_connected":false`) {
		t.Fatalf("unexpected status response: isError=%v text=%s", stErr, stText)
	}

	runRec := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "desktop_run_task", "arguments": map[string]any{"goal": "Check Resy"}},
	})
	runErr, runText := decodeToolText(t, runRec.Body.Bytes())
	if !runErr || !strings.Contains(runText, "not_connected") {
		t.Fatalf("expected not_connected error, got: isError=%v text=%s", runErr, runText)
	}

	badGrant := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "desktop_grant_auto",
			"arguments": map[string]any{
				"action":         "grant",
				"domain":         "resy.com",
				"trigger_source": "webhook",
			},
		},
	})
	badErr, _ := decodeToolText(t, badGrant.Body.Bytes())
	if !badErr {
		t.Fatalf("expected untrusted grant refusal, got: %s", badGrant.Body.String())
	}

	okGrant := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "desktop_grant_auto",
			"arguments": map[string]any{
				"action":         "grant",
				"domain":         "resy.com",
				"duration":       "ttl_30m",
				"allow_commit":   true,
				"trigger_source": "direct_chat",
			},
		},
	})
	okErr, okText := decodeToolText(t, okGrant.Body.Bytes())
	if okErr || !strings.Contains(okText, "https://resy.com") {
		t.Fatalf("expected grant success, got: isError=%v text=%s", okErr, okText)
	}
}
