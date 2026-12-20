// Package brain implements the staged zero-OCR Homerow + Jev planner, action parser,
// cropped visual badge fallback, and Safety/Commit Gate orchestrator.
package brain

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/bdatdo0601/fleet-desktop/internal/protocol"
)

// Action represents one parsed line from the Branch C planner output.
type Action struct {
	Verb      string
	Tag       string
	Text      string
	Key       string
	Dir       string
	Pct       int
	SettleMS  int
	CiteFrame uint32
	OPItem    string
	OPField   string
	Raw       string
}

var (
	shellPipeRe     = regexp.MustCompile(`(?i)\b(?:curl|wget)\b[^\n]*\|\s*(?:ba|z|da|k|a|c|tc|mk|ya)?sh\b`)
	deleteAccountRe = regexp.MustCompile(`(?i)\b(?:delete|close|remove|terminate|deactivate|erase)\s+(?:my\s+|this\s+|the\s+)?account\b`)
	commitVerbRe    = regexp.MustCompile(`(?i)\b(?:reserve|book|buy|purchase|checkout|pay|submit\s+order|place\s+order|confirm\s+booking|cancel\s+reservation)\b`)
	kvAttrRe        = regexp.MustCompile(`([a-z_]+)=("([^"]*)"|[^\s]+)`)
)

// knownVerbs lists every action verb the Branch C planner may emit.
var knownVerbs = map[string]bool{
	"click": true, "fill": true, "toggle": true, "select": true, "scroll": true,
	"open": true, "key": true, "read": true, "wait": true, "locate_visual": true,
	"fill_secret": true, "need_otp": true, "need_human": true, "confirm_commit": true, "done": true,
}

// ParseActions parses the bounded line-oriented command output from Branch C.
// Lines that do not start with a known verb are planner commentary and are skipped;
// a malformed line that starts with a known verb is an error.
func ParseActions(output string) ([]Action, error) {
	lines := strings.Split(output, "\n")
	var actions []Action
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "```") {
			continue
		}
		if tokens := tokenizeLine(line); len(tokens) == 0 || !knownVerbs[strings.ToLower(tokens[0])] {
			continue
		}
		a, err := parseOneLine(line)
		if err != nil {
			return nil, fmt.Errorf("parse line %q: %w", line, err)
		}
		actions = append(actions, a)
		if len(actions) >= 6 {
			break
		}
	}
	if len(actions) == 0 {
		return nil, fmt.Errorf("no action lines in planner output")
	}
	return actions, nil
}

func parseTag(verb, token string) (string, error) {
	tag := strings.ToUpper(token)
	if !isTagLike(tag) {
		return "", fmt.Errorf("%s target %q is not a Homerow tag", verb, token)
	}
	return tag, nil
}

func parseOneLine(line string) (Action, error) {
	tokens := tokenizeLine(line)
	if len(tokens) == 0 {
		return Action{}, fmt.Errorf("empty line")
	}
	verb := strings.ToLower(tokens[0])
	a := Action{Verb: verb, Raw: line}
	switch verb {
	case "click":
		if len(tokens) < 2 {
			return Action{}, fmt.Errorf("click requires tag")
		}
		tag, err := parseTag(verb, tokens[1])
		if err != nil {
			return Action{}, err
		}
		a.Tag = tag
	case "fill":
		if len(tokens) < 3 {
			return Action{}, fmt.Errorf("fill requires tag and text")
		}
		tag, err := parseTag(verb, tokens[1])
		if err != nil {
			return Action{}, err
		}
		a.Tag = tag
		a.Text = tokens[2]
	case "toggle":
		if len(tokens) < 3 {
			return Action{}, fmt.Errorf("toggle requires tag and on|off")
		}
		tag, err := parseTag(verb, tokens[1])
		if err != nil {
			return Action{}, err
		}
		a.Tag = tag
		a.Text = strings.ToLower(tokens[2])
	case "select":
		if len(tokens) < 3 {
			return Action{}, fmt.Errorf("select requires tag and option")
		}
		tag, err := parseTag(verb, tokens[1])
		if err != nil {
			return Action{}, err
		}
		a.Tag = tag
		a.Text = tokens[2]
	case "scroll":
		idx := 1
		if idx < len(tokens) && isTagLike(tokens[idx]) {
			a.Tag = strings.ToUpper(tokens[idx])
			idx++
		}
		if idx < len(tokens) {
			a.Dir = strings.ToLower(tokens[idx])
			idx++
		}
		if idx < len(tokens) {
			pctStr := strings.TrimSuffix(tokens[idx], "%")
			if n, err := strconv.Atoi(pctStr); err == nil {
				a.Pct = n
			}
		}
	case "done":
		for _, tok := range tokens[1:] {
			low := strings.ToLower(tok)
			if strings.HasPrefix(low, "cite=") || strings.HasPrefix(low, "frame=") {
				rawVal := tok[strings.IndexByte(tok, '=')+1:]
				rawVal = strings.TrimPrefix(strings.TrimPrefix(rawVal, "F"), "f")
				n, err := strconv.ParseUint(rawVal, 10, 32)
				if err != nil || n == 0 {
					return Action{}, fmt.Errorf("done cite requires positive numeric frame_seq")
				}
				a.CiteFrame = uint32(n)
				continue
			}
			if a.Text == "" {
				a.Text = tok
			}
		}
	case "open", "locate_visual", "need_human", "confirm_commit":
		if len(tokens) < 2 {
			return Action{}, fmt.Errorf("%s requires quoted argument", verb)
		}
		a.Text = tokens[1]
	case "read":
		if len(tokens) >= 2 {
			a.Tag = tokens[1]
		} else {
			a.Tag = "page"
		}
	case "key":
		if len(tokens) < 2 {
			return Action{}, fmt.Errorf("key requires combo")
		}
		a.Key = tokens[1]
	case "wait":
		if len(tokens) >= 2 && strings.ToLower(tokens[1]) != "settle" {
			if n, err := strconv.Atoi(tokens[1]); err == nil {
				a.SettleMS = n
			}
		}
		if a.SettleMS <= 0 {
			a.SettleMS = 600
		}
	case "fill_secret":
		if len(tokens) < 2 {
			return Action{}, fmt.Errorf("fill_secret requires tag")
		}
		tag, err := parseTag(verb, tokens[1])
		if err != nil {
			return Action{}, err
		}
		a.Tag = tag
		for _, m := range kvAttrRe.FindAllStringSubmatch(line, -1) {
			k := strings.ToLower(m[1])
			v := m[3]
			if v == "" && !strings.HasPrefix(m[2], `"`) {
				v = m[2]
			}
			switch k {
			case "op_item":
				a.OPItem = v
			case "field":
				a.OPField = strings.ToLower(v)
			}
		}
		if a.OPItem == "" || a.OPField == "" {
			return Action{}, fmt.Errorf("fill_secret requires op_item and field")
		}
	case "need_otp":
		if len(tokens) >= 2 {
			a.Text = tokens[1]
		}
		for _, m := range kvAttrRe.FindAllStringSubmatch(line, -1) {
			if strings.EqualFold(m[1], "target") {
				v := m[3]
				if v == "" {
					v = m[2]
				}
				a.Tag = strings.ToUpper(v)
			}
		}
	default:
		return Action{}, fmt.Errorf("unknown verb %q", verb)
	}
	return a, nil
}

func tokenizeLine(line string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range line {
		if escaped {
			switch r {
			case 'n':
				cur.WriteByte('\n')
			case 't':
				cur.WriteByte('\t')
			default:
				cur.WriteRune(r)
			}
			escaped = false
			continue
		}
		if r == '\\' && inQuote {
			escaped = true
			continue
		}
		if r == '"' {
			inQuote = !inQuote
			if !inQuote {
				flush()
			}
			continue
		}
		if !inQuote && (r == ' ' || r == '\t') {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}

func isTagLike(s string) bool {
	if len(s) < 2 {
		return false
	}
	switch strings.ToUpper(s[:1]) {
	case "B", "E", "C", "A", "S":
		_, err := strconv.Atoi(s[1:])
		return err == nil
	default:
		return false
	}
}

// ClassifyActionRisk checks an action and its live target element against the hard destructive
// floor and commit verb heuristics. Returns ("delete_account"|"shell_pipe"|"commit"|"", isDestructive).
func ClassifyActionRisk(a Action, target *protocol.Element) (riskAction string, destructive bool) {
	if shellPipeRe.MatchString(a.Text) || shellPipeRe.MatchString(a.Raw) {
		return "shell_pipe", true
	}
	if target != nil && deleteAccountRe.MatchString(target.Name) {
		return "delete_account", true
	}
	if a.Verb == "confirm_commit" {
		return "commit", false
	}
	if a.Verb == "click" && target != nil && commitVerbRe.MatchString(target.Name) {
		return "commit", false
	}
	return "", false
}

// RedactActionSummary returns a safe audit summary with secrets and OTPs stripped.
func RedactActionSummary(a Action) string {
	switch a.Verb {
	case "fill_secret":
		return fmt.Sprintf("fill_secret %s op_item=%q field=%q", a.Tag, a.OPItem, a.OPField)
	case "need_otp":
		return "need_otp [redacted]"
	default:
		if len(a.Raw) > 160 {
			return a.Raw[:160] + "..."
		}
		return a.Raw
	}
}
