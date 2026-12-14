# receipt-relay design

## Intent

receipt-relay is a small program that runs on an always-on machine next to an ESC/POS receipt printer, such as a Raspberry Pi. It accepts finished receipt bytes over HTTPS and writes them to the printer. It lets a cloud-hosted app print at home without anything at home accepting inbound connections: the relay listens only on localhost and is reached through a Cloudflare Tunnel protected by Cloudflare Access.

The first user is the Mise En Place recipe app, which renders receipts itself and posts the bytes. The relay knows nothing about recipes, so anyone with an ESC/POS printer and an app that produces ESC/POS bytes can use it. The README is written for that stranger, not for the Mise En Place deployment.

## Goals

- Print raw ESC/POS bytes received over HTTP to a USB-connected printer, or to a printer reachable over TCP.
- Report whether the printer is reachable, so the app can show online or offline.
- Install on a Raspberry Pi (or any Linux machine) with one command, and upgrade by running the same command again.
- Be small and readable enough that a stranger can audit it before trusting it with their network.

## Non-goals

- Rendering, formatting, or any knowledge of what is printed. Line width, cuts, and encodings arrive in the bytes.
- Queues, retries, or storing jobs. A print either completes during the request or fails with an error.
- Installing or configuring `cloudflared` or Cloudflare Access. The README documents those steps.
- Windows or macOS support, `.deb` packages, and container images.
- Reading detailed printer status such as paper-out (possible later through the USB back channel, not in version 1).

## Anti-goals

These would make the relay a failure even if printing works:

- Anything listening on a non-loopback address by default.
- Accepting a print without the bearer token, or starting without a token configured.
- Logging the token or the contents of a print job.
- Two jobs interleaving on paper.
- An install script that runs unverified downloads or overwrites the user's existing token on upgrade.

## Constraints

- Written in Go using only the standard library, built as static binaries for `linux/arm64` and `linux/amd64`. (`linux/armv7` for older 32-bit Pi OS is the builder's call; see "Left to the builder".)
- Public repository: `github.com/ryantology/receipt-relay`. No personal names, email addresses, domains, IP addresses, or tokens in the repository. Examples use `example.com` and placeholder values.
- The HTTP contract below is fixed: the Mise En Place app already depends on it (`PrintShimClient`). Changing a status code or a JSON field breaks that app.
- The app waits at most 15 seconds for a response (5 seconds to connect). The default write timeout of 10 seconds, which includes any wait for the print lock, keeps a `504` arriving before the app gives up. The README warns against raising `RELAY_WRITE_TIMEOUT` past about 12 seconds when used with Mise En Place.

## Approaches considered

1. **One binary run by systemd, with a one-line install script (chosen).** Standard library only, configured by environment variables in a systemd `EnvironmentFile`. GitHub Actions builds release binaries on each version tag; the install script downloads the right one, verifies its checksum, and sets up the service. Easiest to audit and easiest to explain.
2. **The same binary as a `.deb` package.** Smoother on Debian-based systems, but more packaging to maintain and no help elsewhere. Not chosen.
3. **A container image with the USB device passed through.** Adds Docker to a Pi for one tiny program and makes device permissions and replugging fiddlier. Not chosen.

The owner chose approach 1 and asked for a `curl`-able one-line install script.

## Decisions

### Output: the relay owns the printer

The owner's printer is USB-only. The relay writes directly to the USB printer device (for example `/dev/usb/lp0`) instead of going through a separate service that exposes the printer on TCP port 9100. That separate service is retired on the reference setup. TCP output (`tcp://host:port`) stays supported for people whose printer is already on the network.

`/dev/usb/lp0` can change number after a reboot or replug, so the install script creates a stable name, `/dev/receipt-printer`, with a udev rule (see "Install script").

### Configuration

Environment variables, read once at startup. The systemd unit loads them from `/etc/receipt-relay/env`.

| Variable | Default | Meaning |
|---|---|---|
| `RELAY_TOKEN` | none, required | Bearer token. The relay refuses to start if it is missing or shorter than 32 characters. |
| `RELAY_OUTPUT` | none, required | `/dev/...` device path, or `tcp://host:port`. |
| `RELAY_LISTEN` | `127.0.0.1:8631` | Listen address. |
| `RELAY_MAX_BYTES` | `1048576` (1 MB) | Largest accepted print body. |
| `RELAY_WRITE_TIMEOUT` | `10s` | Longest time to open the output and write one job (Go duration syntax). |

Any invalid value stops startup with a one-line error naming the variable.

If `RELAY_LISTEN` is not a loopback address, the relay still starts but logs a warning on every start, because the expected deployment is behind `cloudflared` on the same machine.

### HTTP contract

All responses are JSON with `Content-Type: application/json`. Errors are `{ "error": "<short message>" }`.

`POST /print`

- Requires `Authorization: Bearer <token>`, compared in constant time. Missing or wrong: `401`.
- Body is raw ESC/POS bytes (`application/octet-stream`; the relay does not require the content type). Larger than `RELAY_MAX_BYTES`: `413`. An empty body: `400`.
- Writes the whole body to the output, then responds `200 { "ok": true, "bytes": <n> }`.
- Output cannot be opened or connected (device missing, permission denied, TCP refused): `502`.
- Open or write does not finish within `RELAY_WRITE_TIMEOUT`: `504`.
- Jobs run one at a time behind a lock. A job waiting for the lock counts that wait against its own write timeout, so a stuck printer produces `504` for waiting jobs rather than piling them up.

`GET /status`

- Requires the same token: `401` otherwise.
- Responds `200 { "ok": true, "printer_reachable": <bool>, "version": "<x.y.z>" }`.
- Reachable means: for a device path, the device exists and can be opened for writing; for TCP, a connection succeeds within 2 seconds. A status check never sends bytes to the printer, and it does not wait for an in-progress print. If a print is running, it reports `printer_reachable: true`.

Any other path: `404`. Any other method on these paths: `405`.

The app maps these codes to messages: `401`/`403` "rejected the credentials", `413` "too large", `502` "Printer is offline", `504` "Printer did not respond". These codes are fixed.

### Logging

One line per request to standard output (systemd sends it to the journal): time, method, path, status, byte count, duration. Startup logs the version, output target, and listen address. The token and job contents never appear in logs.

### Releases

A GitHub Actions workflow runs on version tags (`v*`): runs tests, builds static binaries with the version embedded, and publishes a GitHub Release with `receipt-relay_<version>_linux_arm64.tar.gz`, `..._linux_amd64.tar.gz`, and a `checksums.txt` of SHA-256 sums. Each archive holds the binary, the systemd unit, the README, and the license.

### Install script

`install.sh` at the repository root, POSIX `sh`, run as:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh
```

It does the following, stopping with a clear message at the first failure:

1. Checks it runs as root on Linux with systemd, and detects the architecture (`aarch64` or `x86_64`).
2. Downloads the latest release (or the version in `RELAY_VERSION`) and `checksums.txt`, and verifies the SHA-256 sum before installing anything.
3. Installs the binary to `/usr/local/bin/receipt-relay` and the unit to `/etc/systemd/system/receipt-relay.service`.
4. Creates a system user `receipt-relay` with no login shell and adds it to the `lp` group.
5. On first install only, writes `/etc/receipt-relay/env` (mode `0600`, owned by root) with a newly generated random token and the output target. It prints the token once and says to store it in the app. On later runs, it keeps the existing file untouched.
6. Detects USB printers under `/sys/class/usbmisc/lp*`. If it finds exactly one, it writes a udev rule matching that printer's USB vendor and product IDs that creates `/dev/receipt-printer` with group `lp`, reloads udev, and uses `/dev/receipt-printer` as the output. If it finds none or several, it writes the env file with a placeholder output and prints how to set `RELAY_OUTPUT` (and where the udev rule example is in the README).
7. Enables and restarts the service, then calls `/status` on localhost with the token and prints whether the relay is running and the printer is reachable.

#### Setup link (install from an app)

An app can hand the relay its token instead of the relay generating one, so the person never copies the secret. The app shows a ready-made command:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh -s -- --setup https://app.example.com/relay-setup/<code>
```

With `--setup <url>`, step 5 changes:

- The script refuses a URL that is not `https://`.
- It sends `POST <url>` with no body and expects `200` with `{ "token": "<token>" }`. The token must pass the same rules as `RELAY_TOKEN` (at least 32 characters).
- Any other response stops the install before anything is changed, with the HTTP status and the message "The setup link is invalid, expired, or already used. Create a new one in the app."
- It writes the fetched token to `/etc/receipt-relay/env`, replacing an existing token if there is one (the person asked for it by passing `--setup`), and keeps the other settings in an existing file. It does not print the token.

The link is single-use and short-lived; enforcing that is the app's job. The contract is deliberately generic ("POST this URL, get a token"), so any app can offer it, and it is documented in the README. Without `--setup`, the script behaves as described above and generates its own token.

`install.sh --uninstall` stops and removes the service, binary, and udev rule, and leaves `/etc/receipt-relay/env` in place unless `--purge` is also given.

The systemd unit runs as `receipt-relay`, restarts on failure, and applies standard hardening (`NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, and a device allow-list limited to printer devices) as long as the relay can still open the configured device.

### README

Written for someone who has an ESC/POS printer and an app that produces ESC/POS bytes. It covers: what the relay does and does not do, the one-line install, the configuration table, the HTTP contract with `curl` examples, setting up `cloudflared` and a Cloudflare Access service token (strongly recommended; both the Access token and the relay's own bearer token are required in the reference setup), a manual udev rule example, troubleshooting (permission denied on the device, `502` versus `504`, reading logs with `journalctl`), and uninstalling.

### Stuck writes, status checks, and edge cases

These settle questions raised in review. Each is the designer's call unless marked otherwise.

- **A write that hangs.** Device writes cannot always be interrupted. On timeout the relay answers `504` but keeps the print lock until the underlying write actually returns, so a later job can never interleave with an abandoned one. While the printer is stuck, later jobs also get `504` ("Printer did not respond"), which is accurate. The builder should prefer non-blocking device writes (`O_NONBLOCK` with a poll loop bounded by the deadline) so a stuck write usually ends at the deadline instead of hanging. The relay never needs a restart to recover once the printer responds again.
- **Status on a device.** The check opens the device with `O_WRONLY|O_NONBLOCK` and closes it immediately, writing nothing. `EBUSY` from a holder other than the relay (for example an old print service still running) reports `printer_reachable: false`, because prints would fail. The relay logs a warning naming the error so the cause shows up in the journal.
- **Lock wait and the app's timeout.** Mise En Place sends a whole recipe (all three receipts) as one `POST /print`, so waiting for the lock only happens when two people print at the same moment. Counting the wait against the 10 second timeout is kept.
- **The old 9100 service.** The install script does not stop other services, because it cannot know what they are. Its final check reports when the device is busy and prints how to find the holder (`fuser -v /dev/receipt-printer`). Retiring the old service on the reference Pi is a one-time manual rollout step.
- **Upgrades and the unit file.** Upgrades replace the binary and the unit file. Local customizations belong in a systemd drop-in (`/etc/systemd/system/receipt-relay.service.d/`), which the script never touches; the README says so. New configuration variables always have defaults, so an older env file keeps working.
- **Supported systems.** Raspberry Pi OS, Debian, and Ubuntu are supported and tested. Other systemd-based Linux distributions are best effort. The script loads the `usblp` kernel module if no `lp` device exists and creates the `lp` group if it is missing.
- **Token comparison and throttling.** Compare SHA-256 hashes of the presented and configured tokens with `subtle.ConstantTimeCompare`, so length is not leaked. There is no failed-auth rate limiting: the token is at least 32 random characters and the expected deployment sits behind Cloudflare Access.
- **Logging `/status`.** Every request is logged, including `/status`. The app calls it only when someone opens its Printers page, never on a timer, so volume stays low.

## Left to the builder

- Package layout inside the repository, test structure, and the exact log line format.
- Whether to also publish `linux/armv7` binaries for 32-bit Raspberry Pi OS.
- How the token is generated in the install script (for example from `/dev/urandom`), as long as it is at least 32 characters of URL-safe text.
- The exact systemd hardening options, within the constraint that the device stays writable.
- How `/status` checks a device without disturbing a running print, within the rules above.
