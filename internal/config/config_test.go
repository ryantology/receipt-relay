package config

import (
	"strings"
	"testing"
	"time"
)

const validToken = "abcdefghijklmnopqrstuvwxyz012345"

func envFrom(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestDefaults(t *testing.T) {
	loaded, err := Load(envFrom(map[string]string{
		"RELAY_TOKEN":  validToken,
		"RELAY_OUTPUT": "/dev/receipt-printer",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if loaded.Listen != "127.0.0.1:8631" {
		t.Errorf("Listen = %q", loaded.Listen)
	}
	if loaded.MaxBytes != 1048576 {
		t.Errorf("MaxBytes = %d", loaded.MaxBytes)
	}
	if loaded.WriteTimeout != 10*time.Second {
		t.Errorf("WriteTimeout = %v", loaded.WriteTimeout)
	}
	if loaded.OutputKind != OutputDevice {
		t.Errorf("OutputKind = %v", loaded.OutputKind)
	}
	if loaded.OutputTarget != "/dev/receipt-printer" {
		t.Errorf("OutputTarget = %q", loaded.OutputTarget)
	}
}

func TestTCPOutput(t *testing.T) {
	loaded, err := Load(envFrom(map[string]string{
		"RELAY_TOKEN":  validToken,
		"RELAY_OUTPUT": "tcp://127.0.0.1:9100",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if loaded.OutputKind != OutputTCP {
		t.Errorf("OutputKind = %v", loaded.OutputKind)
	}
	if loaded.OutputTarget != "127.0.0.1:9100" {
		t.Errorf("OutputTarget = %q", loaded.OutputTarget)
	}
}

func TestTokenIsTrimmed(t *testing.T) {
	loaded, err := Load(envFrom(map[string]string{
		"RELAY_TOKEN":  "  " + validToken + "\n",
		"RELAY_OUTPUT": "/dev/receipt-printer",
	}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if loaded.Token != validToken {
		t.Errorf("Token = %q", loaded.Token)
	}
}

func TestRejects(t *testing.T) {
	base := func(overrides map[string]string) map[string]string {
		values := map[string]string{
			"RELAY_TOKEN":  validToken,
			"RELAY_OUTPUT": "/dev/receipt-printer",
		}
		for name, value := range overrides {
			if value == "<unset>" {
				delete(values, name)
			} else {
				values[name] = value
			}
		}
		return values
	}

	cases := []struct {
		name      string
		overrides map[string]string
		variable  string
	}{
		{"missing token", map[string]string{"RELAY_TOKEN": "<unset>"}, "RELAY_TOKEN"},
		{"short token", map[string]string{"RELAY_TOKEN": validToken[:31]}, "RELAY_TOKEN"},
		{"missing output", map[string]string{"RELAY_OUTPUT": "<unset>"}, "RELAY_OUTPUT"},
		{"bare output", map[string]string{"RELAY_OUTPUT": "printer"}, "RELAY_OUTPUT"},
		{"tcp without host", map[string]string{"RELAY_OUTPUT": "tcp://nohost"}, "RELAY_OUTPUT"},
		{"zero max bytes", map[string]string{"RELAY_MAX_BYTES": "0"}, "RELAY_MAX_BYTES"},
		{"non-numeric max bytes", map[string]string{"RELAY_MAX_BYTES": "abc"}, "RELAY_MAX_BYTES"},
		{"zero timeout", map[string]string{"RELAY_WRITE_TIMEOUT": "0s"}, "RELAY_WRITE_TIMEOUT"},
		{"unparsable timeout", map[string]string{"RELAY_WRITE_TIMEOUT": "ten"}, "RELAY_WRITE_TIMEOUT"},
		{"bad listen", map[string]string{"RELAY_LISTEN": "nonsense"}, "RELAY_LISTEN"},
		{"tcp non-numeric port", map[string]string{"RELAY_OUTPUT": "tcp://printer:abc"}, "RELAY_OUTPUT"},
		{"tcp port out of range", map[string]string{"RELAY_OUTPUT": "tcp://printer:70000"}, "RELAY_OUTPUT"},
		{"tcp port zero", map[string]string{"RELAY_OUTPUT": "tcp://printer:0"}, "RELAY_OUTPUT"},
		{"listen non-numeric port", map[string]string{"RELAY_LISTEN": "127.0.0.1:abc"}, "RELAY_LISTEN"},
		{"listen port out of range", map[string]string{"RELAY_LISTEN": "127.0.0.1:65536"}, "RELAY_LISTEN"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Load(envFrom(base(testCase.overrides)))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), testCase.variable) {
				t.Errorf("error %q does not mention %s", err, testCase.variable)
			}
		})
	}
}

func TestListenIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8631": true,
		"[::1]:8631":     true,
		"0.0.0.0:8631":   false,
		":8631":          false,
	}
	for listen, want := range cases {
		if got := (Config{Listen: listen}).ListenIsLoopback(); got != want {
			t.Errorf("ListenIsLoopback(%q) = %v, want %v", listen, got, want)
		}
	}
}
