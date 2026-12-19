package brain

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"strings"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

// RenderCroppedBadges crops an in-memory JPEG copy and draws role-colored Homerow pills
// onto visible elements inside the crop region for the locate_visual fallback.
func RenderCroppedBadges(jpegBytes []byte, crop [4]int, elements []protocol.Element) ([]byte, error) {
	src, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return nil, err
	}
	sb := src.Bounds()
	rect := image.Rect(crop[0], crop[1], crop[0]+crop[2], crop[1]+crop[3]).Intersect(sb)
	if rect.Empty() {
		rect = sb
	}

	canvas := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	draw.Draw(canvas, canvas.Bounds(), src, rect.Min, draw.Src)

	for _, el := range elements {
		ex0 := el.BBox[0] - rect.Min.X
		ey0 := el.BBox[1] - rect.Min.Y
		ex1 := ex0 + el.BBox[2]
		ey1 := ey0 + el.BBox[3]
		if ex1 <= 0 || ey1 <= 0 || ex0 >= rect.Dx() || ey0 >= rect.Dy() {
			continue
		}
		col := badgeColor(el.Tag)
		drawRectOutline(canvas, ex0, ey0, ex1, ey1, col, 2)
		drawPill(canvas, ex0, ey0, el.Tag, col)
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, canvas, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func badgeColor(tag string) color.RGBA {
	if tag == "" {
		return color.RGBA{R: 59, G: 130, B: 246, A: 255}
	}
	switch strings.ToUpper(tag[:1]) {
	case "B":
		return color.RGBA{R: 37, G: 99, B: 235, A: 255} // blue
	case "E":
		return color.RGBA{R: 22, G: 163, B: 74, A: 255} // green
	case "C":
		return color.RGBA{R: 217, G: 119, B: 6, A: 255} // amber
	case "A":
		return color.RGBA{R: 124, G: 58, B: 237, A: 255} // purple
	default:
		return color.RGBA{R: 13, G: 148, B: 136, A: 255} // teal
	}
}

func drawRectOutline(img *image.RGBA, x0, y0, x1, y1 int, col color.RGBA, thick int) {
	b := img.Bounds()
	put := func(x, y int) {
		if x >= b.Min.X && x < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
			img.SetRGBA(x, y, col)
		}
	}
	for t := 0; t < thick; t++ {
		for x := x0; x <= x1; x++ {
			put(x, y0+t)
			put(x, y1-t)
		}
		for y := y0; y <= y1; y++ {
			put(x0+t, y)
			put(x1-t, y)
		}
	}
}

// 5x7 compact bitmap glyphs for uppercase Homerow tags (A, B, C, E, S, 0-9).
var glyphs5x7 = map[rune][7]uint8{
	'A': {0b01110, 0b10001, 0b10001, 0b11111, 0b10001, 0b10001, 0b10001},
	'B': {0b11110, 0b10001, 0b10001, 0b11110, 0b10001, 0b10001, 0b11110},
	'C': {0b01111, 0b10000, 0b10000, 0b10000, 0b10000, 0b10000, 0b01111},
	'E': {0b11111, 0b10000, 0b10000, 0b11110, 0b10000, 0b10000, 0b11111},
	'S': {0b01111, 0b10000, 0b10000, 0b01110, 0b00001, 0b00001, 0b11110},
	'0': {0b01110, 0b10001, 0b10011, 0b10101, 0b11001, 0b10001, 0b01110},
	'1': {0b00100, 0b01100, 0b00100, 0b00100, 0b00100, 0b00100, 0b01110},
	'2': {0b01110, 0b10001, 0b00001, 0b00110, 0b01000, 0b10000, 0b11111},
	'3': {0b11110, 0b00001, 0b00001, 0b01110, 0b00001, 0b00001, 0b11110},
	'4': {0b00010, 0b00110, 0b01010, 0b10010, 0b11111, 0b00010, 0b00010},
	'5': {0b11111, 0b10000, 0b11110, 0b00001, 0b00001, 0b10001, 0b01110},
	'6': {0b01110, 0b10000, 0b11110, 0b10001, 0b10001, 0b10001, 0b01110},
	'7': {0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b01000, 0b01000},
	'8': {0b01110, 0b10001, 0b10001, 0b01110, 0b10001, 0b10001, 0b01110},
	'9': {0b01110, 0b10001, 0b10001, 0b01111, 0b00001, 0b00001, 0b01110},
}

func drawPill(img *image.RGBA, x, y int, label string, bg color.RGBA) {
	label = strings.ToUpper(strings.TrimSpace(label))
	if label == "" {
		return
	}
	w := len(label)*6 + 4
	h := 11
	px := x
	py := y - h
	if py < 0 {
		py = y
	}
	if px < 0 {
		px = 0
	}
	if px+w > img.Bounds().Max.X {
		px = img.Bounds().Max.X - w
	}
	if px < 0 {
		px = 0
	}
	draw.Draw(img, image.Rect(px, py, px+w, py+h), &image.Uniform{bg}, image.Point{}, draw.Src)

	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	for i, r := range label {
		g, ok := glyphs5x7[r]
		if !ok {
			continue
		}
		gx := px + 2 + i*6
		gy := py + 2
		for row := 0; row < 7; row++ {
			for col := 0; col < 5; col++ {
				if (g[row]>>(4-col))&1 == 1 {
					tx, ty := gx+col, gy+row
					if tx >= 0 && tx < img.Bounds().Max.X && ty >= 0 && ty < img.Bounds().Max.Y {
						img.SetRGBA(tx, ty, white)
					}
				}
			}
		}
	}
}
