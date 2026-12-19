package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bdatdo0601/fleet-desktop/internal/config"
	"github.com/bdatdo0601/fleet-desktop/internal/server"
)

// Version is injected at release build time via -ldflags.
var Version = "dev"

func listenAddrFromEnv(getenv func(string) string) string {
	host := strings.TrimSpace(getenv("HOST"))
	if host == "" {
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(getenv("PORT"))
	if port == "" {
		port = "18440"
	}
	return net.JoinHostPort(host, port)
}

func configPathFromEnv(getenv func(string) string) string {
	dataDir := strings.TrimSpace(getenv("DATA_DIR"))
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "config.json")
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "version":
		fmt.Println(Version)
		return nil
	case "serve":
		return runServe()
	default:
		return fmt.Errorf("usage: fleet-desktop <serve|version> (got %q)", cmd)
	}
}

func runServe() error {
	cfgPath := configPathFromEnv(os.Getenv)
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		return err
	}
	addr := listenAddrFromEnv(os.Getenv)
	handler := server.New(server.Options{
		Config:      cfgMgr,
		WorkerToken: os.Getenv("WORKER_TOKEN"),
		Version:     Version,
	})
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("fleet-desktop %s listening on http://%s", Version, addr)
		if lErr := httpSrv.ListenAndServe(); lErr != nil && lErr != http.ErrServerClosed {
			errCh <- lErr
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "fleet-desktop: %v\n", err)
		os.Exit(1)
	}
}
