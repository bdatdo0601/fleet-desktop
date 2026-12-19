package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadMissingReturnsDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatalf("Load missing failed: %v", err)
	}
	if cfg.Policy.DefaultMode != ModeReadOnly || cfg.Policy.DefaultCommitGate != CommitAsk {
		t.Fatalf("unexpected defaults: %+v", cfg.Policy)
	}
	if cfg.VM.LimaInstance != "fleet-desktop" || cfg.Auth.OPVault != "FleetDesktop" {
		t.Fatalf("unexpected defaults: vm=%+v auth=%+v", cfg.VM, cfg.Auth)
	}
}

func TestLoadAndReload(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.json")
	data := `{"vm":{"defaultBrowser":"firefox"},"policy":{"defaultMode":"scoped_auto","defaultCommitGate":"ask","autoGrants":[{"domain":"resy.com","allowCommit":true}]}}`
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	mgr, err := NewManager(p)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	if mgr.Config().VM.DefaultBrowser != "firefox" {
		t.Fatalf("expected firefox, got %q", mgr.Config().VM.DefaultBrowser)
	}

	updated := `{"vm":{"defaultBrowser":"chromium"},"policy":{"defaultMode":"auto","defaultCommitGate":"ask"}}`
	if err := os.WriteFile(p, []byte(updated), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if mgr.Config().Policy.DefaultMode != ModeAuto {
		t.Fatalf("expected auto after reload, got %q", mgr.Config().Policy.DefaultMode)
	}
}

func TestEvaluateCommitGate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)
	cfg := Default()
	cfg.Policy.AutoGrants = []AutoGrant{
		{
			Domain:       "https://resy.com",
			AllowCommit:  true,
			ExpiresAt:    now.Add(30 * time.Minute).Format(time.RFC3339),
			AllowActions: []string{"reserve"},
		},
		{
			Domain:      "https://expired.example.com",
			AllowCommit: true,
			ExpiresAt:   now.Add(-1 * time.Minute).Format(time.RFC3339),
		},
	}

	// Hard destructive floor blocks even with auto grant and trusted trigger.
	if v, _ := cfg.EvaluateCommitGate("https://resy.com", "delete_account", now, "direct_chat", nil); v != VerdictBlock {
		t.Fatalf("delete_account = %q, want block", v)
	}
	if v, _ := cfg.EvaluateCommitGate("https://resy.com", "shell_pipe", now, "direct_chat", nil); v != VerdictBlock {
		t.Fatalf("shell_pipe = %q, want block", v)
	}

	// Untrusted triggers cannot use auto grants.
	if v, _ := cfg.EvaluateCommitGate("https://resy.com", "reserve", now, "webhook", nil); v != VerdictAsk {
		t.Fatalf("untrusted trigger = %q, want ask", v)
	}

	// Matching active grant and action allows.
	if v, _ := cfg.EvaluateCommitGate("https://resy.com/cities/ny/carbone", "reserve", now, "direct_chat", nil); v != VerdictAllow {
		t.Fatalf("matching grant = %q, want allow", v)
	}

	// Non-matching action falls back to ask.
	if v, _ := cfg.EvaluateCommitGate("https://resy.com", "payment", now, "direct_chat", nil); v != VerdictAsk {
		t.Fatalf("disallowed action = %q, want ask", v)
	}

	// Expired grant falls back to ask.
	if v, _ := cfg.EvaluateCommitGate("https://expired.example.com", "submit", now, "direct_chat", nil); v != VerdictAsk {
		t.Fatalf("expired grant = %q, want ask", v)
	}

	// Spoofed origin rejected.
	if v, _ := cfg.EvaluateCommitGate("https://resy.com.evil.com", "reserve", now, "direct_chat", nil); v != VerdictAsk {
		t.Fatalf("spoofed origin = %q, want ask", v)
	}

	// Runtime defaultCommitGate=auto honors untrusted trigger guard.
	cfg.Policy.DefaultCommitGate = CommitAuto
	if v, _ := cfg.EvaluateCommitGate("https://other.example.com", "submit", now, "direct_chat", nil); v != VerdictAllow {
		t.Fatalf("default auto trusted = %q, want allow", v)
	}
	if v, _ := cfg.EvaluateCommitGate("https://other.example.com", "submit", now, "email", nil); v != VerdictAsk {
		t.Fatalf("default auto untrusted = %q, want ask", v)
	}
}

func TestManagerRuntimeGrants(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)
	mgr, err := NewManager("")
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	if _, err := mgr.GrantAuto(AutoGrant{Domain: "resy.com", AllowCommit: true}, "event"); err == nil {
		t.Fatal("expected untrusted grant creation to fail")
	}

	exp := now.Add(15 * time.Minute).Format(time.RFC3339)
	g, err := mgr.GrantAuto(AutoGrant{Domain: "resy.com", AllowCommit: true, ExpiresAt: exp}, "direct_chat")
	if err != nil {
		t.Fatalf("GrantAuto failed: %v", err)
	}
	if g.Domain != "https://resy.com" {
		t.Fatalf("normalized domain = %q, want https://resy.com", g.Domain)
	}
	if v, _ := mgr.EvaluateCommitGate("https://resy.com", "reserve", now, "direct_chat"); v != VerdictAllow {
		t.Fatalf("runtime grant verdict = %q, want allow", v)
	}
	if len(mgr.ActiveGrants(now.Add(20*time.Minute))) != 0 {
		t.Fatal("expected grant to expire after 15m")
	}

	removed, err := mgr.RevokeAuto("https://resy.com", "direct_chat")
	if err != nil || !removed {
		t.Fatalf("RevokeAuto = (%v, %v), want (true, nil)", removed, err)
	}
}
