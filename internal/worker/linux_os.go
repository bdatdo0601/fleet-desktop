package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // decode scrot PNG captures
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

//go:embed atspi_dump.py
var atspiDumpScript []byte

// OSBackend abstracts screen capture, AT-SPI2 inspection, and X11 input execution.
type OSBackend interface {
	Capture(ctx context.Context, req protocol.CaptureRequest) (jpegBytes []byte, hash string, display protocol.DisplayGeometry, err error)
	CompileMap(ctx context.Context, frameSeq uint32, frameHash string, req protocol.CompileMapRequest) (protocol.HomerowMap, error)
	ReadText(ctx context.Context, target string) (protocol.ReadResponse, error)
	ExecStep(ctx context.Context, step protocol.ExecStep, target *protocol.Element) error
	TypeSecret(ctx context.Context, target protocol.Element, value []byte) error
}

// LinuxOSBackend drives Xvfb/Xvnc via scrot, embedded AT-SPI2 Python dumper, and xdotool (XTest).
type LinuxOSBackend struct {
	Display string
}

// NewLinuxOSBackend returns an OSBackend targeting display (default ":1").
func NewLinuxOSBackend(display string) *LinuxOSBackend {
	if strings.TrimSpace(display) == "" {
		display = ":1"
	}
	return &LinuxOSBackend{Display: display}
}

func (b *LinuxOSBackend) env() []string {
	return append(os.Environ(), "DISPLAY="+b.Display, "NO_AT_BRIDGE=0", "ACCESSIBILITY_ENABLED=1")
}

// Capture grabs a screenshot via scrot, optionally crops/downscales in pure Go, and encodes JPEG.
func (b *LinuxOSBackend) Capture(ctx context.Context, req protocol.CaptureRequest) ([]byte, string, protocol.DisplayGeometry, error) {
	scrotBin := findAnyExecutable("scrot")
	if scrotBin == "" {
		return nil, "", protocol.DisplayGeometry{}, errors.New("scrot binary not found (install: apt-get install scrot)")
	}
	tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("fleet-desktop-cap-%d.png", time.Now().UnixNano()))
	defer func() { _ = os.Remove(tmpPath) }()

	cmd := exec.CommandContext(ctx, scrotBin, "--overwrite", tmpPath)
	cmd.Env = b.env()
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, "", protocol.DisplayGeometry{}, fmt.Errorf("scrot failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	rawPNG, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, "", protocol.DisplayGeometry{}, err
	}
	img, _, err := image.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		return nil, "", protocol.DisplayGeometry{}, fmt.Errorf("decode screenshot: %w", err)
	}

	bounds := img.Bounds()
	disp := protocol.DisplayGeometry{Width: bounds.Dx(), Height: bounds.Dy()}

	if req.Crop != nil {
		cr := *req.Crop
		rect := image.Rect(cr[0], cr[1], cr[0]+cr[2], cr[1]+cr[3]).Intersect(bounds)
		if !rect.Empty() {
			img = cropImage(img, rect)
		}
	}
	if req.MaxWidth > 0 && img.Bounds().Dx() > req.MaxWidth {
		img = downscaleNearest(img, req.MaxWidth)
	}

	quality := req.Quality
	if quality <= 0 || quality > 95 {
		quality = 72
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, "", protocol.DisplayGeometry{}, fmt.Errorf("encode jpeg: %w", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), "sha256:" + hex.EncodeToString(sum[:]), disp, nil
}

func (b *LinuxOSBackend) runATSPI(ctx context.Context, args ...string) ([]byte, error) {
	pyBin := findAnyExecutable("python3")
	if pyBin == "" {
		return nil, errors.New("python3 binary not found")
	}
	cmdArgs := append([]string{"-c", string(atspiDumpScript)}, args...)
	cmd := exec.CommandContext(ctx, pyBin, cmdArgs...)
	cmd.Env = b.env()
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		stderr := ""
		if errors.As(err, &ee) {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		return nil, fmt.Errorf("atspi_dump failed: %v (%s)", err, stderr)
	}
	return out, nil
}

// CompileMap runs the embedded AT-SPI2 dumper and compiles a deterministic HomerowMap.
func (b *LinuxOSBackend) CompileMap(ctx context.Context, frameSeq uint32, frameHash string, req protocol.CompileMapRequest) (protocol.HomerowMap, error) {
	raw, err := b.runATSPI(ctx, "map")
	if err != nil {
		return protocol.HomerowMap{}, err
	}
	var dump RawDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		return protocol.HomerowMap{}, fmt.Errorf("parse atspi_dump map: %w", err)
	}
	return CompileHomerowMap(dump, frameSeq, frameHash, req.MaxElements), nil
}

// ReadText extracts non-password text from the active web document via AT-SPI2.
func (b *LinuxOSBackend) ReadText(ctx context.Context, target string) (protocol.ReadResponse, error) {
	raw, err := b.runATSPI(ctx, "read", target)
	if err != nil {
		return protocol.ReadResponse{}, err
	}
	var resp protocol.ReadResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return protocol.ReadResponse{}, fmt.Errorf("parse atspi_dump read: %w", err)
	}
	return resp, nil
}

// ExecStep dispatches one bounded input step via xdotool (XTest) using stdin for typed text.
func (b *LinuxOSBackend) ExecStep(ctx context.Context, step protocol.ExecStep, target *protocol.Element) error {
	if step.Op == "wait" {
		ms := step.SettleMS
		if ms <= 0 {
			ms = 400
		}
		if ms > 10000 {
			ms = 10000
		}
		t := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}

	xdo := findAnyExecutable("xdotool")
	if xdo == "" {
		return errors.New("xdotool binary not found (install: apt-get install xdotool)")
	}
	moveClick := func(x, y int) error {
		return b.runXdo(ctx, xdo, nil, "mousemove", "--sync", strconv.Itoa(x), strconv.Itoa(y), "click", "1")
	}

	switch strings.ToLower(strings.TrimSpace(step.Op)) {
	case "click":
		x, y, err := stepCoords(step, target)
		if err != nil {
			return err
		}
		return moveClick(x, y)
	case "fill":
		if target == nil {
			return errors.New("fill requires a target element")
		}
		if err := moveClick(target.Center[0], target.Center[1]); err != nil {
			return err
		}
		if err := b.runXdo(ctx, xdo, nil, "key", "--clearmodifiers", "ctrl+a", "BackSpace"); err != nil {
			return err
		}
		return b.runXdo(ctx, xdo, []byte(step.Text), "type", "--clearmodifiers", "--delay", "30", "--file", "-")
	case "toggle":
		if target == nil {
			return errors.New("toggle requires a target element")
		}
		wantOn := strings.EqualFold(step.Text, "on") || strings.EqualFold(step.Dir, "on")
		isChecked := containsState(target.States, "checked")
		if wantOn == isChecked {
			return nil
		}
		return moveClick(target.Center[0], target.Center[1])
	case "select":
		if target == nil {
			return errors.New("select requires a target element")
		}
		if err := moveClick(target.Center[0], target.Center[1]); err != nil {
			return err
		}
		if step.Text != "" {
			if err := b.runXdo(ctx, xdo, []byte(step.Text), "type", "--clearmodifiers", "--delay", "30", "--file", "-"); err != nil {
				return err
			}
			return b.runXdo(ctx, xdo, nil, "key", "--clearmodifiers", "Return")
		}
		return nil
	case "scroll":
		btn := "5"
		if strings.EqualFold(step.Dir, "up") {
			btn = "4"
		}
		clicks := 5
		if step.Pct > 0 {
			clicks = step.Pct / 10
			if clicks < 1 {
				clicks = 1
			}
			if clicks > 20 {
				clicks = 20
			}
		}
		if target != nil {
			_ = b.runXdo(ctx, xdo, nil, "mousemove", "--sync", strconv.Itoa(target.Center[0]), strconv.Itoa(target.Center[1]))
		}
		return b.runXdo(ctx, xdo, nil, "click", "--repeat", strconv.Itoa(clicks), "--delay", "40", btn)
	case "key":
		if strings.TrimSpace(step.Key) == "" {
			return errors.New("key step requires key combo")
		}
		return b.runXdo(ctx, xdo, nil, "key", "--clearmodifiers", step.Key)
	default:
		return fmt.Errorf("unsupported exec op %q", step.Op)
	}
}

// TypeSecret clicks target, clears it, and pipes value strictly via xdotool stdin (never argv).
func (b *LinuxOSBackend) TypeSecret(ctx context.Context, target protocol.Element, value []byte) error {
	defer func() {
		for i := range value {
			value[i] = 0
		}
	}()
	xdo := findAnyExecutable("xdotool")
	if xdo == "" {
		return errors.New("xdotool binary not found (install: apt-get install xdotool)")
	}
	if err := b.runXdo(ctx, xdo, nil, "mousemove", "--sync", strconv.Itoa(target.Center[0]), strconv.Itoa(target.Center[1]), "click", "1"); err != nil {
		return err
	}
	if err := b.runXdo(ctx, xdo, nil, "key", "--clearmodifiers", "ctrl+a", "BackSpace"); err != nil {
		return err
	}
	return b.runXdo(ctx, xdo, value, "type", "--clearmodifiers", "--delay", "30", "--file", "-")
}

func (b *LinuxOSBackend) runXdo(ctx context.Context, xdo string, stdin []byte, args ...string) error {
	cmd := exec.CommandContext(ctx, xdo, args...)
	cmd.Env = b.env()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		// Do not include stdin content in error messages.
		return fmt.Errorf("xdotool %s failed: %v (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func stepCoords(step protocol.ExecStep, target *protocol.Element) (int, int, error) {
	if target != nil {
		return target.Center[0], target.Center[1], nil
	}
	if step.X != nil && step.Y != nil {
		return *step.X, *step.Y, nil
	}
	return 0, 0, errors.New("click step requires tag or coordinates")
}

func containsState(states []string, want string) bool {
	for _, s := range states {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

func cropImage(src image.Image, rect image.Rectangle) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	for y := 0; y < rect.Dy(); y++ {
		for x := 0; x < rect.Dx(); x++ {
			dst.Set(x, y, src.At(rect.Min.X+x, rect.Min.Y+y))
		}
	}
	return dst
}

func downscaleNearest(src image.Image, targetW int) image.Image {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= targetW || targetW <= 0 {
		return src
	}
	targetH := sh * targetW / sw
	if targetH < 1 {
		targetH = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	for y := 0; y < targetH; y++ {
		sy := sb.Min.Y + y*sh/targetH
		for x := 0; x < targetW; x++ {
			sx := sb.Min.X + x*sw/targetW
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}
