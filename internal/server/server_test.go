package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
)

func TestHealthzStatusLeaseAndReload(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	srv := New(Options{Config: cfgMgr, Version: "0.1.0"})

	// Healthz
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("healthz unexpected: %d %s", rec.Code, rec.Body.String())
	}

	// Index HTML
	idxRec := httptest.NewRecorder()
	srv.ServeHTTP(idxRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if idxRec.Code != http.StatusOK || !strings.Contains(idxRec.Body.String(), "Fleet Desktop") {
		t.Fatalf("index unexpected: %d", idxRec.Code)
	}

	// Takeover -> human
	tkRec := httptest.NewRecorder()
	srv.ServeHTTP(tkRec, httptest.NewRequest(http.MethodPost, "/api/lease/takeover", bytes.NewBufferString(`{"reason":"sign in"}`)))
	if tkRec.Code != http.StatusOK || !strings.Contains(tkRec.Body.String(), `"owner":"human"`) {
		t.Fatalf("takeover unexpected: %d %s", tkRec.Code, tkRec.Body.String())
	}

	// Release -> idle
	rlRec := httptest.NewRecorder()
	srv.ServeHTTP(rlRec, httptest.NewRequest(http.MethodPost, "/api/lease/release", nil))
	if rlRec.Code != http.StatusOK || !strings.Contains(rlRec.Body.String(), `"owner":"idle"`) {
		t.Fatalf("release unexpected: %d %s", rlRec.Code, rlRec.Body.String())
	}

	// Config reload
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
