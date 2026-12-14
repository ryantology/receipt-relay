package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryantology/receipt-relay/internal/config"
	"github.com/ryantology/receipt-relay/internal/output"
)

const testToken = "test-token-0123456789abcdef0123456789"

// fakeOutput records writes and can fail, delay, or block on demand.
type fakeOutput struct {
	mu         sync.Mutex
	writes     [][]byte
	writeErr   error
	checkErr   error
	checkCalls int
	inWrite    int32
	overlapped int32
	started    chan struct{} // receives once per Write start when non-nil
	release    chan struct{} // Write blocks until closed when non-nil
	delay      time.Duration
}

func (f *fakeOutput) Write(ctx context.Context, data []byte) error {
	if atomic.AddInt32(&f.inWrite, 1) > 1 {
		atomic.StoreInt32(&f.overlapped, 1)
	}
	defer atomic.AddInt32(&f.inWrite, -1)
	f.mu.Lock()
	f.writes = append(f.writes, append([]byte(nil), data...))
	f.mu.Unlock()
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.release != nil {
		<-f.release
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return f.writeErr
}

func (f *fakeOutput) Check(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkCalls++
	return f.checkErr
}

func (f *fakeOutput) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func newTestServer(t *testing.T, out output.Output, maxBytes int64, timeout time.Duration, logBuffer *bytes.Buffer) *httptest.Server {
	t.Helper()
	cfg := config.Config{Token: testToken, MaxBytes: maxBytes, WriteTimeout: timeout}
	var sink io.Writer = io.Discard
	if logBuffer != nil {
		sink = logBuffer
	}
	server := httptest.NewServer(New(cfg, out, "1.2.3", log.New(sink, "", 0)))
	t.Cleanup(server.Close)
	return server
}

func do(t *testing.T, method, url, authorization string, body []byte) (int, map[string]any) {
	t.Helper()
	request, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("body %q is not JSON: %v", raw, err)
	}
	return response.StatusCode, decoded
}

func bearer() string { return "Bearer " + testToken }

func TestPrintWritesBodyAndReturnsByteCount(t *testing.T) {
	out := &fakeOutput{}
	server := newTestServer(t, out, 1024, time.Second, nil)

	status, body := do(t, "POST", server.URL+"/print", bearer(), []byte("hello"))
	if status != 200 || body["ok"] != true || body["bytes"] != float64(5) {
		t.Fatalf("got %d %v", status, body)
	}
	if len(out.writes) != 1 || string(out.writes[0]) != "hello" {
		t.Fatalf("writes = %q", out.writes)
	}
}

func TestSuccessBodiesAreExact(t *testing.T) {
	server := newTestServer(t, &fakeOutput{}, 1024, time.Second, nil)
	for _, tc := range []struct{ method, path, want string }{
		{"POST", "/print", `{"ok":true,"bytes":5}`},
		{"GET", "/status", `{"ok":true,"printer_reachable":true,"version":"1.2.3"}`},
	} {
		request, _ := http.NewRequest(tc.method, server.URL+tc.path, strings.NewReader("hello"))
		request.Header.Set("Authorization", bearer())
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if string(raw) != tc.want {
			t.Errorf("%s: body = %q, want %q", tc.path, raw, tc.want)
		}
	}
}

func TestPrintRequiresToken(t *testing.T) {
	out := &fakeOutput{}
	server := newTestServer(t, out, 1024, time.Second, nil)

	for _, header := range []string{"", "Bearer wrong", "Basic " + testToken, testToken} {
		status, body := do(t, "POST", server.URL+"/print", header, []byte("hello"))
		if status != 401 || body["error"] != "unauthorized" {
			t.Errorf("header %q: got %d %v", header, status, body)
		}
	}
	if out.writeCount() != 0 {
		t.Fatal("output received data without auth")
	}
}

func TestBearerSchemeCaseInsensitive(t *testing.T) {
	server := newTestServer(t, &fakeOutput{}, 1024, time.Second, nil)
	status, _ := do(t, "POST", server.URL+"/print", "bearer "+testToken, []byte("x"))
	if status != 200 {
		t.Fatalf("status = %d", status)
	}
}

func TestPrintBodySizeLimit(t *testing.T) {
	out := &fakeOutput{}
	server := newTestServer(t, out, 16, time.Second, nil)

	status, _ := do(t, "POST", server.URL+"/print", bearer(), bytes.Repeat([]byte("a"), 16))
	if status != 200 {
		t.Fatalf("16 bytes: status = %d", status)
	}
	status, body := do(t, "POST", server.URL+"/print", bearer(), bytes.Repeat([]byte("a"), 17))
	if status != 413 || body["error"] != "request body too large" {
		t.Fatalf("17 bytes: got %d %v", status, body)
	}
	if out.writeCount() != 1 {
		t.Fatalf("writes = %d, want 1", out.writeCount())
	}
}

func TestPrintEmptyBodyIsBadRequest(t *testing.T) {
	out := &fakeOutput{}
	server := newTestServer(t, out, 1024, time.Second, nil)

	status, body := do(t, "POST", server.URL+"/print", bearer(), nil)
	if status != 400 || body["error"] != "empty body" {
		t.Fatalf("got %d %v", status, body)
	}
	if out.writeCount() != 0 {
		t.Fatal("output received data for empty body")
	}
}

func TestPrintErrorMapping(t *testing.T) {
	cases := []struct {
		err    error
		status int
		text   string
	}{
		{fmt.Errorf("open: %w", output.ErrUnreachable), 502, "printer unreachable"},
		{fmt.Errorf("write: %w", output.ErrTimeout), 504, "printer did not respond"},
		{errors.New("something else"), 502, "printer unreachable"},
	}
	for _, tc := range cases {
		server := newTestServer(t, &fakeOutput{writeErr: tc.err}, 1024, time.Second, nil)
		status, body := do(t, "POST", server.URL+"/print", bearer(), []byte("x"))
		if status != tc.status || body["error"] != tc.text {
			t.Errorf("%v: got %d %v", tc.err, status, body)
		}
	}
}

func TestStuckWriteHoldsLockAndLaterJobsTimeOut(t *testing.T) {
	out := &fakeOutput{started: make(chan struct{}, 10), release: make(chan struct{})}
	server := newTestServer(t, out, 1024, 100*time.Millisecond, nil)

	status, body := do(t, "POST", server.URL+"/print", bearer(), []byte("one"))
	if status != 504 || body["error"] != "printer did not respond" {
		t.Fatalf("first: got %d %v", status, body)
	}
	status, _ = do(t, "POST", server.URL+"/print", bearer(), []byte("two"))
	if status != 504 {
		t.Fatalf("second: status = %d", status)
	}
	if out.writeCount() != 1 {
		t.Fatalf("writes = %d, want 1", out.writeCount())
	}

	close(out.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _ = do(t, "POST", server.URL+"/print", bearer(), []byte("three"))
		if status == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("third: status = %d", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConcurrentPrintsDoNotOverlap(t *testing.T) {
	out := &fakeOutput{delay: 5 * time.Millisecond}
	server := newTestServer(t, out, 1024, 10*time.Second, nil)

	var wg sync.WaitGroup
	statuses := make([]int, 10)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], _ = do(t, "POST", server.URL+"/print", bearer(), []byte("job"))
		}()
	}
	wg.Wait()
	for i, status := range statuses {
		if status != 200 {
			t.Errorf("request %d: status = %d", i, status)
		}
	}
	if atomic.LoadInt32(&out.overlapped) != 0 {
		t.Fatal("Write calls overlapped")
	}
	if out.writeCount() != 10 {
		t.Fatalf("writes = %d", out.writeCount())
	}
}

func TestStatus(t *testing.T) {
	out := &fakeOutput{}
	server := newTestServer(t, out, 1024, time.Second, nil)

	status, body := do(t, "GET", server.URL+"/status", bearer(), nil)
	if status != 200 || body["ok"] != true || body["printer_reachable"] != true || body["version"] != "1.2.3" {
		t.Fatalf("got %d %v", status, body)
	}

	out.mu.Lock()
	out.checkErr = fmt.Errorf("dial: %w", output.ErrUnreachable)
	out.mu.Unlock()
	status, body = do(t, "GET", server.URL+"/status", bearer(), nil)
	if status != 200 || body["printer_reachable"] != false {
		t.Fatalf("unreachable: got %d %v", status, body)
	}

	status, body = do(t, "GET", server.URL+"/status", "", nil)
	if status != 401 || body["error"] != "unauthorized" {
		t.Fatalf("no token: got %d %v", status, body)
	}
}

func TestStatusDuringPrintReportsReachable(t *testing.T) {
	out := &fakeOutput{
		started:  make(chan struct{}, 1),
		release:  make(chan struct{}),
		checkErr: output.ErrUnreachable,
	}
	server := newTestServer(t, out, 1024, 10*time.Second, nil)

	done := make(chan int, 1)
	go func() {
		status, _ := do(t, "POST", server.URL+"/print", bearer(), []byte("job"))
		done <- status
	}()
	<-out.started

	status, body := do(t, "GET", server.URL+"/status", bearer(), nil)
	if status != 200 || body["printer_reachable"] != true {
		t.Fatalf("got %d %v", status, body)
	}
	out.mu.Lock()
	calls := out.checkCalls
	out.mu.Unlock()
	if calls != 0 {
		t.Fatalf("Check called %d times during print", calls)
	}
	close(out.release)
	if got := <-done; got != 200 {
		t.Fatalf("print status = %d", got)
	}
}

func TestRoutingErrors(t *testing.T) {
	server := newTestServer(t, &fakeOutput{}, 1024, time.Second, nil)

	cases := []struct {
		method, path string
		status       int
		text         string
	}{
		{"GET", "/print", 405, "method not allowed"},
		{"POST", "/status", 405, "method not allowed"},
		{"GET", "/", 404, "not found"},
		{"POST", "/print/extra", 404, "not found"},
	}
	for _, tc := range cases {
		status, body := do(t, tc.method, server.URL+tc.path, bearer(), nil)
		if status != tc.status || body["error"] != tc.text {
			t.Errorf("%s %s: got %d %v", tc.method, tc.path, status, body)
		}
	}
}

func TestLogsNeverContainSecrets(t *testing.T) {
	var logBuffer bytes.Buffer
	server := newTestServer(t, &fakeOutput{}, 1024, time.Second, &logBuffer)

	do(t, "POST", server.URL+"/print", bearer(), []byte("SECRET-RECEIPT-BYTES"))
	do(t, "POST", server.URL+"/print", "Bearer "+testToken+"x", []byte("SECRET-RECEIPT-BYTES"))

	logged := logBuffer.String()
	if logged == "" {
		t.Fatal("expected log output")
	}
	if strings.Contains(logged, testToken) || strings.Contains(logged, "SECRET-RECEIPT-BYTES") {
		t.Fatalf("log leaks secrets: %q", logged)
	}
}
