// Package output sends print bytes to a USB device file or a raw TCP printer.
package output

import (
	"context"
	"errors"
	"time"

	"github.com/ryantology/receipt-relay/internal/config"
)

// ErrUnreachable means the printer could not be opened, dialed, or written to.
var ErrUnreachable = errors.New("printer unreachable")

// ErrTimeout means the printer accepted the connection but did not take the
// data before the deadline.
var ErrTimeout = errors.New("printer did not respond")

const statusDialTimeout = 2 * time.Second

// Output is a destination for ESC/POS bytes.
type Output interface {
	// Write sends all of data. It does not return while the underlying write
	// can still touch the device or socket, so callers can hold a print lock
	// until it returns. Errors wrap ErrUnreachable or ErrTimeout, and also the
	// underlying cause.
	Write(ctx context.Context, data []byte) error
	// Check reports whether the printer can be reached, without sending data.
	// Errors wrap ErrUnreachable.
	Check(ctx context.Context) error
}

// New returns the Output that matches cfg.
func New(cfg config.Config) Output {
	if cfg.OutputKind == config.OutputTCP {
		return NewTCP(cfg.OutputTarget, statusDialTimeout)
	}
	return NewDevice(cfg.OutputTarget)
}
