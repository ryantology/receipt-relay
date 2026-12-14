// Package server implements the relay's HTTP API: POST /print and GET /status.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/ryantology/receipt-relay/internal/config"
	"github.com/ryantology/receipt-relay/internal/output"
)

const statusCheckTimeout = 3 * time.Second

type relay struct {
	tokenDigest [sha256.Size]byte
	maxBytes    int64
	timeout     time.Duration
	out         output.Output
	version     string
	logger      *log.Logger
	// printLock has capacity 1. A held slot means a write may still be
	// touching the printer.
	printLock chan struct{}
}

// New returns the HTTP handler that serves /print and /status. It writes one
// log line per request to logger and never logs the token or print contents.
func New(cfg config.Config, out output.Output, version string, logger *log.Logger) http.Handler {
	return &relay{
		tokenDigest: sha256.Sum256([]byte(cfg.Token)),
		maxBytes:    cfg.MaxBytes,
		timeout:     cfg.WriteTimeout,
		out:         out,
		version:     version,
		logger:      logger,
		printLock:   make(chan struct{}, 1),
	}
}

// statusRecorder captures the response status and request byte count for the
// access log.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	recorder.status = status
	recorder.ResponseWriter.WriteHeader(status)
}

func (relay *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	relay.route(recorder, r)
	relay.logger.Printf("%s %s %d %d %dms", r.Method, r.URL.Path, recorder.status, recorder.bytes, time.Since(started).Milliseconds())
}

func (relay *relay) route(recorder *statusRecorder, r *http.Request) {
	var allowed string
	var handler func(*statusRecorder, *http.Request)
	switch r.URL.Path {
	case "/print":
		allowed, handler = http.MethodPost, relay.handlePrint
	case "/status":
		allowed, handler = http.MethodGet, relay.handleStatus
	default:
		writeJSON(recorder, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if r.Method != allowed {
		recorder.Header().Set("Allow", allowed)
		writeJSON(recorder, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if !relay.authorized(r) {
		writeJSON(recorder, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	handler(recorder, r)
}

func (relay *relay) authorized(r *http.Request) bool {
	scheme, presented, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	digest := sha256.Sum256([]byte(strings.TrimSpace(presented)))
	return subtle.ConstantTimeCompare(digest[:], relay.tokenDigest[:]) == 1
}

func (relay *relay) handlePrint(recorder *statusRecorder, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(recorder, r.Body, relay.maxBytes))
	recorder.bytes = len(data)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(recorder, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
			return
		}
		writeJSON(recorder, http.StatusBadRequest, map[string]any{"error": "could not read body"})
		return
	}
	if len(data) == 0 {
		writeJSON(recorder, http.StatusBadRequest, map[string]any{"error": "empty body"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), relay.timeout)
	defer cancel()

	select {
	case relay.printLock <- struct{}{}:
	case <-ctx.Done():
		relay.logger.Printf("print waited for the printer lock until the deadline: %v", ctx.Err())
		writeJSON(recorder, http.StatusGatewayTimeout, map[string]any{"error": "printer did not respond"})
		return
	}

	// The goroutine owns the lock until Write returns, even after the handler
	// gives up, so a stuck write cannot interleave with a later job.
	result := make(chan error, 1)
	go func() {
		err := relay.out.Write(ctx, data)
		<-relay.printLock
		result <- err
	}()

	select {
	case err := <-result:
		if err != nil {
			relay.writePrintError(recorder, err)
			return
		}
		writeRaw(recorder, http.StatusOK, fmt.Sprintf(`{"ok":true,"bytes":%d}`, len(data)))
	case <-ctx.Done():
		relay.logger.Printf("print write passed the deadline: %v", ctx.Err())
		writeJSON(recorder, http.StatusGatewayTimeout, map[string]any{"error": "printer did not respond"})
	}
}

func (relay *relay) writePrintError(recorder *statusRecorder, err error) {
	relay.logger.Printf("print failed: %v", err)
	if errors.Is(err, output.ErrTimeout) {
		writeJSON(recorder, http.StatusGatewayTimeout, map[string]any{"error": "printer did not respond"})
		return
	}
	writeJSON(recorder, http.StatusBadGateway, map[string]any{"error": "printer unreachable"})
}

func (relay *relay) handleStatus(recorder *statusRecorder, r *http.Request) {
	reachable := true
	// A held lock means a print is in progress, so skip the check rather than
	// disturb the printer.
	if len(relay.printLock) == 0 {
		ctx, cancel := context.WithTimeout(r.Context(), statusCheckTimeout)
		defer cancel()
		if err := relay.out.Check(ctx); err != nil {
			reachable = false
			relay.logger.Printf("status check failed: %v", err)
			if errors.Is(err, syscall.EBUSY) {
				relay.logger.Printf("warning: another program holds the printer")
			}
		}
	}
	versionJSON, _ := json.Marshal(relay.version)
	writeRaw(recorder, http.StatusOK, fmt.Sprintf(`{"ok":true,"printer_reachable":%t,"version":%s}`, reachable, versionJSON))
}

func writeJSON(w http.ResponseWriter, status int, body map[string]any) {
	encoded, _ := json.Marshal(body)
	writeRaw(w, status, string(encoded))
}

// writeRaw sends an already-encoded JSON body, which keeps field order fixed.
func writeRaw(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, body)
}
