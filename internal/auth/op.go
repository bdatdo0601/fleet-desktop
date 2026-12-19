// Package auth implements Tier 2 origin-bound 1Password blind-fill strictly in memory
// on the macOS plugin host. Neither the token nor the op CLI ever enters the Linux VM.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

// ItemMeta describes one 1Password item's metadata (never secret values).
type ItemMeta struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Vault string   `json:"vault"`
	URLs  []string `json:"urls"`
}

// OPClient abstracts 1Password CLI calls for testing without real credentials.
type OPClient interface {
	ListItems(ctx context.Context, vault string) ([]ItemMeta, error)
	ReadField(ctx context.Context, vault, itemIDOrTitle, field string) (string, error)
}

// CLIOPClient invokes the host `op` CLI with OP_SERVICE_ACCOUNT_TOKEN strictly in cmd.Env.
type CLIOPClient struct {
	Token string
	OpBin string
}

// NewCLIOPClient returns a CLIOPClient using OP_DESKTOP_SERVICE_ACCOUNT_TOKEN.
func NewCLIOPClient(token string) *CLIOPClient {
	return &CLIOPClient{Token: strings.TrimSpace(token)}
}

func (c *CLIOPClient) configured() bool {
	return c != nil && strings.TrimSpace(c.Token) != ""
}

func (c *CLIOPClient) bin() (string, error) {
	if c.OpBin != "" {
		return c.OpBin, nil
	}
	if p, err := exec.LookPath("op"); err == nil {
		return p, nil
	}
	for _, cand := range []string{"/opt/homebrew/bin/op", "/usr/local/bin/op"} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, nil
		}
	}
	return "", errors.New("1Password CLI (op) not found on host")
}

func (c *CLIOPClient) run(ctx context.Context, args ...string) ([]byte, error) {
	if !c.configured() {
		return nil, errors.New("OP_DESKTOP_SERVICE_ACCOUNT_TOKEN is not configured")
	}
	opBin, err := c.bin()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, opBin, args...)
	cmd.Env = append(os.Environ(), "OP_SERVICE_ACCOUNT_TOKEN="+c.Token)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		stderr := ""
		if errors.As(err, &ee) {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		stderr = strings.ReplaceAll(stderr, c.Token, "[REDACTED]")
		return nil, fmt.Errorf("op command failed: %v (%s)", err, stderr)
	}
	return out, nil
}

// ListItems lists item titles, IDs, and URLs in the scoped vault without reading secrets.
func (c *CLIOPClient) ListItems(ctx context.Context, vault string) ([]ItemMeta, error) {
	raw, err := c.run(ctx, "item", "list", "--vault", vault, "--format", "json")
	if err != nil {
		return nil, err
	}
	var items []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Vault struct {
			Name string `json:"name"`
		} `json:"vault"`
		URLs []struct {
			Href string `json:"href"`
		} `json:"urls"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode op item list: %w", err)
	}
	out := make([]ItemMeta, 0, len(items))
	for _, it := range items {
		urls := make([]string, 0, len(it.URLs))
		for _, u := range it.URLs {
			if strings.TrimSpace(u.Href) != "" {
				urls = append(urls, strings.TrimSpace(u.Href))
			}
		}
		out = append(out, ItemMeta{
			ID:    it.ID,
			Title: it.Title,
			Vault: it.Vault.Name,
			URLs:  urls,
		})
	}
	return out, nil
}

// ReadField reads one field or live TOTP code in memory from the scoped vault.
func (c *CLIOPClient) ReadField(ctx context.Context, vault, itemIDOrTitle, field string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(field))
	if f == "otp" || f == "totp" {
		raw, err := c.run(ctx, "item", "get", itemIDOrTitle, "--vault", vault, "--otp")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nil
	}
	ref := fmt.Sprintf("op://%s/%s/%s", vault, itemIDOrTitle, field)
	raw, err := c.run(ctx, "read", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// SecretSender delivers an ephemeral TypeSecretRequest to a connected worker.
type SecretSender func(ctx context.Context, workerID string, req protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error)

// BlindFiller enforces origin and element-role verification before resolving and typing secrets.
type BlindFiller struct {
	Client OPClient
	Vault  string
	Send   SecretSender
}

// BlindFillRequest describes one symbolic fill_secret action emitted by the Brain.
type BlindFillRequest struct {
	WorkerID     string
	LeaseEpoch   uint64
	LiveMap      protocol.HomerowMap
	Tag          string
	ItemTitle    string
	Field        string
	AllowedItems []string
}

// BlindFill verifies vault scope, exact HTTPS toolbar origin, and element role before
// resolving the secret in memory and sending input.type_secret to the worker.
func (b *BlindFiller) BlindFill(ctx context.Context, req BlindFillRequest) error {
	if b == nil || b.Client == nil {
		return errors.New("1Password blind-fill client is not configured")
	}
	vault := strings.TrimSpace(b.Vault)
	if vault == "" {
		vault = "FleetDesktop"
	}
	itemTitle := strings.TrimSpace(req.ItemTitle)
	if itemTitle == "" {
		return errors.New("op_item is required")
	}
	if len(req.AllowedItems) > 0 && !containsFold(req.AllowedItems, itemTitle) {
		return fmt.Errorf("1Password item %q is not in allowed_op_items", itemTitle)
	}

	target, ok := findMapElement(req.LiveMap, req.Tag)
	if !ok {
		return fmt.Errorf("target element %q not found on frame %d", req.Tag, req.LiveMap.FrameSeq)
	}
	field := strings.ToLower(strings.TrimSpace(req.Field))
	expectedRole := "edit"
	if field == "password" {
		expectedRole = "password"
		if target.Role != "password" {
			return fmt.Errorf("refusing password blind-fill into non-password element %s (role=%s)", req.Tag, target.Role)
		}
	} else if target.Role != "edit" && target.Role != "password" {
		return fmt.Errorf("target element %s is not editable (role=%s)", req.Tag, target.Role)
	}

	items, err := b.Client.ListItems(ctx, vault)
	if err != nil {
		return err
	}
	var matched *ItemMeta
	for i := range items {
		if strings.EqualFold(items[i].Title, itemTitle) || items[i].ID == itemTitle {
			matched = &items[i]
			break
		}
	}
	if matched == nil {
		return fmt.Errorf("1Password item %q not found in vault %q", itemTitle, vault)
	}
	if !protocol.MatchHTTPSOrigin(req.LiveMap.ToolbarURL, matched.URLs) {
		return errors.New("refusing blind-fill: live toolbar_url origin does not match 1Password item URLs")
	}
	expectedOrigin, err := protocol.NormalizeHTTPSOrigin(req.LiveMap.ToolbarURL, false)
	if err != nil {
		return errors.New("refusing blind-fill: invalid live HTTPS toolbar_url")
	}

	secret, err := b.Client.ReadField(ctx, vault, matched.ID, req.Field)
	if err != nil {
		return fmt.Errorf("read 1Password field %q failed", req.Field)
	}
	if secret == "" {
		return fmt.Errorf("1Password field %q is empty", req.Field)
	}

	resp, sendErr := b.Send(ctx, req.WorkerID, protocol.TypeSecretRequest{
		FrameSeq:       req.LiveMap.FrameSeq,
		LeaseEpoch:     req.LeaseEpoch,
		Tag:            target.Tag,
		ExpectedRole:   expectedRole,
		ExpectedOrigin: expectedOrigin,
		Value:          secret,
	})
	if sendErr != nil {
		return errors.New(strings.ReplaceAll(sendErr.Error(), secret, "[REDACTED]"))
	}
	if !resp.OK {
		return fmt.Errorf("worker rejected blind-fill: %s", strings.ReplaceAll(resp.Error, secret, "[REDACTED]"))
	}
	return nil
}

func findMapElement(m protocol.HomerowMap, tag string) (protocol.Element, bool) {
	for _, el := range m.Elements {
		if strings.EqualFold(el.Tag, tag) {
			return el, true
		}
	}
	return protocol.Element{}, false
}

func containsFold(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), want) {
			return true
		}
	}
	return false
}
