# receipt-relay

receipt-relay is a small program that runs next to an ESC/POS receipt printer, such as on a Raspberry Pi. It accepts finished receipt bytes over HTTP and writes them to the printer. A cloud-hosted app can then print at your home without anything at home accepting inbound connections: the relay listens only on localhost and you reach it through a Cloudflare Tunnel protected by Cloudflare Access.

The relay does not render, format, or queue anything. Line width, cuts, and encodings arrive in the bytes your app sends. A print either completes during the request or fails with an error.

The relay is written in Go with only the standard library, so you can read it before you trust it with your network.

## Requirements

- A Linux machine with systemd. Raspberry Pi OS, Debian, and Ubuntu are supported. Other systemd-based distributions are best effort.
- A 64-bit operating system on arm64 or amd64. On a Raspberry Pi, use the 64-bit Raspberry Pi OS.
- An ESC/POS printer connected over USB, or reachable over TCP (usually port 9100).
- `curl`, `tar`, `sha256sum`, and `base64`, which most systems already have.

## Install

To install or upgrade the relay, run the following command on the machine that is connected to the printer:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh
```

The script does the following, and stops with a message at the first failure:

1. Downloads the latest release and verifies its SHA-256 checksum before it installs anything.
1. Installs the binary to `/usr/local/bin/receipt-relay` and the unit to `/etc/systemd/system/receipt-relay.service`.
1. Creates a `receipt-relay` system user and adds it to the `lp` group.
1. On first install, writes `/etc/receipt-relay/env` (mode `0600`, owned by root) with a new random token. The script prints the token once. Store it in your app.
1. If it finds exactly one USB printer, writes a udev rule that creates `/dev/receipt-printer` and uses that as the output. Otherwise it sets a placeholder output and tells you how to change it.
1. Enables and restarts the service, then calls `/status` and tells you whether the printer is reachable.

To upgrade, run the same command again. An upgrade keeps your existing `/etc/receipt-relay/env`.

To install a specific version, set `RELAY_VERSION` for the script:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo RELAY_VERSION=1.2.3 sh
```

### Install with a setup link

An app can give the relay its token so you never copy the secret. The app shows a command that includes a setup link:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh -s -- --setup https://app.example.com/relay-setup/<code>
```

The script sends `POST` to the link with no body. It expects a `200` response with this body:

```json
{"token":"<token>"}
```

The token must be at least 32 URL-safe characters. The script refuses links that don't start with `https://`. If the link returns anything else, the script stops before it changes anything and tells you to create a new link in the app. When it succeeds, the script writes the token to `/etc/receipt-relay/env`, replacing any existing token and keeping your other settings. It never prints a token that came from a link.

This contract is generic: any app can offer a setup link. The link should be single-use and short-lived, and enforcing that is the app's job.

## Configure

The relay reads environment variables once at startup. The systemd unit loads them from `/etc/receipt-relay/env`. After you change the file, restart the service:

```bash
sudo systemctl restart receipt-relay
```

| Variable | Default | Meaning |
|---|---|---|
| `RELAY_TOKEN` | none, required | Bearer token. The relay refuses to start if it is missing or shorter than 32 characters. |
| `RELAY_OUTPUT` | none, required | A `/dev/...` device path, or `tcp://host:port`. |
| `RELAY_LISTEN` | `127.0.0.1:8631` | Listen address. |
| `RELAY_MAX_BYTES` | `1048576` (1 MB) | Largest accepted print body. |
| `RELAY_WRITE_TIMEOUT` | `10s` | Longest time to open the output and write one job, in Go duration syntax. |

An invalid value stops startup with a one-line error that names the variable. If `RELAY_LISTEN` isn't a loopback address, the relay still starts but logs a warning, because the expected deployment is behind `cloudflared` on the same machine.

If the app that calls the relay waits 15 seconds for a response, as the Mise En Place app does, keep `RELAY_WRITE_TIMEOUT` under about 12 seconds so a `504` arrives before the app gives up.

`RELAY_WRITE_TIMEOUT` bounds the whole job, including time spent waiting for an earlier job to finish, so a very long job on a slow printer can be cut off with a `504`.

### Customize the service

Upgrades replace `/etc/systemd/system/receipt-relay.service`, so don't edit it. To change the service, create a drop-in, which the install script never touches. For example, to add a setting:

```bash
sudo systemctl edit receipt-relay
```

systemd saves your changes in `/etc/systemd/system/receipt-relay.service.d/`. New configuration variables always have defaults, so an older env file keeps working after an upgrade.

## HTTP contract

All responses are JSON with `Content-Type: application/json`. Errors have the form `{"error":"<short message>"}`. Every request needs the header `Authorization: Bearer <token>`. The relay compares the token in constant time.

To print, send the raw ESC/POS bytes as the request body:

```bash
curl -X POST http://127.0.0.1:8631/print \
  -H "Authorization: Bearer $RELAY_TOKEN" \
  -H "Content-Type: application/octet-stream" \
  --data-binary @receipt.bin
```

The response is `{"ok":true,"bytes":<n>}` on success.

To check the printer without printing, call `/status`:

```bash
curl http://127.0.0.1:8631/status -H "Authorization: Bearer $RELAY_TOKEN"
```

The response is `{"ok":true,"printer_reachable":<bool>,"version":"<x.y.z>"}`. For a device path, reachable means the device exists and opens for writing. For TCP, it means a connection succeeds within 2 seconds. A status check never sends bytes to the printer and doesn't wait for a print in progress.

| Status | Meaning |
|---|---|
| `200` | The job was written, or the status was returned. |
| `400` | The request body is empty. |
| `401` | The token is missing or wrong. |
| `404` | The path isn't `/print` or `/status`. |
| `405` | The method isn't allowed for the path. |
| `413` | The body is larger than `RELAY_MAX_BYTES`. |
| `502` | The relay couldn't open or connect to the output. |
| `504` | Opening or writing didn't finish within `RELAY_WRITE_TIMEOUT`. |

Jobs run one at a time, so two jobs never interleave on paper. A job that waits for its turn counts the wait against its own write timeout, so `RELAY_WRITE_TIMEOUT` bounds the whole transfer, and a very long job on a slow printer can be cut off with a `504`. If the printer hangs, waiting jobs get `504` instead of piling up. The relay recovers on its own when the printer responds again.

## Expose the relay with Cloudflare

Because the relay listens only on localhost, you reach it from the internet through a Cloudflare Tunnel. We strongly recommend also protecting the tunnel with Cloudflare Access. In the reference setup, requests carry two credentials: a Cloudflare Access service token and the relay's own bearer token. If one leaks, the other still blocks printing.

Installing and configuring `cloudflared` and Cloudflare Access is outside the scope of the install script. To set them up:

1. [Install `cloudflared`](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/) on the same machine and create a tunnel.
1. Route a hostname to the relay. In the tunnel's configuration, point the hostname at the local address:

   ```yaml
   ingress:
     - hostname: receipt-printer.example.com
       service: http://127.0.0.1:8631
     - service: http_status:404
   ```

1. In Cloudflare Zero Trust, create a service token and an Access application for `receipt-printer.example.com`. Add a policy with the action Service Auth that allows that token.
1. In your app, send both credentials with each request: the Access headers `CF-Access-Client-Id` and `CF-Access-Client-Secret`, and the relay header `Authorization: Bearer <token>`.

To test the full path, run the following command from another machine:

```bash
curl https://receipt-printer.example.com/status \
  -H "CF-Access-Client-Id: $CF_ACCESS_CLIENT_ID" \
  -H "CF-Access-Client-Secret: $CF_ACCESS_CLIENT_SECRET" \
  -H "Authorization: Bearer $RELAY_TOKEN"
```

## Create a stable device name by hand

`/dev/usb/lp0` can change number after a reboot or replug. When the installer finds exactly one USB printer, it writes a udev rule for you. If it finds none or several printers, write the rule yourself.

1. Find your printer's USB vendor and product IDs:

   ```bash
   lsusb
   ```

   In the line for your printer, the IDs appear as `vendor:product`, for example `04b8:0e15`.

1. Create `/etc/udev/rules.d/60-receipt-relay.rules` with the following content, using your IDs:

   ```
   SUBSYSTEM=="usbmisc", ATTRS{idVendor}=="04b8", ATTRS{idProduct}=="0e15", SYMLINK+="receipt-printer", GROUP="lp", MODE="0660"
   ```

1. Reload udev and re-trigger the devices:

   ```bash
   sudo udevadm control --reload-rules
   sudo udevadm trigger --subsystem-match=usbmisc --action=add
   ```

1. Set `RELAY_OUTPUT=/dev/receipt-printer` in `/etc/receipt-relay/env`, then restart the service.

If no `/dev/usb/lp*` device exists at all, load the USB printer module with `sudo modprobe usblp`.

## Troubleshoot

To read the relay's logs, run:

```bash
sudo journalctl -u receipt-relay -f
```

The relay logs one line per request (time, method, path, status, byte count, duration) and never logs the token or the contents of a job.

**Permission denied on the device.** The `receipt-relay` user must be in the `lp` group, and the device must be writable by that group. Check with `ls -l /dev/receipt-printer`, and confirm the udev rule sets `GROUP="lp", MODE="0660"`.

**The status shows `printer_reachable: false` and the device is busy.** Another program holds the printer. For example, an older service that shares the printer on TCP port 9100 can keep the device open. Stop and disable that service, because the relay needs the device to itself. To find the holder, run `fuser -v /dev/receipt-printer`.

**`502` compared with `504`.** A `502` means the relay couldn't open the device or connect to the TCP printer at all: the device is missing, permissions are wrong, or the connection was refused. A `504` means the open or write started but didn't finish within `RELAY_WRITE_TIMEOUT`: the printer is stuck, offline, or busy with an earlier job.

**The service doesn't start.** Run `sudo systemctl status receipt-relay`. A one-line error in the journal names the variable that is missing or invalid, such as a token shorter than 32 characters.

## Uninstall

To remove the service, binary, and udev rule, run:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh -s -- --uninstall
```

This keeps `/etc/receipt-relay/env`. To also delete it, add `--purge`:

```bash
curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh -s -- --uninstall --purge
```

Uninstalling never touches your systemd drop-ins.

## Develop

Go isn't required on your machine if you use Docker. From the repository root, define a `go` shell function that runs Go in a container, then run the checks:

```bash
go() { docker run --rm -v "$PWD":/src -w /src -v receipt-relay-gomod:/go/pkg/mod -v receipt-relay-gocache:/root/.cache/go-build golang:1.27 go "$@"; }
go vet ./...
go test -race ./...
shellcheck install.sh scripts/build-release.sh test/install_test.sh
docker run --rm -v "$PWD":/src -w /src debian:stable-slim sh -c 'apt-get update -qq && apt-get install -y -qq curl python3 openssl ca-certificates >/dev/null && sh test/install_test.sh'
```

If you have Go 1.27 installed, skip the function and run the same `go` commands directly.

To build release archives locally, which requires Go, run `scripts/build-release.sh <version>`. It writes the archives and `checksums.txt` to `dist/`. Pushing a tag such as `v1.2.3` runs the same checks and publishes a GitHub release.

## License

See [LICENSE](LICENSE).
