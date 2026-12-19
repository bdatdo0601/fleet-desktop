package brain

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

func TestRenderCroppedBadges(t *testing.T) {
	t.Parallel()
	base := image.NewRGBA(image.Rect(0, 0, 400, 300))
	draw.Draw(base, base.Bounds(), &image.Uniform{color.RGBA{R: 240, G: 240, B: 240, A: 255}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, base, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode base: %v", err)
	}

	outBytes, err := RenderCroppedBadges(buf.Bytes(), [4]int{50, 50, 200, 150}, []protocol.Element{
		{Tag: "B1", BBox: [4]int{80, 90, 60, 30}},
		{Tag: "E1", BBox: [4]int{350, 250, 40, 20}}, // outside crop
	})
	if err != nil {
		t.Fatalf("RenderCroppedBadges: %v", err)
	}
	outImg, err := jpeg.Decode(bytes.NewReader(outBytes))
	if err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if outImg.Bounds().Dx() != 200 || outImg.Bounds().Dy() != 150 {
		t.Fatalf("cropped size = %dx%d, want 200x150", outImg.Bounds().Dx(), outImg.Bounds().Dy())
	}
}
