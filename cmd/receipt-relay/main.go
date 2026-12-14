// Command receipt-relay accepts authenticated HTTP requests and writes the
// request body to a receipt printer.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ryantology/receipt-relay/internal/config"
	"github.com/ryantology/receipt-relay/internal/output"
	"github.com/ryantology/receipt-relay/internal/server"
)

// version is the release version. Override it at build time with
// -ldflags "-X main.version=x.y.z".
var version = "dev"

const readHeaderTimeout = 5 * time.Second

func main() {
	os.Exit(run(os.Args, os.Getenv, os.Stdout, os.Stderr))
}

// run starts the relay and returns the process exit code. It blocks until the
// process receives SIGINT or SIGTERM.
func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) > 1 && args[1] == "--version" {
		fmt.Fprintln(stdout, version)
		return 0
	}

	cfg, err := config.Load(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "receipt-relay: %v\n", err)
		return 1
	}

	logger := log.New(stdout, "", log.LstdFlags|log.LUTC)
	logger.Printf("receipt-relay %s starting: output=%s listen=%s", version, cfg.OutputTarget, cfg.Listen)
	if !cfg.ListenIsLoopback() {
		logger.Printf("warning: %s is reachable beyond this machine; the relay is meant to sit behind cloudflared", cfg.Listen)
	}

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintf(stderr, "receipt-relay: listen on %s: %v\n", cfg.Listen, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	handler := server.New(cfg, output.New(cfg), version, logger)
	if err := serve(ctx, listener, handler, cfg.WriteTimeout, logger); err != nil {
		fmt.Fprintf(stderr, "receipt-relay: %v\n", err)
		return 1
	}
	return 0
}

// serve runs handler on listener until ctx is canceled, then waits up to
// shutdownTimeout for in-flight requests to finish.
func serve(ctx context.Context, listener net.Listener, handler http.Handler, shutdownTimeout time.Duration, logger *log.Logger) error {
	httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(listener) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	logger.Printf("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
