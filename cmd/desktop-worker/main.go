package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// Version is injected at release build time via -ldflags.
var Version = "dev"

type workerConfig struct {
	WorkerID    string
	Token       string
	PluginWSURL string
	Display     string
	VNCAddr     string
	ProfilesDir string
}

func loadConfig(getenv func(string) string) (workerConfig, error) {
	cfg := workerConfig{
		WorkerID:    strings.TrimSpace(getenv("WORKER_ID")),
		Token:       strings.TrimSpace(getenv("WORKER_TOKEN")),
		PluginWSURL: strings.TrimSpace(getenv("PLUGIN_WS_URL")),
		Display:     strings.TrimSpace(getenv("DISPLAY")),
		VNCAddr:     strings.TrimSpace(getenv("VNC_ADDR")),
		ProfilesDir: strings.TrimSpace(getenv("PROFILES_DIR")),
	}
	if cfg.WorkerID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "desktop-worker"
		}
		cfg.WorkerID = host
	}
	if cfg.Display == "" {
		cfg.Display = ":1"
	}
	if cfg.VNCAddr == "" {
		cfg.VNCAddr = "127.0.0.1:5901"
	}
	if cfg.ProfilesDir == "" {
		cfg.ProfilesDir = "/var/lib/fleet-desktop/profiles"
	}
	if cfg.Token == "" {
		return workerConfig{}, errors.New("WORKER_TOKEN is required")
	}
	if cfg.PluginWSURL == "" {
		return workerConfig{}, errors.New("PLUGIN_WS_URL is required")
	}
	if !strings.HasPrefix(cfg.PluginWSURL, "ws://") && !strings.HasPrefix(cfg.PluginWSURL, "wss://") {
		return workerConfig{}, fmt.Errorf("PLUGIN_WS_URL must use ws:// or wss:// scheme, got %q", cfg.PluginWSURL)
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
		log.Printf(
			"desktop-worker %s ready (id=%s display=%s vnc=%s profiles=%s target=%s) — Phase 1 skeleton awaiting WS/AT-SPI2/XTest loop",
			Version, cfg.WorkerID, cfg.Display, cfg.VNCAddr, cfg.ProfilesDir, cfg.PluginWSURL,
		)
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		<-ctx.Done()
		log.Printf("desktop-worker %s shutting down", Version)
		return nil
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
