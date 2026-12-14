package output

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
)

const deviceRetryInterval = 10 * time.Millisecond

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
	return nil
}
