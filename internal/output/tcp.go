package output

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"
)

type tcp struct {
	address           string
	statusDialTimeout time.Duration
}

// NewTCP returns an Output that writes to a raw TCP printer socket at address
// (host:port). Check dials with statusDialTimeout.
func NewTCP(address string, statusDialTimeout time.Duration) Output {
	return &tcp{address: address, statusDialTimeout: statusDialTimeout}
}

func (t *tcp) Check(ctx context.Context) error {
	dialer := net.Dialer{Timeout: t.statusDialTimeout}
	connection, err := dialer.DialContext(ctx, "tcp", t.address)
	if err != nil {
		return fmt.Errorf("dial %s: %w: %w", t.address, ErrUnreachable, err)
	}
	_ = connection.Close()
	return nil
}

func (t *tcp) Write(ctx context.Context, data []byte) error {
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "tcp", t.address)
	if err != nil {
		if isTimeout(ctx, err) {
			return fmt.Errorf("dial %s: %w: %w", t.address, ErrTimeout, err)
		}
		return fmt.Errorf("dial %s: %w: %w", t.address, ErrUnreachable, err)
	}
	succeeded := false
	defer func() {
		// On failure, reset the connection so the kernel discards unsent bytes
		// instead of printing an abandoned job after the caller releases its lock.
		if tcpConnection, ok := connection.(*net.TCPConn); ok && !succeeded {
			_ = tcpConnection.SetLinger(0)
		}
		_ = connection.Close()
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetWriteDeadline(deadline)
	}
	// Cancellation without a deadline also interrupts a blocked write.
	stop := context.AfterFunc(ctx, func() { _ = connection.SetWriteDeadline(time.Now()) })
	defer stop()

	if _, err := connection.Write(data); err != nil {
		if isTimeout(ctx, err) {
			return fmt.Errorf("write %s: %w: %w", t.address, ErrTimeout, err)
		}
		return fmt.Errorf("write %s: %w: %w", t.address, ErrUnreachable, err)
	}
	succeeded = true
	return nil
}

func isTimeout(ctx context.Context, err error) bool {
	var netErr net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		ctx.Err() != nil
}
