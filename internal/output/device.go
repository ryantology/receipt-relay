package output

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

const (
	deviceRetryInterval = 10 * time.Millisecond
	drainPollInterval   = 20 * time.Millisecond
)

var bitsPerWord = int(unsafe.Sizeof(syscall.FdSet{}.Bits[0])) * 8

type device struct {
	path string
}

// NewDevice returns an Output that writes to the device file at path.
func NewDevice(path string) Output {
	return &device{path: path}
}

func (d *device) open() (int, error) {
	for {
		fileDescriptor, err := syscall.Open(d.path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return -1, fmt.Errorf("open %s: %w: %w", d.path, ErrUnreachable, err)
		}
		return fileDescriptor, nil
	}
}

func (d *device) Check(ctx context.Context) error {
	fileDescriptor, err := d.open()
	if err != nil {
		return err
	}
	_ = syscall.Close(fileDescriptor)
	return nil
}

func (d *device) Write(ctx context.Context, data []byte) error {
	fileDescriptor, err := d.open()
	if err != nil {
		return err
	}
	defer syscall.Close(fileDescriptor)

	for len(data) > 0 {
		written, err := syscall.Write(fileDescriptor, data)
		if written > 0 {
			data = data[written:]
		}
		switch {
		case err == nil, errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN):
			select {
			case <-ctx.Done():
				return fmt.Errorf("write %s: %w: %w", d.path, ErrTimeout, ctx.Err())
			case <-time.After(deviceRetryInterval):
			}
		default:
			return fmt.Errorf("write %s: %w: %w", d.path, ErrUnreachable, err)
		}
	}
	return d.waitUntilDrained(ctx, fileDescriptor)
}

// waitUntilDrained blocks until the descriptor reports writable. The usblp
// driver completes nonblocking writes asynchronously and cancels in-flight
// transfers on close, so closing earlier could truncate the end of a receipt.
func (d *device) waitUntilDrained(ctx context.Context, fileDescriptor int) error {
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("drain %s: %w: %w", d.path, ErrTimeout, ctx.Err())
		}
		var writable syscall.FdSet
		writable.Bits[fileDescriptor/bitsPerWord] |= 1 << (uint(fileDescriptor % bitsPerWord))
		timeout := syscall.NsecToTimeval(int64(drainPollInterval))
		ready, err := syscall.Select(fileDescriptor+1, nil, &writable, nil, &timeout)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil:
			return fmt.Errorf("drain %s: %w: %w", d.path, ErrUnreachable, err)
		case ready > 0:
			return nil
		}
	}
}
