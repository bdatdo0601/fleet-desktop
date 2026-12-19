// Package protocol defines the desktop-worker v1 WebSocket wire format, binary framing, and HTTPS origin matching.
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
)

const (
	// ProtocolVersion is the current wire contract version between fleet-desktop and desktop-worker.
	ProtocolVersion = 1
	// BinaryHeaderBytes is the fixed big-endian (>BdI) binary frame header length.
	BinaryHeaderBytes = 13

	// KindScreenJPEG carries a captured desktop JPEG frame from worker to plugin.
	KindScreenJPEG uint8 = 1
	// KindVNCServer carries RFB bytes from the VM Xvnc server to the plugin.
	KindVNCServer uint8 = 2
	// KindVNCClient carries RFB bytes from the admin noVNC viewer to the VM Xvnc server.
	KindVNCClient uint8 = 3
	// KindCropJPEG carries a cropped visual-fallback JPEG from worker to plugin.
	KindCropJPEG uint8 = 4

	// MaxBinaryPayloadBytes bounds a single binary frame payload (16 MiB).
	MaxBinaryPayloadBytes = 16 << 20

	// Control envelope message types.
	MsgWorkerHello    = "worker.hello"
	MsgPluginWelcome  = "plugin.welcome"
	MsgLeaseUpdate    = "lease.update"
	MsgVNCStream      = "vnc.stream"
	MsgBrowserOpenURL   = "browser.open_url"
	MsgWorkerPing       = "worker.ping"
	MsgRPCResponse      = "rpc.response"
	MsgScreenCapture    = "screen.capture"
	MsgScreenCompileMap = "screen.compile_map"
	MsgScreenRead       = "screen.read"
	MsgExecSequence     = "input.exec_sequence"
	MsgTypeSecret       = "input.type_secret"
)

// DisplayGeometry describes the virtual X11 display size in pixels.
type DisplayGeometry struct {
	Width  int `json:"w"`
	Height int `json:"h"`
}

// WorkerHello is the first control message sent by desktop-worker after connecting.
type WorkerHello struct {
	WorkerID    string          `json:"worker_id"`
	Hostname    string          `json:"hostname"`
	Arch        string          `json:"arch"`
	OS          string          `json:"os"`
	Version     string          `json:"version,omitempty"`
	Display     DisplayGeometry `json:"display"`
	Browsers    []string        `json:"browsers,omitempty"`
	ATSPIReady  bool            `json:"atspi_ready"`
	XTestReady  bool            `json:"xtest_ready"`
	ActiveLease uint64          `json:"active_lease"`
}

// PluginWelcome acknowledges WorkerHello and delivers runtime parameters.
type PluginWelcome struct {
	OK                 bool `json:"ok"`
	ProtocolVersion    int  `json:"protocol_version"`
	IdleBrowserStopSec int  `json:"idle_browser_stop_sec"`
	MaxJPEGWidth       int  `json:"max_jpeg_width"`
}

// RPCResponseEnvelope carries correlated replies for plugin->worker RPC calls.
type RPCResponseEnvelope struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// OpenURLRequest asks desktop-worker to open a URL in the persistent browser profile.
type OpenURLRequest struct {
	URL     string `json:"url"`
	Browser string `json:"browser,omitempty"`
}

// OpenURLResponse reports browser launch/open outcome.
type OpenURLResponse struct {
	OK      bool   `json:"ok"`
	Browser string `json:"browser,omitempty"`
	PID     int    `json:"pid,omitempty"`
	URL     string `json:"url,omitempty"`
}

// VNCStreamControl opens or closes a multiplexed RFB stream over binary frames.
type VNCStreamControl struct {
	Action   string `json:"action"` // "open" | "close"
	StreamID uint32 `json:"stream_id"`
	Error    string `json:"error,omitempty"`
}

// CaptureRequest asks desktop-worker to capture a full or cropped downscaled JPEG frame.
type CaptureRequest struct {
	MaxWidth int     `json:"max_width,omitempty"`
	Quality  int     `json:"quality,omitempty"`
	Crop     *[4]int `json:"crop,omitempty"`
}

// CaptureResponse describes the binary JPEG frame emitted alongside the RPC reply.
type CaptureResponse struct {
	FrameSeq  uint32          `json:"frame_seq"`
	FrameHash string          `json:"frame_hash"`
	Display   DisplayGeometry `json:"display"`
	BinarySeq uint32          `json:"binary_seq"`
	Kind      uint8           `json:"kind"`
}

// CompileMapRequest configures AT-SPI2 HomerowMap extraction.
type CompileMapRequest struct {
	IncludeOffscreen bool `json:"include_offscreen,omitempty"`
	MaxElements      int  `json:"max_elements,omitempty"`
}

// ReadRequest asks desktop-worker to extract non-password text from a container or page.
type ReadRequest struct {
	FrameSeq uint32 `json:"frame_seq,omitempty"`
	Target   string `json:"target"`
}

// ReadResponse returns extracted text and the live native toolbar URL.
type ReadResponse struct {
	FrameSeq   uint32 `json:"frame_seq"`
	ToolbarURL string `json:"toolbar_url"`
	Text       string `json:"text"`
	Truncated  bool   `json:"truncated"`
}

// Envelope is the JSON text frame wrapper for all control messages.
type Envelope struct {
	Type  string          `json:"type"`
	ID    string          `json:"id,omitempty"`
	RunID string          `json:"run_id,omitempty"`
	TS    float64         `json:"ts"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// Container represents a semantic UI container (form, dialog, main, nav, toolbar).
type Container struct {
	ID    string `json:"id"`
	Role  string `json:"role"`
	Label string `json:"label,omitempty"`
	BBox  [4]int `json:"bbox"`
}

// Element represents one deterministic Homerow-tagged UI element.
type Element struct {
	Tag       string   `json:"tag"`
	Role      string   `json:"role"`
	Name      string   `json:"name"`
	Container string   `json:"container,omitempty"`
	Grid      []string `json:"grid,omitempty"`
	BBox      [4]int   `json:"bbox"`
	Center    [2]int   `json:"center"`
	States    []string `json:"states,omitempty"`
	Source    string   `json:"source"`
}

// HomerowMap is the Branch B AT-SPI2 compiled map pinned to one frame_seq.
type HomerowMap struct {
	FrameSeq       uint32      `json:"frame_seq"`
	FrameHash      string      `json:"frame_hash"`
	Viewport       [2]int      `json:"viewport"`
	ActiveApp      string      `json:"active_app"`
	ToolbarURL     string      `json:"toolbar_url"`
	Containers     []Container `json:"containers,omitempty"`
	Elements       []Element   `json:"elements"`
	UnlabeledCount int         `json:"unlabeled_count"`
	Truncated      bool        `json:"truncated"`
}

// ExecStep describes a single bounded action in input.exec_sequence.
type ExecStep struct {
	Op       string `json:"op"`
	Tag      string `json:"tag,omitempty"`
	X        *int   `json:"x,omitempty"`
	Y        *int   `json:"y,omitempty"`
	Text     string `json:"text,omitempty"`
	Key      string `json:"key,omitempty"`
	Dir      string `json:"dir,omitempty"`
	Pct      int    `json:"pct,omitempty"`
	SettleMS int    `json:"settle_ms,omitempty"`
}

// ExecSequenceRequest instructs the worker to run same-screen steps under a lease epoch.
type ExecSequenceRequest struct {
	FrameSeq   uint32     `json:"frame_seq"`
	LeaseEpoch uint64     `json:"lease_epoch"`
	Steps      []ExecStep `json:"steps"`
}

// ExecSequenceResponse reports execution outcome or early stop reason.
type ExecSequenceResponse struct {
	OK            bool   `json:"ok"`
	Executed      int    `json:"executed"`
	StoppedReason string `json:"stopped_reason,omitempty"`
	NewFrameSeq   uint32 `json:"new_frame_seq"`
}

// TypeSecretRequest carries an ephemeral secret value for origin-bound XTest injection.
// Never log or persist this struct with Value populated.
type TypeSecretRequest struct {
	FrameSeq       uint32 `json:"frame_seq"`
	LeaseEpoch     uint64 `json:"lease_epoch"`
	Tag            string `json:"tag"`
	ExpectedRole   string `json:"expected_role"`
	ExpectedOrigin string `json:"expected_origin"`
	Value          string `json:"value"`
}

// TypeSecretResponse reports injection outcome without ever echoing secret material.
type TypeSecretResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// LeaseUpdate synchronizes monotonic control ownership between plugin and worker.
type LeaseUpdate struct {
	LeaseEpoch uint64 `json:"lease_epoch"`
	Owner      string `json:"owner"`
	RunID      string `json:"run_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// EncodeBinaryFrame encodes a 13-byte big-endian (>BdI) header followed by payload bytes.
func EncodeBinaryFrame(kind uint8, ts float64, seq uint32, payload []byte) ([]byte, error) {
	if !isValidBinaryKind(kind) {
		return nil, fmt.Errorf("invalid binary frame kind: %d", kind)
	}
	if len(payload) > MaxBinaryPayloadBytes {
		return nil, fmt.Errorf("binary frame payload too large: %d", len(payload))
	}
	out := make([]byte, BinaryHeaderBytes+len(payload))
	out[0] = kind
	binary.BigEndian.PutUint64(out[1:9], math.Float64bits(ts))
	binary.BigEndian.PutUint32(out[9:13], seq)
	copy(out[BinaryHeaderBytes:], payload)
	return out, nil
}

// DecodeBinaryFrame parses a 13-byte big-endian (>BdI) header and returns the payload slice.
func DecodeBinaryFrame(frame []byte) (kind uint8, ts float64, seq uint32, payload []byte, err error) {
	if len(frame) < BinaryHeaderBytes {
		return 0, 0, 0, nil, errors.New("binary frame shorter than 13-byte header")
	}
	if len(frame)-BinaryHeaderBytes > MaxBinaryPayloadBytes {
		return 0, 0, 0, nil, fmt.Errorf("binary frame payload too large: %d", len(frame)-BinaryHeaderBytes)
	}
	kind = frame[0]
	if !isValidBinaryKind(kind) {
		return 0, 0, 0, nil, fmt.Errorf("invalid binary frame kind: %d", kind)
	}
	ts = math.Float64frombits(binary.BigEndian.Uint64(frame[1:9]))
	seq = binary.BigEndian.Uint32(frame[9:13])
	payload = frame[BinaryHeaderBytes:]
	return kind, ts, seq, payload, nil
}

func isValidBinaryKind(kind uint8) bool {
	return kind >= KindScreenJPEG && kind <= KindCropJPEG
}

// NormalizeHTTPSOrigin returns the canonical "https://host" (or "https://host:port") origin
// for a strict HTTPS URL or bare host entry, rejecting HTTP, userinfo, and invalid hosts.
func NormalizeHTTPSOrigin(raw string, allowBareHost bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty origin")
	}
	if !strings.Contains(s, "://") {
		if !allowBareHost {
			return "", errors.New("origin must use https:// scheme")
		}
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("scheme must be https, got %q", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("userinfo is not permitted in origin")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return "", errors.New("missing hostname")
	}
	port := u.Port()
	if port == "" || port == "443" {
		if strings.Contains(host, ":") {
			return "https://[" + host + "]", nil
		}
		return "https://" + host, nil
	}
	if strings.Contains(host, ":") {
		return "https://[" + host + "]:" + port, nil
	}
	return "https://" + host + ":" + port, nil
}

// MatchHTTPSOrigin reports whether toolbarURL has a strict HTTPS origin exactly matching
// at least one entry in allowedURLs. Rejects HTTP downgrades, userinfo tricks,
// substring spoofing, subdomain mismatches, and missing toolbar URLs.
func MatchHTTPSOrigin(toolbarURL string, allowedURLs []string) bool {
	liveOrigin, err := NormalizeHTTPSOrigin(toolbarURL, false)
	if err != nil {
		return false
	}
	for _, entry := range allowedURLs {
		allowedOrigin, aErr := NormalizeHTTPSOrigin(entry, true)
		if aErr != nil {
			continue
		}
		if liveOrigin == allowedOrigin {
			return true
		}
	}
	return false
}

// IsRFBHumanInput reports whether an RFB client-to-server payload represents deliberate
// human input (KeyEvent or PointerEvent with a non-zero button mask). Passive hover
// moves and protocol control frames return false.
func IsRFBHumanInput(rfb []byte) bool {
	if len(rfb) == 0 {
		return false
	}
	switch rfb[0] {
	case 4: // KeyEvent: msgType(1) + downFlag(1) + padding(2) + key(4)
		return len(rfb) >= 8
	case 5: // PointerEvent: msgType(1) + buttonMask(1) + x(2) + y(2)
		return len(rfb) >= 6 && rfb[1] != 0
	default:
		return false
	}
}

// StripURLQuery returns the canonical scheme://host[:port] origin for safe audit logging
// without query tokens, paths, or userinfo. Returns "" if raw cannot be parsed cleanly.
func StripURLQuery(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	port := u.Port()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" || (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		return scheme + "://" + host
	}
	return scheme + "://" + host + ":" + port
}
