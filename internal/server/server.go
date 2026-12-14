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

const (
	statusCheckTimeout = 3 * time.Second
	// writeGracePeriod is how long the handler keeps waiting for Write after
	// the deadline before it reports a timeout.
	writeGracePeriod = 250 * time.Millisecond
)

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
	relay.logger.Printf("%s %q %d %d %dms", r.Method, r.URL.Path, recorder.status, recorder.bytes, time.Since(started).Milliseconds())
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

	// The lock wait follows the request, so a client that goes away stops
	// waiting. The write itself ignores client cancellation and stops only at
	// the deadline, so a disconnect cannot cut a receipt off mid-command.
	deadline := time.Now().Add(relay.timeout)
	lockCtx, cancelLock := context.WithDeadline(r.Context(), deadline)
	defer cancelLock()

	select {
	case relay.printLock <- struct{}{}:
	case <-lockCtx.Done():
		if errors.Is(lockCtx.Err(), context.Canceled) {
			relay.logger.Printf("client disconnected while waiting for the printer lock")
		} else {
			relay.logger.Printf("print waited for the printer lock until the deadline")
		}
		writeJSON(recorder, http.StatusGatewayTimeout, map[string]any{"error": "printer did not respond"})
		return
	}

	writeCtx, cancelWrite := context.WithDeadline(context.WithoutCancel(r.Context()), deadline)

	// The goroutine owns the lock until Write returns, even after the handler
	// gives up, so a stuck write cannot interleave with a later job.
	result := make(chan error, 1)
	go func() {
		defer cancelWrite()
		err := relay.out.Write(writeCtx, data)
		<-relay.printLock
		result <- err
	}()

	select {
	case err := <-result:
		relay.reportPrint(recorder, r, err, len(data))
	case <-writeCtx.Done():
		// Write can finish just after the deadline, for example while the
		// device drains. Report the real outcome when it arrives within the
		// grace period, so a completed print does not look failed and get
		// sent again.
		grace := time.NewTimer(writeGracePeriod)
		defer grace.Stop()
		select {
		case err := <-result:
			relay.reportPrint(recorder, r, err, len(data))
		case <-grace.C:
			relay.logger.Printf("print write passed the deadline: %v", writeCtx.Err())
			writeJSON(recorder, http.StatusGatewayTimeout, map[string]any{"error": "printer did not respond"})
		}
	}
}

// reportPrint writes the response for a finished Write.
func (relay *relay) reportPrint(recorder *statusRecorder, r *http.Request, err error, size int) {
	if r.Context().Err() != nil {
		relay.logger.Printf("client disconnected before the print finished; the print ran to completion")
	}
	if err != nil {
		relay.writePrintError(recorder, err)
		return
	}
	writeRaw(recorder, http.StatusOK, fmt.Sprintf(`{"ok":true,"bytes":%d}`, size))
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
	// Check opens the printer, and the device allows one open at a time, so
	// Check holds the print lock. When a print holds it, skip the check rather
	// than wait or disturb the printer: a printer that is printing is reachable.
	select {
	case relay.printLock <- struct{}{}:
		ctx, cancel := context.WithTimeout(r.Context(), statusCheckTimeout)
		err := relay.out.Check(ctx)
		cancel()
		<-relay.printLock
		if err != nil {
			reachable = false
			relay.logger.Printf("status check failed: %v", err)
			if errors.Is(err, syscall.EBUSY) {
				relay.logger.Printf("warning: another program holds the printer")
			}
		}
	default:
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
