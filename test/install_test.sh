#!/bin/sh
# Tests for install.sh.
#
# Run these tests in a throwaway Debian container from the repository root:
#
#   docker run --rm -v "$PWD":/src -w /src debian:stable-slim sh -c \
#     'apt-get update -qq && apt-get install -y -qq curl python3 openssl ca-certificates >/dev/null && sh test/install_test.sh'
#
# The tests build a fake release, serve it over HTTP on localhost, serve setup
# links over HTTPS with a self-signed certificate, and install into a temporary
# root directory with RELAY_SKIP_SYSTEM=1 so no system services change.

set -eu

REPO_DIR=$(cd "$(dirname "$0")/.." && pwd)
INSTALLER="$REPO_DIR/install.sh"
VERSION=1.2.3
CORRUPT_VERSION=6.6.6
RELEASE_PORT=18631
SETUP_PORT=18632
SETUP_TOKEN=setupTokenFromTheApp-0123456789abcdefABC
SERVER_PIDS=

WORK_DIR=$(mktemp -d)
FAILURES=0

cleanup() {
    for pid in $SERVER_PIDS; do
        kill "$pid" 2>/dev/null || true
    done
    rm -rf "$WORK_DIR"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

# fail records a failed assertion for the current test.
fail() {
    printf '    %s\n' "$1"
    TEST_FAILED=1
}

# build_release writes a fake release for version $1 into the served tree.
# When $2 is "corrupt", the archives are changed after checksums are taken.
build_release() {
    version=$1
    mode=${2:-}
    stage="$WORK_DIR/stage-$version"
    download_dir="$WORK_DIR/www/download/v$version"
    mkdir -p "$stage" "$download_dir"

    printf '#!/bin/sh\necho %s\n' "$version" >"$stage/receipt-relay"
    chmod 755 "$stage/receipt-relay"
    cp "$REPO_DIR/packaging/receipt-relay.service" "$stage/receipt-relay.service"
    cp "$REPO_DIR/README.md" "$REPO_DIR/LICENSE" "$stage/"

    for arch in arm64 amd64; do
        asset="receipt-relay_${version}_linux_${arch}.tar.gz"
        tar -czf "$download_dir/$asset" -C "$stage" \
            receipt-relay receipt-relay.service README.md LICENSE
    done
    (cd "$download_dir" && sha256sum ./*.tar.gz | sed 's#  \./#  #' >checksums.txt)

    if [ "$mode" = corrupt ]; then
        for archive in "$download_dir"/*.tar.gz; do
            printf 'tampered' >>"$archive"
        done
    fi
}

# start_release_server serves the fake releases over plain HTTP.
start_release_server() {
    python3 -m http.server "$RELEASE_PORT" --bind 127.0.0.1 \
        --directory "$WORK_DIR/www" >/dev/null 2>&1 &
    SERVER_PIDS="$SERVER_PIDS $!"
    wait_for "http://127.0.0.1:$RELEASE_PORT/"
}

# start_setup_server serves setup links over HTTPS. POST /ok returns a token
# and any other path returns 404.
start_setup_server() {
    openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
        -addext subjectAltName=IP:127.0.0.1,DNS:localhost \
        -keyout "$WORK_DIR/key.pem" -out "$WORK_DIR/cert.pem" >/dev/null 2>&1

    cat >"$WORK_DIR/setup_server.py" <<EOF
import http.server
import ssl


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path == "/ok":
            body = b'{"token":"$SETUP_TOKEN"}'
            self.send_response(200)
        else:
            body = b'{"error":"not found"}'
            self.send_response(404)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self.do_POST()

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", $SETUP_PORT), Handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain("$WORK_DIR/cert.pem", "$WORK_DIR/key.pem")
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
EOF
    python3 "$WORK_DIR/setup_server.py" >/dev/null 2>&1 &
    SERVER_PIDS="$SERVER_PIDS $!"
    CURL_CA_BUNDLE="$WORK_DIR/cert.pem" wait_for "https://127.0.0.1:$SETUP_PORT/ok"
}

# wait_for polls url until a server answers.
wait_for() {
    attempts=0
    until curl -s -o /dev/null "$1"; do
        attempts=$((attempts + 1))
        if [ "$attempts" -ge 50 ]; then
            echo "server at $1 did not start" >&2
            exit 1
        fi
        sleep 0.1
    done
}

# new_root creates an empty install root and prints its path.
new_root() {
    root=$(mktemp -d "$WORK_DIR/root.XXXXXX")
    echo "$root"
}

# run_installer runs install.sh against root $1 with the remaining arguments.
# It sets INSTALL_STATUS and INSTALL_OUTPUT (stdout and stderr combined).
run_installer() {
    root=$1
    shift
    INSTALL_STATUS=0
    INSTALL_OUTPUT=$(RELAY_PREFIX="$root" \
        RELAY_RELEASE_BASE="http://127.0.0.1:$RELEASE_PORT" \
        RELAY_SKIP_SYSTEM=1 \
        RELAY_VERSION="${RELAY_VERSION:-$VERSION}" \
        CURL_CA_BUNDLE="$WORK_DIR/cert.pem" \
        sh "$INSTALLER" "$@" 2>&1) || INSTALL_STATUS=$?
}

# env_value prints the value of variable $2 from the env file under root $1.
env_value() {
    sed -n "s/^$2=//p" "$1/etc/receipt-relay/env" 2>/dev/null || true
}

# write_existing_env writes an env file under root $1 as an earlier install would.
write_existing_env() {
    mkdir -p "$1/etc/receipt-relay"
    printf '%s\n' \
        'RELAY_TOKEN=existingTokenExistingTokenExisting0123' \
        'RELAY_OUTPUT=tcp://printer.example.com:9100' \
        'RELAY_MAX_BYTES=2048' >"$1/etc/receipt-relay/env"
    chmod 600 "$1/etc/receipt-relay/env"
}

# add_fake_printer creates a USB printer under root $1 that mirrors the real
# sysfs layout: the IDs live on the USB device, usbmisc/lp0/device links to
# the device's interface, and lp0 itself has no idVendor or idProduct.
add_fake_printer() {
    usb_device="$1/sys/devices/usb1/1-1"
    mkdir -p "$usb_device/1-1:1.0" "$1/sys/class/usbmisc/lp0"
    echo 04b8 >"$usb_device/idVendor"
    echo 0202 >"$usb_device/idProduct"
    ln -s "$usb_device/1-1:1.0" "$1/sys/class/usbmisc/lp0/device"
}

test_fresh_install() {
    root=$(new_root)
    run_installer "$root"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    [ -x "$root/usr/local/bin/receipt-relay" ] || fail "binary not installed"
    [ -f "$root/etc/systemd/system/receipt-relay.service" ] || fail "unit not installed"
    env_file="$root/etc/receipt-relay/env"
    if [ ! -f "$env_file" ]; then
        fail "env file missing"
        return
    fi
    mode=$(stat -c %a "$env_file")
    [ "$mode" = 600 ] || fail "env file mode is $mode, want 600"
    token=$(env_value "$root" RELAY_TOKEN)
    [ "${#token}" -eq 48 ] || fail "token has ${#token} characters, want 48"
    grep -q '^RELAY_OUTPUT=' "$env_file" || fail "env file has no RELAY_OUTPUT line"
    case $INSTALL_OUTPUT in
        *"$token"*) ;;
        *) fail "generated token was not printed" ;;
    esac
}

test_new_token_printed_before_service_starts() {
    root=$(new_root)
    run_installer "$root"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    token=$(env_value "$root" RELAY_TOKEN)
    token_line=$(printf '%s\n' "$INSTALL_OUTPUT" | grep -n -F "$token" | head -n 1 | cut -d: -f1)
    start_line=$(printf '%s\n' "$INSTALL_OUTPUT" | grep -n 'Starting the receipt-relay service' | head -n 1 | cut -d: -f1)
    if [ -z "$token_line" ] || [ -z "$start_line" ]; then
        fail "token line or service start line missing: $INSTALL_OUTPUT"
    elif [ "$token_line" -ge "$start_line" ]; then
        fail "token printed after the service start step"
    fi
}

test_new_token_printed_before_later_failure() {
    root=$(new_root)
    add_fake_printer "$root"
    # A file where the udev rules directory belongs makes writing the rule fail.
    mkdir -p "$root/etc/udev"
    touch "$root/etc/udev/rules.d"
    run_installer "$root"
    [ "$INSTALL_STATUS" -ne 0 ] || fail "installer succeeded although the udev rule could not be written"
    token=$(env_value "$root" RELAY_TOKEN)
    [ "${#token}" -eq 48 ] || fail "token has ${#token} characters, want 48"
    case $INSTALL_OUTPUT in
        *"$token"*) ;;
        *) fail "generated token was not printed before the failure: $INSTALL_OUTPUT" ;;
    esac
}

test_checksum_mismatch_installs_nothing() {
    root=$(new_root)
    RELAY_VERSION=$CORRUPT_VERSION run_installer "$root"
    [ "$INSTALL_STATUS" -ne 0 ] || fail "installer succeeded with a corrupt archive"
    [ ! -e "$root/usr/local/bin/receipt-relay" ] || fail "binary installed from a corrupt archive"
    [ ! -e "$root/etc/receipt-relay/env" ] || fail "env file written after a checksum failure"
    case $INSTALL_OUTPUT in
        *"receipt-relay install: "*) ;;
        *) fail "no error message: $INSTALL_OUTPUT" ;;
    esac
}

test_rerun_keeps_token() {
    root=$(new_root)
    run_installer "$root"
    first=$(env_value "$root" RELAY_TOKEN)
    run_installer "$root"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "second run exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    second=$(env_value "$root" RELAY_TOKEN)
    [ -n "$first" ] && [ "$first" = "$second" ] || fail "token changed on rerun"
    case $INSTALL_OUTPUT in
        *"$second"*) fail "rerun printed the existing token" ;;
    esac
}

test_setup_replaces_only_token() {
    root=$(new_root)
    write_existing_env "$root"
    run_installer "$root" --setup "https://127.0.0.1:$SETUP_PORT/ok"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    [ "$(env_value "$root" RELAY_TOKEN)" = "$SETUP_TOKEN" ] || fail "token not replaced"
    [ "$(env_value "$root" RELAY_MAX_BYTES)" = 2048 ] || fail "RELAY_MAX_BYTES not kept"
    [ "$(env_value "$root" RELAY_OUTPUT)" = tcp://printer.example.com:9100 ] || fail "RELAY_OUTPUT not kept"
    [ "$(grep -c '^RELAY_TOKEN=' "$root/etc/receipt-relay/env")" -eq 1 ] || fail "more than one RELAY_TOKEN line"
    mode=$(stat -c %a "$root/etc/receipt-relay/env")
    [ "$mode" = 600 ] || fail "env file mode is $mode, want 600"
    case $INSTALL_OUTPUT in
        *"$SETUP_TOKEN"*) fail "installer printed the setup token" ;;
    esac
}

test_setup_on_fresh_install_does_not_print_token() {
    root=$(new_root)
    run_installer "$root" --setup "https://127.0.0.1:$SETUP_PORT/ok"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    [ "$(env_value "$root" RELAY_TOKEN)" = "$SETUP_TOKEN" ] || fail "setup token not written"
    case $INSTALL_OUTPUT in
        *"$SETUP_TOKEN"*) fail "installer printed the setup token" ;;
    esac
}

test_setup_rejects_http() {
    root=$(new_root)
    run_installer "$root" --setup "http://127.0.0.1:$SETUP_PORT/ok"
    [ "$INSTALL_STATUS" -ne 0 ] || fail "installer accepted an http setup URL"
    [ -z "$(ls -A "$root")" ] || fail "files created: $(find "$root" -mindepth 1)"
}

test_setup_failure_changes_nothing() {
    root=$(new_root)
    write_existing_env "$root"
    cp "$root/etc/receipt-relay/env" "$WORK_DIR/env.before"
    run_installer "$root" --setup "https://127.0.0.1:$SETUP_PORT/used"
    [ "$INSTALL_STATUS" -ne 0 ] || fail "installer succeeded with a used setup link"
    case $INSTALL_OUTPUT in
        *"invalid, expired, or already used"*) ;;
        *) fail "missing setup failure message: $INSTALL_OUTPUT" ;;
    esac
    case $INSTALL_OUTPUT in
        *404*) ;;
        *) fail "missing HTTP status in message: $INSTALL_OUTPUT" ;;
    esac
    cmp -s "$WORK_DIR/env.before" "$root/etc/receipt-relay/env" || fail "env file changed"
    [ ! -e "$root/usr/local/bin/receipt-relay" ] || fail "binary installed after setup failure"
}

test_setup_unreachable_shows_curl_error() {
    root=$(new_root)
    # Nothing listens on port 1, so curl fails before any HTTP response.
    run_installer "$root" --setup "https://127.0.0.1:1/ok"
    [ "$INSTALL_STATUS" -ne 0 ] || fail "installer succeeded with an unreachable setup link"
    case $INSTALL_OUTPUT in
        *"curl: ("*) ;;
        *) fail "curl's error was hidden: $INSTALL_OUTPUT" ;;
    esac
    case $INSTALL_OUTPUT in
        *"no HTTP response"*) ;;
        *) fail "missing setup failure message: $INSTALL_OUTPUT" ;;
    esac
}

test_single_printer_gets_udev_rule() {
    root=$(new_root)
    add_fake_printer "$root"
    run_installer "$root"
    [ "$INSTALL_STATUS" -eq 0 ] || fail "exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    rule_file="$root/etc/udev/rules.d/60-receipt-relay.rules"
    want='SUBSYSTEM=="usbmisc", ATTRS{idVendor}=="04b8", ATTRS{idProduct}=="0202", SYMLINK+="receipt-printer", GROUP="lp", MODE="0660"'
    [ -f "$rule_file" ] && [ "$(cat "$rule_file")" = "$want" ] || fail "udev rule missing or wrong"
    [ "$(env_value "$root" RELAY_OUTPUT)" = /dev/receipt-printer ] || fail "output is not /dev/receipt-printer"
}

test_no_printer_uses_placeholder() {
    root=$(new_root)
    run_installer "$root"
    [ "$(env_value "$root" RELAY_OUTPUT)" = /dev/usb/lp0 ] || fail "output is not the placeholder"
    [ ! -e "$root/etc/udev/rules.d/60-receipt-relay.rules" ] || fail "udev rule written without a printer"
    case $INSTALL_OUTPUT in
        *RELAY_OUTPUT*) ;;
        *) fail "no note about setting RELAY_OUTPUT" ;;
    esac
}

test_uninstall_keeps_env_unless_purge() {
    root=$(new_root)
    add_fake_printer "$root"
    run_installer "$root"
    mkdir -p "$root/etc/systemd/system/receipt-relay.service.d"
    touch "$root/etc/systemd/system/receipt-relay.service.d/local.conf"

    run_installer "$root" --uninstall
    [ "$INSTALL_STATUS" -eq 0 ] || fail "uninstall exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    [ ! -e "$root/usr/local/bin/receipt-relay" ] || fail "binary not removed"
    [ ! -e "$root/etc/systemd/system/receipt-relay.service" ] || fail "unit not removed"
    [ ! -e "$root/etc/udev/rules.d/60-receipt-relay.rules" ] || fail "udev rule not removed"
    [ -f "$root/etc/receipt-relay/env" ] || fail "env file removed without --purge"
    [ -f "$root/etc/systemd/system/receipt-relay.service.d/local.conf" ] || fail "drop-in removed"

    run_installer "$root" --uninstall --purge
    [ "$INSTALL_STATUS" -eq 0 ] || fail "purge exit status $INSTALL_STATUS: $INSTALL_OUTPUT"
    [ ! -e "$root/etc/receipt-relay" ] || fail "env directory not removed with --purge"
}

test_purge_requires_uninstall() {
    root=$(new_root)
    run_installer "$root" --purge
    [ "$INSTALL_STATUS" -ne 0 ] || fail "--purge without --uninstall succeeded"
    [ -z "$(ls -A "$root")" ] || fail "files created"
}

# run_test runs one test function and reports the result.
run_test() {
    TEST_FAILED=0
    "$1"
    if [ "$TEST_FAILED" -eq 0 ]; then
        echo "PASS $1"
    else
        echo "FAIL $1"
        FAILURES=$((FAILURES + 1))
    fi
}

main() {
    build_release "$VERSION"
    build_release "$CORRUPT_VERSION" corrupt
    start_release_server
    start_setup_server

    for name in \
        test_fresh_install \
        test_new_token_printed_before_service_starts \
        test_new_token_printed_before_later_failure \
        test_checksum_mismatch_installs_nothing \
        test_rerun_keeps_token \
        test_setup_replaces_only_token \
        test_setup_on_fresh_install_does_not_print_token \
        test_setup_rejects_http \
        test_setup_failure_changes_nothing \
        test_setup_unreachable_shows_curl_error \
        test_single_printer_gets_udev_rule \
        test_no_printer_uses_placeholder \
        test_uninstall_keeps_env_unless_purge \
        test_purge_requires_uninstall; do
        run_test "$name"
    done

    if [ "$FAILURES" -ne 0 ]; then
        echo "$FAILURES test(s) failed"
        exit 1
    fi
    echo "all tests passed"
}

main "$@"
