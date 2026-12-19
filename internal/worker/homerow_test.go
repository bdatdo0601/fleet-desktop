package worker

import (
	"slices"
	"testing"
)

func TestCompileHomerowMapTaggingGridAndFiltering(t *testing.T) {
	t.Parallel()
	dump := RawDump{
		ActiveApp:  "chromium",
		ToolbarURL: "https://resy.com/cities/ny/carbone",
		Viewport:   [2]int{1200, 900},
		Nodes: []RawNode{
			{Role: "push button", Name: "Hidden", BBox: [4]int{10, 10, 80, 30}, Visible: false},
			{Role: "push button", Name: "Zero", BBox: [4]int{10, 10, 0, 0}, Visible: true},
			{Role: "push button", Name: "Offscreen", BBox: [4]int{1300, 10, 80, 30}, Visible: true},
			{Role: "entry", Name: "Email", BBox: [4]int{400, 100, 300, 40}, Visible: true, Editable: true},
			{Role: "password text", Name: "Password", BBox: [4]int{400, 160, 300, 40}, Visible: true, IsPassword: true, Editable: true},
			{Role: "check box", Name: "Unsubscribe from all", BBox: [4]int{400, 220, 20, 20}, Visible: true, Checked: false},
			{Role: "push button", Name: "Reserve Now", BBox: [4]int{500, 620, 180, 44}, Visible: true},
			{Role: "push button", Name: "", BBox: [4]int{100, 100, 32, 32}, Visible: true},
			{Role: "link", Name: "7:30 PM", BBox: [4]int{700, 400, 90, 36}, Visible: true},
			{Role: "table", Name: "Summary", BBox: [4]int{300, 320, 500, 200}, Visible: true},
		},
	}

	m := CompileHomerowMap(dump, 7, "sha256:abc", 160)
	if m.FrameSeq != 7 || m.ToolbarURL != "https://resy.com/cities/ny/carbone" {
		t.Fatalf("unexpected header: %+v", m)
	}
	if len(m.Elements) != 7 {
		t.Fatalf("got %d elements, want 7: %+v", len(m.Elements), m.Elements)
	}
	if m.UnlabeledCount != 1 {
		t.Fatalf("unlabeled_count = %d, want 1", m.UnlabeledCount)
	}

	byTag := map[string]struct {
		role string
		name string
	}{}
	for _, el := range m.Elements {
		byTag[el.Tag] = struct {
			role string
			name string
		}{role: el.Role, name: el.Name}
	}
	if byTag["B1"].name != "" || byTag["B2"].name != "Reserve Now" {
		t.Fatalf("unexpected button reading-order tags: %+v", byTag)
	}
	if byTag["E1"].name != "Email" || byTag["E2"].role != "password" {
		t.Fatalf("unexpected edit tags: %+v", byTag)
	}
	if byTag["C1"].name != "Unsubscribe from all" || byTag["A1"].name != "7:30 PM" || byTag["S1"].name != "Summary" {
		t.Fatalf("unexpected tags: %+v", byTag)
	}

	// Verify 20% overlap margin assigns cell near x=400 (boundary of g0 and g1) to BOTH g0,0 and g1,0.
	email := m.Elements[1]
	if email.Tag != "E1" {
		t.Fatalf("expected E1 at index 1, got %s", email.Tag)
	}
	if !slices.Contains(email.Grid, "g0,0") || !slices.Contains(email.Grid, "g1,0") {
		t.Fatalf("expected overlap grid cells g0,0 & g1,0 for Email at x=400, got %v", email.Grid)
	}
}

func TestCompileHomerowMapTruncation(t *testing.T) {
	t.Parallel()
	var nodes []RawNode
	for i := 0; i < 10; i++ {
		nodes = append(nodes, RawNode{
			Role:    "push button",
			Name:    "Btn",
			BBox:    [4]int{10, i * 40, 80, 30},
			Visible: true,
		})
	}
	m := CompileHomerowMap(RawDump{Viewport: [2]int{1280, 800}, Nodes: nodes}, 1, "h", 5)
	if len(m.Elements) != 5 || !m.Truncated {
		t.Fatalf("len=%d truncated=%v, want 5 true", len(m.Elements), m.Truncated)
	}
}
