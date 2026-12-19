package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/bdatdo0601/fleet-desktop/internal/worker"
)

// Version is injected at release build time via -ldflags.
var Version = "dev"

func loadConfig(getenv func(string) string) (worker.Config, error) {
	cfg := worker.Config{
		WorkerID:    strings.TrimSpace(getenv("WORKER_ID")),
		Token:       strings.TrimSpace(getenv("WORKER_TOKEN")),
		PluginWSURL: strings.TrimSpace(getenv("PLUGIN_WS_URL")),
		Version:     Version,
		Display:     strings.TrimSpace(getenv("DISPLAY")),
		VNCAddr:     strings.TrimSpace(getenv("VNC_ADDR")),
		ProfilesDir: strings.TrimSpace(getenv("PROFILES_DIR")),
	}
	if cfg.Token == "" {
		return worker.Config{}, errors.New("WORKER_TOKEN is required")
	}
	if cfg.PluginWSURL == "" {
		return worker.Config{}, errors.New("PLUGIN_WS_URL is required")
	}
	if !strings.HasPrefix(cfg.PluginWSURL, "ws://") && !strings.HasPrefix(cfg.PluginWSURL, "wss://") {
		return worker.Config{}, fmt.Errorf("PLUGIN_WS_URL must use ws:// or wss:// scheme, got %q", cfg.PluginWSURL)
	}
	return cfg, nil
}

func run(args []string) error {
	cmd := "run"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "version":
		fmt.Println(Version)
		return nil
	case "run":
		cfg, err := loadConfig(os.Getenv)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return worker.Run(ctx, cfg)
	default:
		return fmt.Errorf("usage: desktop-worker <run|version> (got %q)", cmd)
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "desktop-worker: %v\n", err)
		os.Exit(1)
	}
}
