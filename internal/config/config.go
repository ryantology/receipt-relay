// Package config loads and validates the relay's environment configuration.
package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListen       = "127.0.0.1:8631"
	defaultMaxBytes     = int64(1048576)
	defaultWriteTimeout = 10 * time.Second
	minimumTokenLength  = 32
	tcpPrefix           = "tcp://"
)

// OutputKind identifies where the relay sends print bytes.
type OutputKind int

const (
	// OutputDevice writes to a device file such as /dev/receipt-printer.
	OutputDevice OutputKind = iota
	// OutputTCP writes to a raw TCP printer socket.
	OutputTCP
)

// Config holds the validated relay settings.
type Config struct {
	// Token is the shared bearer token, with surrounding whitespace removed.
	Token string
	// OutputKind says whether OutputTarget is a device path or a TCP address.
	OutputKind OutputKind
	// OutputTarget is the device path, or host:port without the tcp:// prefix.
	OutputTarget string
	// Listen is the host:port the HTTP server binds to.
	Listen string
	// MaxBytes is the largest accepted request body, in bytes.
	MaxBytes int64
	// WriteTimeout bounds each write to the printer.
	WriteTimeout time.Duration
}

// Load reads configuration through getenv and validates it. Every error names
// the environment variable that caused it.
func Load(getenv func(string) string) (Config, error) {
	loaded := Config{
		Listen:       defaultListen,
		MaxBytes:     defaultMaxBytes,
		WriteTimeout: defaultWriteTimeout,
	}

	loaded.Token = strings.TrimSpace(getenv("RELAY_TOKEN"))
	if loaded.Token == "" {
		return Config{}, errors.New("RELAY_TOKEN is required")
	}
	if len(loaded.Token) < minimumTokenLength {
		return Config{}, fmt.Errorf("RELAY_TOKEN must be at least %d characters", minimumTokenLength)
	}

	output := strings.TrimSpace(getenv("RELAY_OUTPUT"))
	switch {
	case output == "":
		return Config{}, errors.New("RELAY_OUTPUT is required")
	case strings.HasPrefix(output, tcpPrefix):
		target := strings.TrimPrefix(output, tcpPrefix)
		if err := validateHostPort(target, true); err != nil {
			return Config{}, fmt.Errorf("RELAY_OUTPUT must be tcp://host:port: %w", err)
		}
		loaded.OutputKind = OutputTCP
		loaded.OutputTarget = target
	case strings.HasPrefix(output, "/"):
		loaded.OutputKind = OutputDevice
		loaded.OutputTarget = output
	default:
		return Config{}, errors.New("RELAY_OUTPUT must be an absolute device path or tcp://host:port")
	}

	if listen := strings.TrimSpace(getenv("RELAY_LISTEN")); listen != "" {
		if err := validateHostPort(listen, false); err != nil {
			return Config{}, fmt.Errorf("RELAY_LISTEN must be host:port: %w", err)
		}
		loaded.Listen = listen
	}

	if raw := strings.TrimSpace(getenv("RELAY_MAX_BYTES")); raw != "" {
		maxBytes, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || maxBytes <= 0 {
			return Config{}, errors.New("RELAY_MAX_BYTES must be a positive integer")
		}
		loaded.MaxBytes = maxBytes
	}

	if raw := strings.TrimSpace(getenv("RELAY_WRITE_TIMEOUT")); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			return Config{}, errors.New("RELAY_WRITE_TIMEOUT must be a positive duration such as 10s")
		}
		loaded.WriteTimeout = timeout
	}

	return loaded, nil
}

// ListenIsLoopback reports whether Listen binds only to a loopback address.
// An empty host, which binds every interface, is not loopback.
func (c Config) ListenIsLoopback() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// validateHostPort checks that value is host:port with a numeric port. When
// requireHost is true, the host part must not be empty and the port must be
// 1 through 65535. Otherwise port 0 is also allowed, which asks the system to
// pick a free port.
func validateHostPort(value string, requireHost bool) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return err
	}
	if requireHost && host == "" {
		return errors.New("host is empty")
	}
	if port == "" {
		return errors.New("port is empty")
	}
	number, err := strconv.Atoi(port)
	lowest := 1
	if !requireHost {
		lowest = 0
	}
	if err != nil || number < lowest || number > 65535 {
		return fmt.Errorf("port %q must be a number from %d through 65535", port, lowest)
	}
	return nil
}
