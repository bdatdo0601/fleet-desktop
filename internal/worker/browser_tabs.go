package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// chromiumOps abstracts the process and X11 operations used to reuse a running Chromium.
type chromiumOps struct {
	// findPID returns the PID of the main Chromium process using profileDir, or 0.
	findPID func(profileDir string) int
	// navigate loads url in the active tab of the running Chromium window.
	navigate func(ctx context.Context, display, url string) error
	// launch starts a new Chromium process and returns its PID.
	launch func(args []string) (int, error)
}

// openChromium navigates the current tab when Chromium already runs on profileDir, so repeated
// opens do not pile up tabs (a second launch on the same profile always opens a new tab).
// It falls back to a launch when no browser runs or navigation fails.
func openChromium(ctx context.Context, display, profileDir, targetURL string, ops chromiumOps) (int, bool, error) {
	if pid := ops.findPID(profileDir); pid > 0 {
		if err := ops.navigate(ctx, display, targetURL); err == nil {
			return pid, true, nil
		}
	}
	pid, err := ops.launch(chromiumArgs(profileDir, targetURL))
	return pid, false, err
}

// findChromiumPID scans /proc for the main (non --type=) Chromium process using profileDir.
func findChromiumPID(profileDir string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	want := "--user-data-dir=" + profileDir
	for _, ent := range entries {
		pid, convErr := strconv.Atoi(ent.Name())
		if convErr != nil {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
		if readErr != nil || len(raw) == 0 {
			continue
		}
		if isMainChromiumCmdline(strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"), want) {
			return pid
		}
	}
	return 0
}

func isMainChromiumCmdline(argv []string, profileFlag string) bool {
	if len(argv) == 0 || !strings.Contains(filepath.Base(argv[0]), "chrom") {
		return false
	}
	hasProfile := false
	for _, a := range argv[1:] {
		if strings.HasPrefix(a, "--type=") {
			return false
		}
		if a == profileFlag {
			hasProfile = true
		}
	}
	return hasProfile
}

// navigateChromiumTab focuses the newest visible Chromium window and loads url in its active
// tab through the address bar. The URL goes through xdotool stdin, never argv.
func navigateChromiumTab(ctx context.Context, display, targetURL string) error {
	xdo := findAnyExecutable("xdotool")
	if xdo == "" {
		return errors.New("xdotool binary not found")
	}
	env := append(os.Environ(), "DISPLAY="+display)
	run := func(stdin []byte, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, xdo, args...)
		cmd.Env = env
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("xdotool %s failed: %w", args[0], err)
		}
		return out, nil
	}
	out, err := run(nil, "search", "--onlyvisible", "--class", "chromium")
	if err != nil {
		return err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return errors.New("no visible chromium window")
	}
	steps := [][]string{
		{"windowactivate", "--sync", ids[len(ids)-1]},
		{"key", "--clearmodifiers", "ctrl+l"},
	}
	for _, s := range steps {
		if _, err := run(nil, s...); err != nil {
			return err
		}
	}
	if _, err := run([]byte(targetURL), "type", "--clearmodifiers", "--delay", "5", "--file", "-"); err != nil {
		return err
	}
	_, err = run(nil, "key", "--clearmodifiers", "Return")
	return err
}
