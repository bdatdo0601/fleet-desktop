package main

import "testing"

func TestEnvHelpers(t *testing.T) {
	t.Parallel()
	empty := func(string) string { return "" }
	if got := listenAddrFromEnv(empty); got != "127.0.0.1:18440" {
		t.Fatalf("default listen addr = %q, want 127.0.0.1:18440", got)
	}
	if got := configPathFromEnv(empty); got != "" {
		t.Fatalf("empty data dir config path = %q, want empty", got)
	}

	custom := func(k string) string {
		switch k {
		case "HOST":
			return "::1"
		case "PORT":
			return "19999"
		case "DATA_DIR":
			return "/tmp/fd"
		default:
			return ""
		}
	}
	if got := listenAddrFromEnv(custom); got != "[::1]:19999" {
		t.Fatalf("custom listen addr = %q, want [::1]:19999", got)
	}
	if got := configPathFromEnv(custom); got != "/tmp/fd/config.json" {
		t.Fatalf("custom config path = %q, want /tmp/fd/config.json", got)
	}
}
