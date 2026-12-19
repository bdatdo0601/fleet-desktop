package worker

import (
	"context"
	"errors"
	"testing"
)

func TestOpenChromiumReusesRunningBrowser(t *testing.T) {
	t.Parallel()
	var navigated string
	launched := false
	pid, reused, err := openChromium(context.Background(), ":1", "/p", "https://resy.com", chromiumOps{
		findPID:  func(string) int { return 4242 },
		navigate: func(_ context.Context, _, url string) error { navigated = url; return nil },
		launch:   func([]string) (int, error) { launched = true; return 1, nil },
	})
	if err != nil || !reused || pid != 4242 || navigated != "https://resy.com" || launched {
		t.Fatalf("got pid=%d reused=%v navigated=%q launched=%v err=%v, want reuse of 4242 without launch", pid, reused, navigated, launched, err)
	}
}

func TestOpenChromiumLaunchesWhenNotRunningOrNavigateFails(t *testing.T) {
	t.Parallel()
	for name, ops := range map[string]chromiumOps{
		"not running": {
			findPID:  func(string) int { return 0 },
			navigate: func(context.Context, string, string) error { t.Error("navigate must not run"); return nil },
		},
		"navigate fails": {
			findPID:  func(string) int { return 4242 },
			navigate: func(context.Context, string, string) error { return errors.New("no window") },
		},
	} {
		var gotArgs []string
		ops.launch = func(a []string) (int, error) { gotArgs = a; return 77, nil }
		pid, reused, err := openChromium(context.Background(), ":1", "/p", "https://resy.com", ops)
		if err != nil || reused || pid != 77 || gotArgs[len(gotArgs)-1] != "https://resy.com" {
			t.Fatalf("%s: got pid=%d reused=%v args=%q err=%v, want fresh launch", name, pid, reused, gotArgs, err)
		}
	}
}

func TestIsMainChromiumCmdline(t *testing.T) {
	t.Parallel()
	flag := "--user-data-dir=/var/lib/fleet-desktop/profiles/chromium"
	cases := []struct {
		argv []string
		want bool
	}{
		{[]string{"/usr/lib/chromium/chromium", flag, "--force-renderer-accessibility", "https://a"}, true},
		{[]string{"/usr/lib/chromium/chromium", "--type=renderer", flag}, false},
		{[]string{"/usr/lib/chromium/chromium", "--user-data-dir=/tmp/other"}, false},
		{[]string{"/usr/bin/bash", "-c", flag}, false},
	}
	for _, c := range cases {
		if got := isMainChromiumCmdline(c.argv, flag); got != c.want {
			t.Fatalf("isMainChromiumCmdline(%q) = %v, want %v", c.argv, got, c.want)
		}
	}
}
