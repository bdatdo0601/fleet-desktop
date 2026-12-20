package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

// RawNode is the OS-level accessibility node produced by atspi_dump.py.
type RawNode struct {
	Role       string   `json:"role"`
	Name       string   `json:"name"`
	Container  string   `json:"container,omitempty"`
	BBox       [4]int   `json:"bbox"`
	States     []string `json:"states,omitempty"`
	IsPassword bool     `json:"is_password,omitempty"`
	Visible    bool     `json:"visible"`
	Checked    bool     `json:"checked,omitempty"`
	Editable   bool     `json:"editable,omitempty"`
}

// RawDump is the JSON document emitted by `atspi_dump.py map`.
type RawDump struct {
	ActiveApp  string               `json:"active_app"`
	ToolbarURL string               `json:"toolbar_url"`
	Viewport   [2]int               `json:"viewport"`
	Containers []protocol.Container `json:"containers,omitempty"`
	Nodes      []RawNode            `json:"nodes"`
}

const (
	defaultMaxElements = 160
	gridCols           = 3
	gridRows           = 3
	gridOverlapFrac    = 0.20
)

// CompileHomerowMap converts a RawDump into a canonical, reading-order-sorted HomerowMap.
// Invisible, tiny (<4px), and fully occluded elements are dropped before tagging.
func CompileHomerowMap(dump RawDump, frameSeq uint32, frameHash string, maxElements int) protocol.HomerowMap {
	if maxElements <= 0 {
		maxElements = defaultMaxElements
	}
	vp := dump.Viewport
	if vp[0] <= 0 {
		vp[0] = 1280
	}
	if vp[1] <= 0 {
		vp[1] = 800
	}

	type classified struct {
		prefix string
		role   string
		node   RawNode
	}

	var candidates []classified
	for _, n := range dump.Nodes {
		if !n.Visible {
			continue
		}
		if n.BBox[2] < 4 || n.BBox[3] < 4 {
			continue
		}
		// Drop nodes completely outside the viewport.
		if n.BBox[0]+n.BBox[2] <= 0 || n.BBox[1]+n.BBox[3] <= 0 || n.BBox[0] >= vp[0] || n.BBox[1] >= vp[1] {
			continue
		}
		prefix, canonRole := classifyATSPIRole(n)
		if prefix == "" {
			continue
		}
		candidates = append(candidates, classified{prefix: prefix, role: canonRole, node: n})
	}

	// Sort in reading order: top-to-bottom (with small row tolerance), then left-to-right.
	sort.SliceStable(candidates, func(i, j int) bool {
		yi, yj := candidates[i].node.BBox[1], candidates[j].node.BBox[1]
		if absInt(yi-yj) > 6 {
			return yi < yj
		}
		return candidates[i].node.BBox[0] < candidates[j].node.BBox[0]
	})

	// Drop elements fully covered by a later (higher z-order) container/modal or button.
	// Note: container dialogs are checked only against non-container nodes outside the dialog.
	var dialogBoxes [][4]int
	for _, c := range dump.Containers {
		if strings.EqualFold(c.Role, "dialog") && c.BBox[2] >= 40 && c.BBox[3] >= 40 {
			dialogBoxes = append(dialogBoxes, c.BBox)
		}
	}

	counters := map[string]int{}
	elements := make([]protocol.Element, 0, minInt(len(candidates), maxElements))
	unlabeled := 0
	truncated := false

	for _, c := range candidates {
		// If a modal dialog exists, skip elements outside the dialog bbox when fully occluded.
		if c.node.Container == "" && len(dialogBoxes) > 0 && isFullyCoveredByAny(c.node.BBox, dialogBoxes) {
			continue
		}
		if len(elements) >= maxElements {
			truncated = true
			break
		}
		counters[c.prefix]++
		tag := fmt.Sprintf("%s%d", c.prefix, counters[c.prefix])
		name := strings.TrimSpace(c.node.Name)
		states := normalizeStates(c.node, name)
		if name == "" && c.prefix != "S" {
			unlabeled++
		}
		cx := c.node.BBox[0] + c.node.BBox[2]/2
		cy := c.node.BBox[1] + c.node.BBox[3]/2
		elements = append(elements, protocol.Element{
			Tag:       tag,
			Role:      c.role,
			Name:      name,
			Container: c.node.Container,
			Grid:      computeGridCells(c.node.BBox, vp),
			BBox:      c.node.BBox,
			Center:    [2]int{cx, cy},
			States:    states,
			Source:    "atspi",
		})
	}

	activeApp := strings.TrimSpace(dump.ActiveApp)
	toolbarURL := strings.TrimSpace(dump.ToolbarURL)
	if strings.TrimSpace(frameHash) == "" {
		frameHash = computeHomerowHash(activeApp, toolbarURL, elements)
	}

	return protocol.HomerowMap{
		FrameSeq:       frameSeq,
		FrameHash:      frameHash,
		Viewport:       vp,
		ActiveApp:      activeApp,
		ToolbarURL:     toolbarURL,
		Containers:     dump.Containers,
		Elements:       elements,
		UnlabeledCount: unlabeled,
		Truncated:      truncated,
	}
}

func computeHomerowHash(activeApp, toolbarURL string, elements []protocol.Element) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s\n", activeApp, toolbarURL)
	for _, el := range elements {
		_, _ = fmt.Fprintf(h, "%s|%s|%s|%d,%d,%d,%d|%s\n",
			el.Tag, el.Role, el.Name,
			el.BBox[0], el.BBox[1], el.BBox[2], el.BBox[3],
			strings.Join(el.States, ","),
		)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func classifyATSPIRole(n RawNode) (prefix, role string) {
	if n.IsPassword {
		return "E", "password"
	}
	r := strings.ToLower(strings.TrimSpace(n.Role))
	r = strings.TrimPrefix(r, "role_")
	switch r {
	case "push button", "button", "toggle button", "split button":
		return "B", "button"
	case "password text", "password":
		return "E", "password"
	case "entry", "text", "edit", "autocomplete", "combo box", "combobox", "spin button", "search":
		return "E", "edit"
	case "check box", "checkbox", "radio button", "radio", "switch", "check menu item", "radio menu item":
		return "C", "checkbox"
	case "link", "anchor", "page tab", "tab", "menu item", "menuitem", "list item":
		return "A", "link"
	case "table", "list", "scroll pane", "document web", "panel", "section", "landmark", "main", "form", "dialog":
		if strings.TrimSpace(n.Name) != "" || r == "table" || r == "scroll pane" {
			return "S", r
		}
		return "", ""
	default:
		return "", ""
	}
}

func normalizeStates(n RawNode, name string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range n.States {
		add(s)
	}
	if n.IsPassword {
		add("password")
	}
	if n.Checked {
		add("checked")
	}
	if n.Editable {
		add("editable")
	}
	if name == "" && !n.IsPassword {
		add("unlabeled")
	}
	return out
}

// computeGridCells assigns an element to all 3x3 cells it touches using a 20% overlap margin.
func computeGridCells(bbox [4]int, vp [2]int) []string {
	cellW := float64(vp[0]) / float64(gridCols)
	cellH := float64(vp[1]) / float64(gridRows)
	padX := cellW * gridOverlapFrac
	padY := cellH * gridOverlapFrac

	x0 := float64(bbox[0])
	y0 := float64(bbox[1])
	x1 := float64(bbox[0] + bbox[2])
	y1 := float64(bbox[1] + bbox[3])

	var cells []string
	for row := 0; row < gridRows; row++ {
		cy0 := float64(row)*cellH - padY
		cy1 := float64(row+1)*cellH + padY
		if y1 < cy0 || y0 > cy1 {
			continue
		}
		for col := 0; col < gridCols; col++ {
			cx0 := float64(col)*cellW - padX
			cx1 := float64(col+1)*cellW + padX
			if x1 < cx0 || x0 > cx1 {
				continue
			}
			cells = append(cells, fmt.Sprintf("g%d,%d", col, row))
		}
	}
	if len(cells) == 0 {
		cells = append(cells, "g1,1")
	}
	return cells
}

func isFullyCoveredByAny(box [4]int, covers [][4]int) bool {
	for _, c := range covers {
		if box[0] >= c[0] && box[1] >= c[1] && box[0]+box[2] <= c[0]+c[2] && box[1]+box[3] <= c[1]+c[3] {
			return true
		}
	}
	return false
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
