// Package config manages fleet-desktop configuration, reload, and per-site commit-gate auto grants.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

const (
	// ModeReadOnly allows navigation, read, and search without commits.
	ModeReadOnly = "read_only"
	// ModeScopedAuto allows non-destructive submits within a task scope.
	ModeScopedAuto = "scoped_auto"
	// ModeAuto enables autonomous actions inside the isolated VM.
	ModeAuto = "auto"

	// CommitAsk pauses before commits (book, pay, delete, send).
	CommitAsk = "ask"
	// CommitAuto allows commits without pausing for trusted user triggers.
	CommitAuto = "auto"

	// VerdictAllow permits the action without human approval.
	VerdictAllow = "allow"
	// VerdictAsk requires explicit human confirmation in #chat.
	VerdictAsk = "ask"
	// VerdictBlock unconditionally forbids the action under the destructive floor.
	VerdictBlock = "block"
)

var destructiveFloorActions = map[string]bool{
	"delete_account": true,
	"shell_pipe":     true,
}

var trustedTriggerSources = map[string]bool{
	"direct_chat":  true,
	"admin_api":    true,
	"owner_config": true,
	"mcp_direct":   true,
}

// Config mirrors fleet-plugin/schemas/config.schema.json.
type Config struct {
	VM     VMConfig     `json:"vm"`
	Policy PolicyConfig `json:"policy"`
	Auth   AuthConfig   `json:"auth"`
	Brain  BrainConfig  `json:"brain"`
}

// VMConfig configures Lima instance naming, browser defaults, and display geometry.
type VMConfig struct {
	LimaInstance           string `json:"limaInstance"`
	DefaultBrowser         string `json:"defaultBrowser"`
	IdleBrowserStopSeconds int    `json:"idleBrowserStopSeconds"`
	DisplayWidth           int    `json:"displayWidth"`
	DisplayHeight          int    `json:"displayHeight"`
}

// PolicyConfig configures default mode, commit gate, and owner-defined per-site auto grants.
type PolicyConfig struct {
	DefaultMode       string      `json:"defaultMode"`
	DefaultCommitGate string      `json:"defaultCommitGate"`
	AutoGrants        []AutoGrant `json:"autoGrants,omitempty"`
}

// AutoGrant authorizes automatic actions/commits on one HTTPS origin until ExpiresAt (optional).
type AutoGrant struct {
	Domain       string   `json:"domain"`
	AllowCommit  bool     `json:"allowCommit"`
	ExpiresAt    string   `json:"expiresAt,omitempty"`
	AllowActions []string `json:"allowActions,omitempty"`
}

// AuthConfig configures Tier 2 1Password vault scope and optional Tier 3 email OTP pickup.
type AuthConfig struct {
	OPVault                 string   `json:"opVault"`
	AllowEmailOTPPickup     bool     `json:"allowEmailOTPPickup"`
	EmailOTPSenderAllowlist []string `json:"emailOTPSenderAllowlist,omitempty"`
}

// BrainConfig configures short-circuit threshold, loop bounds, and model slots.
type BrainConfig struct {
	ShortCircuitMaxElements int    `json:"shortCircuitMaxElements"`
	MaxTurns                int    `json:"maxTurns"`
	MaxSeconds              int    `json:"maxSeconds"`
	PlannerModel            string `json:"plannerModel,omitempty"`
	VisionModel             string `json:"visionModel,omitempty"`
	DecisionModel           string `json:"decisionModel,omitempty"`
}

// Default returns safe baseline plugin settings.
func Default() Config {
	return Config{
		VM: VMConfig{
			LimaInstance:           "fleet-desktop",
			DefaultBrowser:         "chromium",
			IdleBrowserStopSeconds: 600,
			DisplayWidth:           1280,
			DisplayHeight:          800,
		},
		Policy: PolicyConfig{
			DefaultMode:       ModeReadOnly,
			DefaultCommitGate: CommitAsk,
		},
		Auth: AuthConfig{
			OPVault:             "FleetDesktop",
			AllowEmailOTPPickup: false,
		},
		Brain: BrainConfig{
			ShortCircuitMaxElements: 30,
			MaxTurns:                20,
			MaxSeconds:              180,
		},
	}
}

// IsTrustedTrigger reports whether triggerSource represents direct owner action.
func IsTrustedTrigger(triggerSource string) bool {
	return trustedTriggerSources[strings.ToLower(strings.TrimSpace(triggerSource))]
}

// Validate checks config enums, bounds, and auto-grant origins/timestamps.
func Validate(cfg Config) error {
	switch cfg.VM.DefaultBrowser {
	case "chromium", "firefox":
	default:
		return fmt.Errorf("invalid vm.defaultBrowser %q (expected chromium or firefox)", cfg.VM.DefaultBrowser)
	}
	if cfg.VM.IdleBrowserStopSeconds < 0 {
		return errors.New("vm.idleBrowserStopSeconds must be >= 0")
	}
	if cfg.VM.DisplayWidth < 640 || cfg.VM.DisplayWidth > 3840 {
		return fmt.Errorf("vm.displayWidth %d out of range [640, 3840]", cfg.VM.DisplayWidth)
	}
	if cfg.VM.DisplayHeight < 480 || cfg.VM.DisplayHeight > 2160 {
		return fmt.Errorf("vm.displayHeight %d out of range [480, 2160]", cfg.VM.DisplayHeight)
	}
	switch cfg.Policy.DefaultMode {
	case ModeReadOnly, ModeScopedAuto, ModeAuto:
	default:
		return fmt.Errorf("invalid policy.defaultMode %q", cfg.Policy.DefaultMode)
	}
	switch cfg.Policy.DefaultCommitGate {
	case CommitAsk, CommitAuto:
	default:
		return fmt.Errorf("invalid policy.defaultCommitGate %q", cfg.Policy.DefaultCommitGate)
	}
	for i, g := range cfg.Policy.AutoGrants {
		if _, err := protocol.NormalizeHTTPSOrigin(g.Domain, true); err != nil {
			return fmt.Errorf("invalid policy.autoGrants[%d].domain %q: %w", i, g.Domain, err)
		}
		if strings.TrimSpace(g.ExpiresAt) != "" {
			if _, err := time.Parse(time.RFC3339, strings.TrimSpace(g.ExpiresAt)); err != nil {
				return fmt.Errorf("invalid policy.autoGrants[%d].expiresAt %q: %w", i, g.ExpiresAt, err)
			}
		}
	}
	if cfg.Brain.ShortCircuitMaxElements < 1 || cfg.Brain.ShortCircuitMaxElements > 200 {
		return fmt.Errorf("brain.shortCircuitMaxElements %d out of range [1, 200]", cfg.Brain.ShortCircuitMaxElements)
	}
	if cfg.Brain.MaxTurns < 1 || cfg.Brain.MaxTurns > 100 {
		return fmt.Errorf("brain.maxTurns %d out of range [1, 100]", cfg.Brain.MaxTurns)
	}
	if cfg.Brain.MaxSeconds < 10 || cfg.Brain.MaxSeconds > 1800 {
		return fmt.Errorf("brain.maxSeconds %d out of range [10, 1800]", cfg.Brain.MaxSeconds)
	}
	return nil
}

func applyDefaults(cfg *Config) {
	def := Default()
	if strings.TrimSpace(cfg.VM.LimaInstance) == "" {
		cfg.VM.LimaInstance = def.VM.LimaInstance
	}
	if strings.TrimSpace(cfg.VM.DefaultBrowser) == "" {
		cfg.VM.DefaultBrowser = def.VM.DefaultBrowser
	}
	if cfg.VM.DisplayWidth == 0 {
		cfg.VM.DisplayWidth = def.VM.DisplayWidth
	}
	if cfg.VM.DisplayHeight == 0 {
		cfg.VM.DisplayHeight = def.VM.DisplayHeight
	}
	if strings.TrimSpace(cfg.Policy.DefaultMode) == "" {
		cfg.Policy.DefaultMode = def.Policy.DefaultMode
	}
	if strings.TrimSpace(cfg.Policy.DefaultCommitGate) == "" {
		cfg.Policy.DefaultCommitGate = def.Policy.DefaultCommitGate
	}
	if strings.TrimSpace(cfg.Auth.OPVault) == "" {
		cfg.Auth.OPVault = def.Auth.OPVault
	}
	if cfg.Brain.ShortCircuitMaxElements == 0 {
		cfg.Brain.ShortCircuitMaxElements = def.Brain.ShortCircuitMaxElements
	}
	if cfg.Brain.MaxTurns == 0 {
		cfg.Brain.MaxTurns = def.Brain.MaxTurns
	}
	if cfg.Brain.MaxSeconds == 0 {
		cfg.Brain.MaxSeconds = def.Brain.MaxSeconds
	}
}

// Load reads JSON config from path, returning Default() if the file does not exist.
func Load(path string) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) == "" {
		return cfg, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return Config{}, err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	applyDefaults(&cfg)
	if err := Validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// EvaluateCommitGate returns allow, ask, or block for a commit action against live origin.
func (c Config) EvaluateCommitGate(origin, action string, now time.Time, triggerSource string, runtimeGrants []AutoGrant) (verdict, reason string) {
	normAction := strings.ToLower(strings.TrimSpace(action))
	if destructiveFloorActions[normAction] {
		return VerdictBlock, "blocked by hard destructive floor: " + normAction
	}
	if !IsTrustedTrigger(triggerSource) {
		return VerdictAsk, "untrusted trigger cannot bypass commit gate"
	}

	all := make([]AutoGrant, 0, len(c.Policy.AutoGrants)+len(runtimeGrants))
	all = append(all, c.Policy.AutoGrants...)
	all = append(all, runtimeGrants...)
	for _, g := range all {
		if !g.AllowCommit {
			continue
		}
		if !grantActiveAt(g, now) {
			continue
		}
		if !protocol.MatchHTTPSOrigin(origin, []string{g.Domain}) {
			continue
		}
		if len(g.AllowActions) > 0 && !actionAllowed(g.AllowActions, normAction) {
			continue
		}
		return VerdictAllow, "matched active auto grant for " + g.Domain
	}

	if c.Policy.DefaultCommitGate == CommitAuto {
		return VerdictAllow, "default commit gate is auto for trusted trigger"
	}
	return VerdictAsk, "commit gate requires confirmation"
}

func grantActiveAt(g AutoGrant, now time.Time) bool {
	exp := strings.TrimSpace(g.ExpiresAt)
	if exp == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, exp)
	if err != nil {
		return false
	}
	return now.Before(t)
}

func actionAllowed(allow []string, action string) bool {
	for _, a := range allow {
		if strings.EqualFold(strings.TrimSpace(a), action) {
			return true
		}
	}
	return false
}

// Manager holds the live validated config and ephemeral runtime auto grants.
type Manager struct {
	mu            sync.RWMutex
	path          string
	cfg           Config
	runtimeGrants []AutoGrant
}

// NewManager loads config from path (or defaults when missing).
func NewManager(path string) (*Manager, error) {
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}
	return &Manager{path: path, cfg: cfg}, nil
}

// Config returns a deep-copied snapshot of the active config.
func (m *Manager) Config() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.cfg
	out.Policy.AutoGrants = slices.Clone(m.cfg.Policy.AutoGrants)
	out.Auth.EmailOTPSenderAllowlist = slices.Clone(m.cfg.Auth.EmailOTPSenderAllowlist)
	return out
}

// Reload re-reads and validates config from disk, preserving runtime grants.
func (m *Manager) Reload() error {
	cfg, err := Load(m.path)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	return nil
}

// GrantAuto adds or replaces a runtime auto grant for one HTTPS origin.
func (m *Manager) GrantAuto(g AutoGrant, triggerSource string) (AutoGrant, error) {
	if !IsTrustedTrigger(triggerSource) {
		return AutoGrant{}, errors.New("only explicit user triggers may create auto grants")
	}
	normOrigin, err := protocol.NormalizeHTTPSOrigin(g.Domain, true)
	if err != nil {
		return AutoGrant{}, fmt.Errorf("invalid grant domain: %w", err)
	}
	if strings.TrimSpace(g.ExpiresAt) != "" {
		if _, err := time.Parse(time.RFC3339, strings.TrimSpace(g.ExpiresAt)); err != nil {
			return AutoGrant{}, fmt.Errorf("invalid expiresAt: %w", err)
		}
	}
	clean := AutoGrant{
		Domain:       normOrigin,
		AllowCommit:  g.AllowCommit,
		ExpiresAt:    strings.TrimSpace(g.ExpiresAt),
		AllowActions: slices.Clone(g.AllowActions),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := make([]AutoGrant, 0, len(m.runtimeGrants)+1)
	for _, cur := range m.runtimeGrants {
		if cur.Domain != normOrigin {
			kept = append(kept, cur)
		}
	}
	kept = append(kept, clean)
	m.runtimeGrants = kept
	return clean, nil
}

// RevokeAuto removes a runtime auto grant matching domain/origin.
func (m *Manager) RevokeAuto(domain, triggerSource string) (bool, error) {
	if !IsTrustedTrigger(triggerSource) {
		return false, errors.New("only explicit user triggers may revoke auto grants")
	}
	normOrigin, err := protocol.NormalizeHTTPSOrigin(domain, true)
	if err != nil {
		return false, fmt.Errorf("invalid grant domain: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := make([]AutoGrant, 0, len(m.runtimeGrants))
	removed := false
	for _, cur := range m.runtimeGrants {
		if cur.Domain == normOrigin {
			removed = true
			continue
		}
		kept = append(kept, cur)
	}
	m.runtimeGrants = kept
	return removed, nil
}

// ActiveGrants returns unexpired config + runtime grants as of now.
func (m *Manager) ActiveGrants(now time.Time) []AutoGrant {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AutoGrant, 0, len(m.cfg.Policy.AutoGrants)+len(m.runtimeGrants))
	for _, g := range m.cfg.Policy.AutoGrants {
		if grantActiveAt(g, now) {
			out = append(out, g)
		}
	}
	for _, g := range m.runtimeGrants {
		if grantActiveAt(g, now) {
			out = append(out, g)
		}
	}
	return out
}

// EvaluateCommitGate evaluates an action against live config and runtime grants.
func (m *Manager) EvaluateCommitGate(origin, action string, now time.Time, triggerSource string) (string, string) {
	m.mu.RLock()
	cfg := m.cfg
	rt := slices.Clone(m.runtimeGrants)
	m.mu.RUnlock()
	return cfg.EvaluateCommitGate(origin, action, now, triggerSource, rt)
}
