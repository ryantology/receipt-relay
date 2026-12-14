package output

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func newFIFO(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	return path
}

func TestDeviceWritesAllBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 3000)
	for i := range data {
		data[i] = byte(i)
	}
	if err := NewDevice(path).Write(context.Background(), data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(data) {
		t.Fatalf("file content differs: got %d bytes", len(got))
	}
}

func TestDeviceMissingIsUnreachable(t *testing.T) {
	out := NewDevice(filepath.Join(t.TempDir(), "missing"))
	if err := out.Write(context.Background(), []byte("x")); !errors.Is(err, ErrUnreachable) || !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("Write: got %v", err)
	}
	if err := out.Check(context.Background()); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Check: got %v", err)
	}
}

func TestDeviceFIFOWithoutReaderIsUnreachable(t *testing.T) {
	out := NewDevice(newFIFO(t))
	if err := out.Check(context.Background()); !errors.Is(err, ErrUnreachable) || !errors.Is(err, syscall.ENXIO) {
		t.Fatalf("Check: got %v", err)
	}
	if err := out.Write(context.Background(), []byte("x")); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Write: got %v", err)
	}
}

func TestDeviceFullFIFOTimesOut(t *testing.T) {
	path := newFIFO(t)
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = NewDevice(path).Write(ctx, make([]byte, 1<<20))
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %v, want under 1s", elapsed)
	}
}

func TestDeviceWriteToVanishedReader(t *testing.T) {
	signal.Ignore(syscall.SIGPIPE)
	path := newFIFO(t)
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buffer := make([]byte, 10)
		for {
			count, err := reader.Read(buffer)
			if count > 0 {
				break
			}
			if err != nil && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, io.EOF) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		reader.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = NewDevice(path).Write(ctx, make([]byte, 1<<20))
	if !errors.Is(err, ErrUnreachable) || !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("got %v, want ErrUnreachable wrapping EPIPE", err)
	}
}

func TestDeviceCheckDoesNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewDevice(path).Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if info, _ := os.Stat(path); info.Size() != 0 {
		t.Fatalf("file has %d bytes, want 0", info.Size())
	}
}

func TestDeviceWaitsForFullBufferToDrain(t *testing.T) {
	path := newFIFO(t)
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	started := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(started)
		buffer := make([]byte, 1<<16)
		for {
			if count, _ := reader.Read(buffer); count > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// Exactly one pipe buffer: the write is accepted whole, but the FIFO stays
	// full (not writable) until the reader drains it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := NewDevice(path).Write(ctx, make([]byte, 1<<16)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case <-started:
	default:
		t.Fatal("Write returned before the reader drained the buffer")
	}
}
