package output

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestTCPWritesAllBytes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan []byte, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			received <- nil
			return
		}
		defer connection.Close()
		content, _ := io.ReadAll(connection)
		received <- content
	}()

	data := bytes.Repeat([]byte("receipt"), 5000)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := NewTCP(listener.Addr().String(), time.Second).Write(ctx, data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := <-received; !bytes.Equal(got, data) {
		t.Fatalf("received %d bytes, want %d", len(got), len(data))
	}
}

func TestTCPRefusedIsUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()

	out := NewTCP(address, time.Second)
	if err := out.Write(context.Background(), []byte("x")); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Write: got %v", err)
	}
	if err := out.Check(context.Background()); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Check: got %v", err)
	}
}

func TestTCPStalledReaderTimesOut(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			accepted <- connection
		}
	}()
	defer func() {
		select {
		case connection := <-accepted:
			connection.Close()
		default:
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = NewTCP(listener.Addr().String(), time.Second).Write(ctx, make([]byte, 32<<20))
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v, want ErrTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}
