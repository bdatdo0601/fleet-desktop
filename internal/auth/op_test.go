package auth

import (
	"context"
	"strings"
	"testing"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

type fakeOP struct {
	items  []ItemMeta
	fields map[string]string
}

func (f *fakeOP) ListItems(_ context.Context, _ string) ([]ItemMeta, error) {
	return f.items, nil
}

func (f *fakeOP) ReadField(_ context.Context, _, _, field string) (string, error) {
	return f.fields[strings.ToLower(field)], nil
}

func TestBlindFillOriginRoleAndRedaction(t *testing.T) {
	t.Parallel()
	op := &fakeOP{
		items:  []ItemMeta{{ID: "id_1", Title: "Resy", Vault: "FleetDesktop", URLs: []string{"https://resy.com/login"}}},
		fields: map[string]string{"username": "u@example.com", "password": "top-secret-password", "otp": "123456"},
	}

	var sent protocol.TypeSecretRequest
	bf := &BlindFiller{
		Client: op,
		Vault:  "FleetDesktop",
		Send: func(_ context.Context, _ string, req protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error) {
			sent = req
			return protocol.TypeSecretResponse{OK: true}, nil
		},
	}

	live := protocol.HomerowMap{
		FrameSeq:   3,
		ToolbarURL: "https://resy.com/signin",
		Elements: []protocol.Element{
			{Tag: "E1", Role: "edit"},
			{Tag: "E2", Role: "password"},
		},
	}

	// Valid password fill.
	if err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: live, Tag: "E2", ItemTitle: "Resy", Field: "password",
	}); err != nil {
		t.Fatalf("BlindFill password failed: %v", err)
	}
	if sent.Value != "top-secret-password" || sent.ExpectedOrigin != "https://resy.com" {
		t.Fatalf("unexpected sent req: %+v", sent)
	}

	// Valid OTP fill into edit field.
	if err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: live, Tag: "E1", ItemTitle: "Resy", Field: "otp",
	}); err != nil {
		t.Fatalf("BlindFill otp failed: %v", err)
	}
	if sent.Value != "123456" {
		t.Fatalf("expected otp 123456, got %q", sent.Value)
	}

	// Password into non-password edit field rejected.
	if err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: live, Tag: "E1", ItemTitle: "Resy", Field: "password",
	}); err == nil {
		t.Fatal("expected role mismatch error for password into edit")
	}

	// HTTP downgrade rejected.
	httpMap := live
	httpMap.ToolbarURL = "http://resy.com/signin"
	if err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: httpMap, Tag: "E2", ItemTitle: "Resy", Field: "password",
	}); err == nil {
		t.Fatal("expected HTTP downgrade rejection")
	}

	// Spoofed origin rejected.
	spoofMap := live
	spoofMap.ToolbarURL = "https://resy.com.evil.com/signin"
	if err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: spoofMap, Tag: "E2", ItemTitle: "Resy", Field: "password",
	}); err == nil {
		t.Fatal("expected spoofed origin rejection")
	}

	// Secret scrubbed from error string if worker fails.
	bf.Send = func(_ context.Context, _ string, _ protocol.TypeSecretRequest) (protocol.TypeSecretResponse, error) {
		return protocol.TypeSecretResponse{OK: false, Error: "failed typing top-secret-password"}, nil
	}
	err := bf.BlindFill(context.Background(), BlindFillRequest{
		LeaseEpoch: 2, LiveMap: live, Tag: "E2", ItemTitle: "Resy", Field: "password",
	})
	if err == nil || strings.Contains(err.Error(), "top-secret-password") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}
