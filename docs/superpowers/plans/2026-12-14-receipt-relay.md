# receipt-relay implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build receipt-relay version 0.1.0: a Go HTTP service that writes authenticated ESC/POS bytes to a USB or TCP printer, plus its systemd unit, one-line install script (including `--setup`), release workflow, and README.

**Architecture:** One `main` package wires three internal packages: `config` (environment variables), `output` (USB device and TCP writers with deadlines and reachability checks), and `server` (HTTP handlers, auth, print lock, logging). Packaging lives beside the code: `install.sh` at the root, the unit in `packaging/`, and a release script that GitHub Actions runs on version tags.

**Tech Stack:** Go 1.27, standard library only. POSIX `sh` for the install script, checked with ShellCheck. GitHub Actions.

**Spec:** `docs/superpowers/specs/2026-12-14-receipt-relay-design.md`

## Global Constraints

- Go standard library only. No third-party modules. Module path `github.com/ryantology/receipt-relay`, `go 1.27` in `go.mod`.
- Go is not installed on the development machine. Run every Go command in Docker from the repository root:
  `docker run --rm -v "$PWD":/src -w /src -v receipt-relay-gomod:/go/pkg/mod -v receipt-relay-gocache:/root/.cache/go-build golang:1.27 go <args>`
  This plan writes that as `$GO <args>`. Tests run on Linux inside the container, which the device tests need.
- Run `$GO vet ./...` and `gofmt -l .` (via `$GO fmt ./...`) before each commit; both must be clean.
- Public repository: no personal names, email addresses, domains, IP addresses, or tokens in any file. Examples use `example.com`, `app.example.com`, and placeholder tokens.
- Writing style for README, comments, and messages: Google developer documentation style, second person, active voice, sentence-case headings, no em dashes.
- Defaults, exactly: listen `127.0.0.1:8631`, max body `1048576` bytes, write timeout `10s`, TCP status dial timeout `2s`, minimum token length `32`.
- HTTP contract, exactly as the spec's "HTTP contract" section: `401`, `400` (empty body), `413`, `502`, `504`, `200 {"ok":true,"bytes":n}`, status `200 {"ok":true,"printer_reachable":bool,"version":"x.y.z"}`, `404`, `405`. All responses JSON; errors `{"error":"..."}`.
- Never log the token, the `Authorization` header, or body contents.
- Work on branch `feature/initial-relay`, never `main`. Commit messages are short and plain, with no co-author or tool attribution lines. Push and open a PR at the end.

## Review Focus

1. A printer unplugged or powered off mid-job: the request ends with `502` or `504` within the timeout and the relay keeps serving. Pinned in Task 2 (`TestDeviceWriteToVanishedReader`) and Task 3 (`TestStuckWriteHoldsLockAndLaterJobsTimeOut`).
2. A body of exactly `RELAY_MAX_BYTES` prints; one byte more is `413` without writing anything. Pinned in Task 3 (`TestPrintBodySizeLimit`).
3. A token pasted into the env file with a trailing newline or spaces still works, and a `bearer` scheme in lowercase is accepted. Pinned in Task 1 (`TestTokenIsTrimmed`) and Task 3 (`TestBearerSchemeCaseInsensitive`).
4. Re-running the installer never replaces an existing token unless `--setup` is given, and `--setup` keeps the other settings. Pinned in Task 5 (`test_rerun_keeps_token`, `test_setup_replaces_only_token`).
5. A setup link that is used, expired, or served over `http://` stops the install before any file changes. Pinned in Task 5 (`test_setup_rejects_http`, `test_setup_failure_changes_nothing`).

---

### Task 1: Module scaffold and configuration

**Files:**
- Create: `go.mod`, `internal/config/config.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `type OutputKind int` with constants `OutputDevice`, `OutputTCP`.
  - `type Config struct { Token string; OutputKind OutputKind; OutputTarget string; Listen string; MaxBytes int64; WriteTimeout time.Duration }`. `OutputTarget` is the device path, or `host:port` without the `tcp://` prefix.
  - `func Load(getenv func(string) string) (Config, error)`
  - `func (c Config) ListenIsLoopback() bool`

- [ ] **Step 1: Write failing tests** in `internal/config/config_test.go`, using a map-backed `getenv`:
  - `TestDefaults`: token of 32 chars and `RELAY_OUTPUT=/dev/receipt-printer` gives `Listen == "127.0.0.1:8631"`, `MaxBytes == 1048576`, `WriteTimeout == 10*time.Second`, `OutputKind == OutputDevice`, `OutputTarget == "/dev/receipt-printer"`.
  - `TestTCPOutput`: `tcp://127.0.0.1:9100` gives `OutputTCP` and `OutputTarget == "127.0.0.1:9100"`.
  - `TestTokenIsTrimmed`: `"  " + 32 chars + "\n"` loads with the 32 chars.
  - `TestRejects`: table of invalid inputs, each returning an error whose message contains the variable name: missing `RELAY_TOKEN`; 31-char token; missing `RELAY_OUTPUT`; `RELAY_OUTPUT=printer` (neither `/` nor `tcp://`); `tcp://nohost`; `RELAY_MAX_BYTES=0`; `RELAY_MAX_BYTES=abc`; `RELAY_WRITE_TIMEOUT=0s`; `RELAY_WRITE_TIMEOUT=ten`; `RELAY_LISTEN=nonsense`.
  - `TestListenIsLoopback`: `127.0.0.1:8631` and `[::1]:8631` true; `0.0.0.0:8631` and `:8631` false.

- [ ] **Step 2: Run** `$GO test ./internal/config/` and confirm it fails to compile.

- [ ] **Step 3: Implement** `go.mod` and `internal/config/config.go`. Validate listen addresses with `net.SplitHostPort`; TCP targets with `net.SplitHostPort` requiring host and port. Durations with `time.ParseDuration`, must be positive.

- [ ] **Step 4: Run** `$GO test ./internal/config/` and `$GO vet ./...`; expect PASS.

- [ ] **Step 5: Commit** `Add configuration loading`.

### Task 2: Printer outputs

**Files:**
- Create: `internal/output/output.go`, `internal/output/device.go`, `internal/output/tcp.go`, `internal/output/device_test.go`, `internal/output/tcp_test.go`

**Interfaces:**
- Consumes: `config.Config`, `config.OutputDevice`, `config.OutputTCP`.
- Produces:
  - `type Output interface { Write(ctx context.Context, data []byte) error; Check(ctx context.Context) error }`
  - `var ErrUnreachable = errors.New("printer unreachable")`, `var ErrTimeout = errors.New("printer did not respond")`. Returned errors wrap one of these (`errors.Is` works), with the underlying cause in the message for logs.
  - `func New(cfg config.Config) Output`
  - `func NewDevice(path string) Output`, `func NewTCP(address string, statusDialTimeout time.Duration) Output`

Behavior:
- `Write` must not return before the underlying write has stopped touching the device or socket. The caller relies on this to hold the print lock until the write really ends (spec, "Stuck writes").
- Device `Write`: open with `O_WRONLY|O_NONBLOCK`. Open errors (`ENOENT`, `EACCES`, `ENXIO`, `ENODEV`, `EBUSY`) wrap `ErrUnreachable`. Write in a loop; on `EAGAIN` sleep briefly (10 ms) and retry until `ctx` is done, then wrap `ErrTimeout`. Other write errors (`EIO`, `ENODEV`) wrap `ErrUnreachable`.
- Device `Check`: open `O_WRONLY|O_NONBLOCK` and close immediately; never write. Errors map as above.
- TCP `Write`: dial with the context deadline; dial failure wraps `ErrUnreachable`, dial or write deadline exceeded wraps `ErrTimeout`. Set the connection deadline from `ctx`. Close after writing.
- TCP `Check`: dial with `statusDialTimeout` (2 s from `New`), close. Any failure wraps `ErrUnreachable`.

- [ ] **Step 1: Write failing device tests** (Linux-only behavior; tests run in the container):
  - `TestDeviceWritesAllBytes`: target is a regular temp file; 3000 bytes written; file content equals input.
  - `TestDeviceMissingIsUnreachable`: path in an empty temp dir; `Write` and `Check` both satisfy `errors.Is(err, ErrUnreachable)`.
  - `TestDeviceFIFOWithoutReaderIsUnreachable`: `syscall.Mkfifo`; no reader; `Check` and `Write` return `ErrUnreachable` (nonblocking open of a FIFO without a reader is `ENXIO`).
  - `TestDeviceFullFIFOTimesOut`: FIFO with a reader that opens it and never reads; `Write` of 1 MiB with a 200 ms context returns `ErrTimeout` in under 1 s.
  - `TestDeviceWriteToVanishedReader`: FIFO with a reader that reads 10 bytes then closes; `Write` of 1 MiB returns `ErrUnreachable` (`EPIPE`) rather than hanging. Ignore `SIGPIPE` in the test with `signal.Ignore(syscall.SIGPIPE)` if needed.
  - `TestDeviceCheckDoesNotWrite`: regular temp file; after `Check`, file is still empty.

- [ ] **Step 2: Write failing TCP tests:**
  - `TestTCPWritesAllBytes`: `net.Listen("tcp", "127.0.0.1:0")`, accept and read all; received bytes equal input.
  - `TestTCPRefusedIsUnreachable`: listen, take the address, close the listener; `Write` and `Check` return `ErrUnreachable`.
  - `TestTCPStalledReaderTimesOut`: accept but never read; write 32 MiB with a 300 ms context; returns `ErrTimeout`.

- [ ] **Step 3: Run** `$GO test ./internal/output/`; confirm failures.

- [ ] **Step 4: Implement** the package using the standard `syscall` package for open flags and errno checks (no `golang.org/x/sys`).

- [ ] **Step 5: Run** `$GO test -race ./internal/output/` and `$GO vet ./...`; expect PASS.

- [ ] **Step 6: Commit** `Add USB device and TCP printer outputs`.

### Task 3: HTTP server

**Files:**
- Create: `internal/server/server.go`, `internal/server/server_test.go`

**Interfaces:**
- Consumes: `output.Output`, `output.ErrUnreachable`, `output.ErrTimeout`, `config.Config`.
- Produces: `func New(cfg config.Config, out output.Output, version string, logger *log.Logger) http.Handler`

Behavior beyond the spec's contract:
- Auth: parse `Authorization` as `<scheme> <token>`; scheme compared case-insensitively to `Bearer`. Compare `sha256(presented)` with `sha256(configured)` using `subtle.ConstantTimeCompare`. Auth runs before reading the body.
- Body: read with `http.MaxBytesReader(w, r.Body, cfg.MaxBytes)`; on `*http.MaxBytesError` respond `413`. Read the whole body before taking the print lock or touching the output.
- Print lock: a channel of capacity 1. Acquire with the request's deadline context (`context.WithTimeout(r.Context(), cfg.WriteTimeout)` created when the body is fully read). If the deadline passes while waiting, respond `504` without writing. After acquiring, run `out.Write` in a goroutine that releases the lock when `Write` returns. The handler waits for that goroutine or the deadline; on deadline it responds `504` and returns while the goroutine keeps the lock until the write truly ends.
- Error mapping: `ErrTimeout` -> `504 {"error":"printer did not respond"}`; `ErrUnreachable` -> `502 {"error":"printer unreachable"}`; any other error -> `502`. Log the wrapped cause.
- `/status`: `out.Check` with a 3 s context, without the print lock. If the lock is currently held by a print, report `printer_reachable: true` without calling `Check`. When `Check` fails with `EBUSY` in the cause, log a warning saying another program holds the printer.
- Routing: exact paths `/print` (POST only) and `/status` (GET only). Wrong method: `405 {"error":"method not allowed"}` with an `Allow` header. Other paths: `404 {"error":"not found"}`. Auth failure on known paths: `401 {"error":"unauthorized"}`.
- Logging: one line per request via `logger`: method, path, status, request body byte count (0 for status), duration in milliseconds. Never the header or body.

- [ ] **Step 1: Write failing tests** with `httptest` and a fake `Output` (records writes; configurable error, delay, and a channel to block `Write` until released):
  - `TestPrintWritesBodyAndReturnsByteCount`: `200`, JSON `{"ok":true,"bytes":5}`, fake received the 5 bytes.
  - `TestPrintRequiresToken`: missing header, wrong token, and `Basic` scheme all `401`; fake received nothing.
  - `TestBearerSchemeCaseInsensitive`: `bearer <token>` gives `200`.
  - `TestPrintBodySizeLimit`: with `MaxBytes` 16, a 16-byte body gives `200`; 17 bytes gives `413` and no write.
  - `TestPrintEmptyBodyIsBadRequest`: `400`, no write.
  - `TestPrintErrorMapping`: fake returns wrapped `ErrUnreachable` -> `502`; wrapped `ErrTimeout` -> `504`.
  - `TestStuckWriteHoldsLockAndLaterJobsTimeOut`: `WriteTimeout` 100 ms; fake `Write` blocks until released. First request gets `504`; a second request started after it also gets `504` and the fake saw only one `Write` call; after releasing, a third request gets `200`.
  - `TestConcurrentPrintsDoNotOverlap`: 10 parallel requests against a fake that fails the test if two `Write` calls overlap; all `200`.
  - `TestStatus`: `200` with `ok`, `printer_reachable` true when `Check` succeeds, false when it fails, and the `version` passed to `New`; requires the token (`401` otherwise).
  - `TestStatusDuringPrintReportsReachable`: while a `Write` is blocked, `/status` returns `printer_reachable: true` and the fake's `Check` was not called.
  - `TestRoutingErrors`: `GET /print` and `POST /status` -> `405`; `/` and `/print/extra` -> `404`; all bodies are JSON with `error`.
  - `TestLogsNeverContainSecrets`: run a successful print and a failed auth with a logger writing to a buffer; buffer contains neither the token nor the body bytes.

- [ ] **Step 2: Run** `$GO test ./internal/server/`; confirm failures.

- [ ] **Step 3: Implement** `internal/server/server.go`.

- [ ] **Step 4: Run** `$GO test -race ./...` and `$GO vet ./...`; expect PASS.

- [ ] **Step 5: Commit** `Add print and status HTTP server`.

### Task 4: Main program

**Files:**
- Create: `cmd/receipt-relay/main.go`, `cmd/receipt-relay/main_test.go`

**Interfaces:**
- Consumes: `config.Load`, `output.New`, `server.New`.
- Produces: `var version = "dev"`, overridden at build time with `-ldflags "-X main.version=<x.y.z>"`. The binary supports `receipt-relay --version` (prints the version and exits 0).

- [ ] **Step 1: Write failing test** `TestRunRejectsInvalidConfig`: factor startup into `func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int`; with no `RELAY_TOKEN` it returns `1` and stderr names `RELAY_TOKEN`. `TestRunVersion`: `run([]string{"receipt-relay","--version"}, ...)` returns `0` and prints the version.

- [ ] **Step 2: Run** the test and confirm it fails.

- [ ] **Step 3: Implement** `run`: load config; log the version, output target, and listen address at startup; if `!cfg.ListenIsLoopback()`, log a warning that the relay is reachable beyond this machine and is meant to sit behind `cloudflared`; build the server with `http.Server{ReadHeaderTimeout: 5s}`; shut down gracefully on `SIGINT`/`SIGTERM` (wait up to `WriteTimeout` for an in-flight print). `main` calls `os.Exit(run(os.Args, os.Getenv, os.Stdout, os.Stderr))`.

- [ ] **Step 4: Run** `$GO test ./...`, `$GO vet ./...`, and `$GO build ./cmd/receipt-relay`; expect PASS.

- [ ] **Step 5: Commit** `Add receipt-relay command`.

### Task 5: systemd unit and install script

**Files:**
- Create: `packaging/receipt-relay.service`, `install.sh`, `test/install_test.sh`, `test/fixtures/` (generated by the test, git-ignored if needed)

**Interfaces:**
- Consumes: release asset names from Task 6: `receipt-relay_<version>_linux_<arch>.tar.gz` (arch `arm64` or `amd64`) containing `receipt-relay`, `receipt-relay.service`, `README.md`, `LICENSE`; and `checksums.txt` in `sha256sum` format.
- Produces: `install.sh` options `--setup <url>`, `--uninstall`, `--purge` (with `--uninstall`). Environment: `RELAY_VERSION` (default latest), plus test-only path hooks `RELAY_PREFIX` (root directory prepended to every installed path, default empty) and `RELAY_RELEASE_BASE` (base URL for release downloads, default `https://github.com/ryantology/receipt-relay/releases`), and `RELAY_SKIP_SYSTEM=1` (skip `systemctl`, `useradd`, `udevadm`, `modprobe` calls). The hooks change locations only; none relaxes a check.

Unit file: `User=receipt-relay`, `Group=receipt-relay`, `SupplementaryGroups=lp`, `EnvironmentFile=/etc/receipt-relay/env`, `ExecStart=/usr/local/bin/receipt-relay`, `Restart=on-failure`, `NoNewPrivileges=yes`, `ProtectSystem=strict`, `ProtectHome=yes`, `PrivateTmp=yes`, `DevicePolicy=closed`, `DeviceAllow=char-usb_device rw`, `DeviceAllow=char-usbmisc rw`. Verify on a real device in Task 7 that the relay can open `/dev/receipt-printer`; loosen only the device lines if it cannot.

install.sh behavior follows the spec's "Install script" and "Setup link" sections, in that order, with these specifics:
- `set -eu`; every failure prints `receipt-relay install: <message>` to stderr and exits non-zero.
- Downloads go to a `mktemp -d` directory removed on exit. Verify with `sha256sum -c` against the matching line of `checksums.txt` before extracting.
- Token generation: 48 characters from `head -c 36 /dev/urandom | base64 | tr '+/' '-_'`.
- `--setup`: `curl -fsS -X POST --max-time 15 <url>`; parse the token from `{"token":"..."}` with `sed`; reject a token shorter than 32 characters or containing characters outside `A-Za-z0-9._~-`. All setup work happens before any file is written.
- Env file: written with `umask 077`, then `chmod 600`. When an existing file is kept, only the `RELAY_TOKEN=` line is replaced (for `--setup`).
- udev rule file: `/etc/udev/rules.d/60-receipt-relay.rules`, one line: `SUBSYSTEM=="usbmisc", ATTRS{idVendor}=="<vid>", ATTRS{idProduct}=="<pid>", SYMLINK+="receipt-printer", GROUP="lp", MODE="0660"`. Vendor and product IDs come from `/sys/class/usbmisc/lp*/device/../idVendor` and `idProduct`. When the rule is written, the env file's output is `RELAY_OUTPUT=/dev/receipt-printer`; otherwise it is the placeholder `RELAY_OUTPUT=/dev/usb/lp0` with a printed note to check it.
- Final check: `curl` `http://127.0.0.1:8631/status` with the token; print "receipt-relay is running" and "Printer reachable: yes/no". If no, print `fuser -v /dev/receipt-printer` as a hint.

- [ ] **Step 1: Write the unit file.**

- [ ] **Step 2: Write failing tests** in `test/install_test.sh` (POSIX `sh`), run in a `debian:stable-slim` container with `curl`, `python3`, `openssl`, and `ca-certificates` installed. The test builds a fake release (a shell script standing in for the binary, the unit, README, LICENSE), serves it with `python3 -m http.server` on localhost, and sets `RELAY_PREFIX` to a temp root, `RELAY_RELEASE_BASE`, and `RELAY_SKIP_SYSTEM=1`. Cases:
  - `test_fresh_install`: binary and unit installed under the prefix; env file exists, mode `600`, contains a 48-character `RELAY_TOKEN` and a `RELAY_OUTPUT` line.
  - `test_checksum_mismatch_installs_nothing`: corrupt the archive; non-zero exit; no binary under the prefix.
  - `test_rerun_keeps_token`: run twice; `RELAY_TOKEN` unchanged.
  - `test_setup_replaces_only_token`: an existing env file with a custom `RELAY_MAX_BYTES=2048`; serve `{"token":"<40-char token>"}` over HTTPS from a `python3` server with a self-signed certificate trusted through `CURL_CA_BUNDLE`; after `--setup`, the token equals the served one and `RELAY_MAX_BYTES=2048` remains; installer output does not contain the token.
  - `test_setup_rejects_http`: `--setup http://...` exits non-zero before any file is created.
  - `test_setup_failure_changes_nothing`: server returns `404`; exit non-zero; message contains "invalid, expired, or already used"; an existing env file is byte-for-byte unchanged.
  - `test_uninstall_keeps_env_unless_purge`: `--uninstall` removes binary and unit but keeps env; `--uninstall --purge` removes env too.

  Run with: `docker run --rm -v "$PWD":/src -w /src debian:stable-slim sh -c 'apt-get update -qq && apt-get install -y -qq curl python3 openssl ca-certificates >/dev/null && sh test/install_test.sh'`

- [ ] **Step 3: Run** the tests; confirm they fail.

- [ ] **Step 4: Implement** `install.sh`.

- [ ] **Step 5: Run** the tests and `shellcheck install.sh test/install_test.sh`; expect PASS and no warnings.

- [ ] **Step 6: Commit** `Add systemd unit and install script`.

### Task 6: Release build, CI, and README

**Files:**
- Create: `scripts/build-release.sh`, `.github/workflows/ci.yml`, `.github/workflows/release.yml`
- Modify: `README.md`

**Interfaces:**
- Consumes: `cmd/receipt-relay` with `-X main.version`, `packaging/receipt-relay.service`, `install.sh`, `test/install_test.sh`.
- Produces: `scripts/build-release.sh <version>` writes `dist/receipt-relay_<version>_linux_arm64.tar.gz`, `dist/receipt-relay_<version>_linux_amd64.tar.gz`, and `dist/checksums.txt`. Binaries built with `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w -X main.version=<version>"`.

- [ ] **Step 1: Write** `scripts/build-release.sh` and run it in the Go container with version `0.0.0-test`; confirm both archives list the four files (`tar -tzf`) and `sha256sum -c dist/checksums.txt` passes.

- [ ] **Step 2: Write** `ci.yml`: on push and pull request, runs `go vet ./...`, `go test -race ./...`, `shellcheck`, and the install test, with Go `1.27` from `actions/setup-go`.

- [ ] **Step 3: Write** `release.yml`: on tags `v*`, runs the CI checks, then `scripts/build-release.sh "${GITHUB_REF_NAME#v}"` and `gh release create "$GITHUB_REF_NAME" dist/* --generate-notes`. Permissions: `contents: write` only.

- [ ] **Step 4: Write** `README.md` covering every item in the spec's "README" section, plus the setup link contract ("POST this URL, get `{"token":"..."}`"), the note to keep `RELAY_WRITE_TIMEOUT` under about 12 seconds when used with an app that waits 15, and that customizations go in a systemd drop-in. Use `example.com` hostnames. Every command in the README must match the script's real options.

- [ ] **Step 5: Run** `shellcheck scripts/build-release.sh`; expect clean.

- [ ] **Step 6: Commit** `Add release build, CI, and README`, push the branch, and open a PR with a short, non-technical description.

### Task 7: Hardware check (with the owner)

Not automatable. After the PR merges and `v0.1.0` is tagged and released, the owner runs the one-line install on the Pi with the printer attached (after stopping the old port 9100 service), and confirms: the install finds the printer and creates `/dev/receipt-printer`; `/status` reports reachable; a test print from Mise En Place prints; unplugging the printer gives "Printer is offline" in the app; plugging it back in recovers without restarting the relay. Any change needed for the systemd device rules goes in a follow-up PR.
