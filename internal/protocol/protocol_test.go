package protocol

import (
	"bytes"
	"math"
	"testing"
)

func TestBinaryFrameRoundTrip(t *testing.T) {
	t.Parallel()
	payload := []byte("jpeg-bytes-here")
	raw, err := EncodeBinaryFrame(KindScreenJPEG, 123.456, 42, payload)
	if err != nil {
		t.Fatalf("EncodeBinaryFrame error: %v", err)
	}
	if len(raw) != BinaryHeaderBytes+len(payload) {
		t.Fatalf("encoded len = %d, want %d", len(raw), BinaryHeaderBytes+len(payload))
	}
	kind, ts, seq, gotPayload, err := DecodeBinaryFrame(raw)
	if err != nil {
		t.Fatalf("DecodeBinaryFrame error: %v", err)
	}
	if kind != KindScreenJPEG || math.Abs(ts-123.456) > 1e-9 || seq != 42 {
		t.Fatalf("header mismatch: kind=%d ts=%f seq=%d", kind, ts, seq)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("payload = %q, want %q", gotPayload, payload)
	}
}

func TestBinaryFrameValidation(t *testing.T) {
	t.Parallel()
	if _, err := EncodeBinaryFrame(0, 1.0, 1, nil); err == nil {
		t.Fatal("expected error for kind 0")
	}
	if _, err := EncodeBinaryFrame(5, 1.0, 1, nil); err == nil {
		t.Fatal("expected error for kind 5")
	}
	if _, _, _, _, err := DecodeBinaryFrame([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for truncated header")
	}
	bad := make([]byte, BinaryHeaderBytes)
	bad[0] = 99
	if _, _, _, _, err := DecodeBinaryFrame(bad); err == nil {
		t.Fatal("expected error for invalid kind on decode")
	}
}

func TestMatchHTTPSOrigin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		toolbar string
		allowed []string
		want    bool
	}{
		{"exact match with path", "https://resy.com/cities/ny/carbone?seats=2", []string{"https://resy.com/login"}, true},
		{"bare host allowed entry", "https://Resy.COM:443/login", []string{"resy.com"}, true},
		{"trailing dot host", "https://resy.com./login", []string{"https://resy.com"}, true},
		{"explicit matching port", "https://portal.example.com:8443/app", []string{"https://portal.example.com:8443"}, true},
		{"explicit mismatched port", "https://portal.example.com:8443/app", []string{"https://portal.example.com"}, false},
		{"http downgrade rejected", "http://resy.com/login", []string{"https://resy.com"}, false},
		{"http allowed entry ignored", "https://resy.com/login", []string{"http://resy.com"}, false},
		{"userinfo trick rejected", "https://resy.com@evil.com/login", []string{"https://resy.com"}, false},
		{"subdomain spoofing rejected", "https://resy.com.evil.com/login", []string{"https://resy.com"}, false},
		{"other subdomain rejected", "https://evil.resy.com/login", []string{"https://resy.com"}, false},
		{"missing toolbar url rejected", "", []string{"https://resy.com"}, false},
		{"bare toolbar url rejected", "resy.com/login", []string{"https://resy.com"}, false},
		{"empty allowed list rejected", "https://resy.com/login", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchHTTPSOrigin(tc.toolbar, tc.allowed); got != tc.want {
				t.Fatalf("MatchHTTPSOrigin(%q, %v) = %v, want %v", tc.toolbar, tc.allowed, got, tc.want)
			}
		})
	}
}

func TestIsRFBHumanInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rfb  []byte
		want bool
	}{
		{"empty", nil, false},
		{"set pixel format", []byte{0, 0, 0, 0}, false},
		{"set encodings", []byte{2, 0, 0, 1}, false},
		{"framebuffer update request", []byte{3, 1, 0, 0, 0, 0, 5, 0, 3, 32}, false},
		{"client cut text", []byte{6, 0, 0, 0, 0, 0, 0, 2, 'h', 'i'}, false},
		{"key event full", []byte{4, 1, 0, 0, 0, 0, 0, 'a'}, true},
		{"key event truncated", []byte{4, 1, 0, 0, 0}, false},
		{"pointer hover passive", []byte{5, 0, 0, 100, 0, 200}, false},
		{"pointer left click", []byte{5, 1, 0, 100, 0, 200}, true},
		{"pointer scroll wheel", []byte{5, 8, 0, 100, 0, 200}, true},
		{"pointer event truncated", []byte{5, 1, 0, 100}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRFBHumanInput(tc.rfb); got != tc.want {
				t.Fatalf("IsRFBHumanInput(%v) = %v, want %v", tc.rfb, got, tc.want)
			}
		})
	}
}

func TestStripURLQuery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string
	}{
		{"https://resy.com/cities/ny/carbone?token=secret123#frag", "https://resy.com"},
		{"https://user:pass@Resy.COM:443/login?a=1", "https://resy.com"},
		{"https://portal.example.com:8443/path?x=1", "https://portal.example.com:8443"},
		{"http://localhost:8080/test?k=v", "http://localhost:8080"},
		{"", ""},
		{"not-a-url", ""},
	}
	for _, tc := range tests {
		if got := StripURLQuery(tc.in); got != tc.want {
			t.Fatalf("StripURLQuery(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
