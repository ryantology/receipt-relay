#!/bin/sh
# Installs, upgrades, or removes receipt-relay on a systemd-based Linux system.
#
# Install or upgrade:
#   curl -fsSL https://raw.githubusercontent.com/ryantology/receipt-relay/main/install.sh | sudo sh
#
# Install with a setup link from an app:
#   curl -fsSL .../install.sh | sudo sh -s -- --setup https://app.example.com/relay-setup/<code>
#
# Remove (add --purge to also delete /etc/receipt-relay):
#   curl -fsSL .../install.sh | sudo sh -s -- --uninstall
#
# Environment:
#   RELAY_VERSION       Version to install, such as 1.2.3. Defaults to the latest release.
#
# Test-only environment. These change locations or skip system commands; they
# never relax a check:
#   RELAY_PREFIX        Root directory prepended to every installed path.
#   RELAY_RELEASE_BASE  Base URL for release downloads.
#   RELAY_SKIP_SYSTEM   When 1, skip systemctl, useradd, groupadd, usermod,
#                       udevadm, and modprobe, and the final status check.

set -eu

PREFIX=${RELAY_PREFIX:-}
RELEASE_BASE=${RELAY_RELEASE_BASE:-https://github.com/ryantology/receipt-relay/releases}
SKIP_SYSTEM=${RELAY_SKIP_SYSTEM:-0}

SERVICE_NAME=receipt-relay
SERVICE_USER=receipt-relay
BIN_PATH="$PREFIX/usr/local/bin/receipt-relay"
UNIT_PATH="$PREFIX/etc/systemd/system/receipt-relay.service"
ENV_DIR="$PREFIX/etc/receipt-relay"
ENV_PATH="$ENV_DIR/env"
UDEV_RULE_PATH="$PREFIX/etc/udev/rules.d/60-receipt-relay.rules"
USBMISC_DIR="$PREFIX/sys/class/usbmisc"

STABLE_DEVICE=/dev/receipt-printer
PLACEHOLDER_DEVICE=/dev/usb/lp0
DEFAULT_LISTEN=127.0.0.1:8631
MIN_TOKEN_LENGTH=32
TOKEN_STORED_NOTE="The relay token is stored in /etc/receipt-relay/env."
SETUP_FAILURE_MESSAGE="The setup link is invalid, expired, or already used. Create a new one in the app."

WORK_DIR=

# die prints an error to stderr and exits.
die() {
    printf 'receipt-relay install: %s\n' "$1" >&2
    exit 1
}

# say prints a progress message.
say() {
    printf '%s\n' "$1"
}

# skip_system reports whether system commands should be skipped.
skip_system() {
    [ "$SKIP_SYSTEM" = 1 ]
}

# cleanup removes the temporary download directory.
cleanup() {
    if [ -n "$WORK_DIR" ]; then
        rm -rf "$WORK_DIR"
    fi
}

usage() {
    cat <<'EOF'
Usage: install.sh [--setup <https-url>]
       install.sh --uninstall [--purge]

  --setup <url>  Fetch the relay token from an app's setup link.
  --uninstall    Stop and remove the service, binary, and udev rule.
  --purge        With --uninstall, also remove /etc/receipt-relay.
EOF
}

# parse_args sets SETUP_URL, UNINSTALL, and PURGE from the command line.
parse_args() {
    SETUP_URL=
    UNINSTALL=0
    PURGE=0
    while [ "$#" -gt 0 ]; do
        case $1 in
            --setup)
                [ "$#" -ge 2 ] || die "--setup needs a URL"
                SETUP_URL=$2
                shift
                ;;
            --setup=*) SETUP_URL=${1#--setup=} ;;
            --uninstall) UNINSTALL=1 ;;
            --purge) PURGE=1 ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) die "unknown option: $1 (run with --help for usage)" ;;
        esac
        shift
    done

    if [ "$PURGE" = 1 ] && [ "$UNINSTALL" = 0 ]; then
        die "--purge only works with --uninstall"
    fi
    if [ "$UNINSTALL" = 1 ] && [ -n "$SETUP_URL" ]; then
        die "--setup cannot be combined with --uninstall"
    fi
    if [ -n "$SETUP_URL" ]; then
        case $SETUP_URL in
            https://?*) ;;
            *) die "the setup link must start with https://" ;;
        esac
    fi
}

# check_system stops unless the script runs as root on Linux with systemd.
check_system() {
    [ "$(uname -s)" = Linux ] || die "receipt-relay runs only on Linux"
    [ "$(id -u)" = 0 ] || die "run this script as root, for example with sudo"
    if ! skip_system && [ ! -d /run/systemd/system ]; then
        die "systemd is not running on this system"
    fi
    for tool in curl tar sha256sum base64; do
        command -v "$tool" >/dev/null 2>&1 || die "$tool is required but not installed"
    done
}

# detect_arch sets ARCH to the release architecture name.
detect_arch() {
    machine=$(uname -m)
    case $machine in
        aarch64 | arm64) ARCH=arm64 ;;
        x86_64 | amd64) ARCH=amd64 ;;
        *) die "unsupported architecture: $machine (supported: aarch64, x86_64)" ;;
    esac
}

# resolve_version sets VERSION from RELAY_VERSION or the latest release.
resolve_version() {
    VERSION=${RELAY_VERSION:-}
    if [ -z "$VERSION" ]; then
        latest_url=$(curl -fsSL -o /dev/null -w '%{url_effective}' "$RELEASE_BASE/latest") ||
            die "could not find the latest release at $RELEASE_BASE/latest"
        case $latest_url in
            */tag/?*) ;;
            *) die "could not find the latest release at $RELEASE_BASE/latest; set RELAY_VERSION" ;;
        esac
        VERSION=${latest_url##*/}
    fi
    VERSION=${VERSION#v}
    case $VERSION in
        '' | *[!0-9A-Za-z.+-]*) die "could not determine a valid release version (got '$VERSION')" ;;
    esac
}

# download_release downloads and verifies the release archive, then extracts it
# into $WORK_DIR/release.
download_release() {
    asset="receipt-relay_${VERSION}_linux_${ARCH}.tar.gz"
    download_url="$RELEASE_BASE/download/v$VERSION"

    say "Downloading receipt-relay $VERSION for linux/$ARCH"
    curl -fsSL -o "$WORK_DIR/$asset" "$download_url/$asset" ||
        die "could not download $download_url/$asset"
    curl -fsSL -o "$WORK_DIR/checksums.txt" "$download_url/checksums.txt" ||
        die "could not download $download_url/checksums.txt"

    awk -v name="$asset" '$2 == name || $2 == "*" name' "$WORK_DIR/checksums.txt" >"$WORK_DIR/asset.sha256"
    [ "$(grep -c '' "$WORK_DIR/asset.sha256")" = 1 ] ||
        die "checksums.txt has no single entry for $asset"
    (cd "$WORK_DIR" && sha256sum -c --quiet asset.sha256 >/dev/null 2>&1) ||
        die "checksum mismatch for $asset; nothing was installed"

    mkdir "$WORK_DIR/release"
    tar -xzf "$WORK_DIR/$asset" -C "$WORK_DIR/release" ||
        die "could not extract $asset"
    for file in receipt-relay receipt-relay.service; do
        [ -f "$WORK_DIR/release/$file" ] || die "$asset does not contain $file"
    done
}

# token_is_valid reports whether $1 is at least MIN_TOKEN_LENGTH URL-safe characters.
token_is_valid() {
    [ "${#1}" -ge "$MIN_TOKEN_LENGTH" ] || return 1
    case $1 in
        *[!A-Za-z0-9._~-]*) return 1 ;;
    esac
    return 0
}

# fetch_setup_token posts to SETUP_URL and sets TOKEN from the response. It
# never prints the token.
fetch_setup_token() {
    say "Fetching the relay token from the setup link"
    response="$WORK_DIR/setup.json"
    # curl's own one-line error, such as a DNS or TLS failure, goes to stderr.
    # The response body goes only to a file, so the token is never shown.
    http_status=$(curl -fsS -X POST --max-time 15 --proto '=https' \
        -o "$response" -w '%{http_code}' "$SETUP_URL") || true

    if [ "$http_status" != 200 ]; then
        if [ -z "$http_status" ] || [ "$http_status" = 000 ]; then
            die "could not reach the setup link (no HTTP response). $SETUP_FAILURE_MESSAGE"
        fi
        die "the setup link returned HTTP $http_status. $SETUP_FAILURE_MESSAGE"
    fi

    TOKEN=$(sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$response" | head -n 1)
    token_is_valid "$TOKEN" ||
        die "the setup link returned HTTP 200 without a valid token. $SETUP_FAILURE_MESSAGE"
}

# generate_token sets TOKEN to 48 random URL-safe characters.
generate_token() {
    TOKEN=$(head -c 36 /dev/urandom | base64 | tr '+/' '-_')
    token_is_valid "$TOKEN" || die "could not generate a token"
}

# detect_printer sets PRINTER_VENDOR and PRINTER_PRODUCT when exactly one USB
# printer is attached, and PRINTER_COUNT to the number found.
detect_printer() {
    PRINTER_VENDOR=
    PRINTER_PRODUCT=
    count_printers
    if [ "$PRINTER_COUNT" -eq 0 ] && ! skip_system; then
        modprobe usblp 2>/dev/null || true
        sleep 1
        count_printers
    fi
    [ "$PRINTER_COUNT" -eq 1 ] || return 0

    vendor=$(cat "$PRINTER_PATH/device/../idVendor" 2>/dev/null) || vendor=
    product=$(cat "$PRINTER_PATH/device/../idProduct" 2>/dev/null) || product=
    if is_usb_id "$vendor" && is_usb_id "$product"; then
        PRINTER_VENDOR=$vendor
        PRINTER_PRODUCT=$product
    else
        PRINTER_COUNT=0
    fi
}

# count_printers sets PRINTER_COUNT and PRINTER_PATH from /sys/class/usbmisc/lp*.
count_printers() {
    PRINTER_COUNT=0
    PRINTER_PATH=
    for candidate in "$USBMISC_DIR"/lp*; do
        [ -e "$candidate" ] || continue
        PRINTER_COUNT=$((PRINTER_COUNT + 1))
        PRINTER_PATH=$candidate
    done
}

# is_usb_id reports whether $1 is a four-digit hexadecimal USB ID.
is_usb_id() {
    case $1 in
        [0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]) return 0 ;;
    esac
    return 1
}

# install_files installs the binary and unit from the extracted release.
install_files() {
    mkdir -p "$(dirname "$BIN_PATH")" "$(dirname "$UNIT_PATH")"
    install -m 0755 "$WORK_DIR/release/receipt-relay" "$BIN_PATH.new"
    mv -f "$BIN_PATH.new" "$BIN_PATH"
    install -m 0644 "$WORK_DIR/release/receipt-relay.service" "$UNIT_PATH.new"
    mv -f "$UNIT_PATH.new" "$UNIT_PATH"
    say "Installed $BIN_PATH and $UNIT_PATH"
}

# ensure_user creates the lp group and the service user when missing.
ensure_user() {
    skip_system && return 0
    if ! getent group lp >/dev/null 2>&1; then
        groupadd --system lp || die "could not create the lp group"
    fi
    if ! id "$SERVICE_USER" >/dev/null 2>&1; then
        useradd --system --user-group --no-create-home --home-dir /nonexistent \
            --shell /usr/sbin/nologin "$SERVICE_USER" ||
            die "could not create the $SERVICE_USER user"
    fi
    usermod -a -G lp "$SERVICE_USER" || die "could not add $SERVICE_USER to the lp group"
}

# write_env_file writes the env file on first install, or replaces only the
# token line when a setup link was used. Otherwise it leaves the file alone.
write_env_file() {
    if [ -f "$ENV_PATH" ] && [ -z "$SETUP_URL" ]; then
        say "Kept the existing $ENV_PATH"
        return 0
    fi

    mkdir -p "$ENV_DIR"
    chmod 700 "$ENV_DIR"
    staged="$ENV_PATH.new"
    ENV_CREATED=0
    [ -f "$ENV_PATH" ] || ENV_CREATED=1
    (
        umask 077
        if [ -f "$ENV_PATH" ]; then
            TOKEN="$TOKEN" awk '
                /^RELAY_TOKEN=/ { print "RELAY_TOKEN=" ENVIRON["TOKEN"]; replaced = 1; next }
                { print }
                END { if (!replaced) print "RELAY_TOKEN=" ENVIRON["TOKEN"] }
            ' "$ENV_PATH" >"$staged"
        else
            new_env_contents >"$staged"
        fi
    ) || die "could not write $ENV_PATH"
    chmod 600 "$staged"
    chown root:root "$staged" 2>/dev/null || true
    mv -f "$staged" "$ENV_PATH"

    if [ "$ENV_CREATED" = 1 ]; then
        say "Created $ENV_PATH"
    fi
    if [ -n "$SETUP_URL" ]; then
        say "Saved the token from the setup link in $ENV_PATH"
    fi
}

# new_env_contents prints the contents of a new env file.
new_env_contents() {
    printf '%s\n' \
        '# receipt-relay configuration. Restart the service after changes:' \
        '#   sudo systemctl restart receipt-relay' \
        "RELAY_TOKEN=$TOKEN" \
        "RELAY_OUTPUT=$OUTPUT" \
        "# RELAY_LISTEN=$DEFAULT_LISTEN" \
        '# RELAY_MAX_BYTES=1048576' \
        '# RELAY_WRITE_TIMEOUT=10s'
}

# write_udev_rule writes the udev rule for the detected printer and reloads udev.
write_udev_rule() {
    mkdir -p "$(dirname "$UDEV_RULE_PATH")"
    printf 'SUBSYSTEM=="usbmisc", ATTRS{idVendor}=="%s", ATTRS{idProduct}=="%s", SYMLINK+="receipt-printer", GROUP="lp", MODE="0660"\n' \
        "$PRINTER_VENDOR" "$PRINTER_PRODUCT" >"$UDEV_RULE_PATH"
    chmod 644 "$UDEV_RULE_PATH"
    say "Created $UDEV_RULE_PATH for printer $PRINTER_VENDOR:$PRINTER_PRODUCT ($STABLE_DEVICE)"
    skip_system && return 0
    udevadm control --reload-rules || die "could not reload udev rules. $TOKEN_STORED_NOTE"
    udevadm trigger --subsystem-match=usbmisc --action=add ||
        die "could not trigger udev. $TOKEN_STORED_NOTE"
    udevadm settle || true
}

# explain_printer_setup tells the person how to set the output by hand.
explain_printer_setup() {
    if [ "$PRINTER_COUNT" -gt 1 ]; then
        say "Found $PRINTER_COUNT USB printers, so no udev rule was written."
    else
        say "No USB printer found, so no udev rule was written."
    fi
    say "Check RELAY_OUTPUT in $ENV_PATH (set to $PLACEHOLDER_DEVICE for now)."
    say "Set it to your printer's device or to tcp://host:port, then restart the service."
    say "The README shows an example udev rule for a stable device name."
}

# start_service reloads systemd, then enables and restarts the relay.
start_service() {
    say "Starting the $SERVICE_NAME service"
    skip_system && return 0
    systemctl daemon-reload || die "systemctl daemon-reload failed; $TOKEN_STORED_NOTE"
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1 ||
        die "could not enable $SERVICE_NAME; $TOKEN_STORED_NOTE"
    systemctl restart "$SERVICE_NAME" ||
        die "could not start $SERVICE_NAME; see journalctl -u $SERVICE_NAME. $TOKEN_STORED_NOTE"
}

# env_file_value prints the value of variable $1 from the env file.
env_file_value() {
    sed -n "s/^$1=//p" "$ENV_PATH" | tail -n 1
}

# status_address converts a listen address into one curl can reach locally.
status_address() {
    case $1 in
        :*) printf '127.0.0.1%s\n' "$1" ;;
        0.0.0.0:*) printf '127.0.0.1:%s\n' "${1#0.0.0.0:}" ;;
        '[::]:'*) printf '[::1]:%s\n' "${1#\[::\]:}" ;;
        *) printf '%s\n' "$1" ;;
    esac
}

# check_status calls /status with the configured token and reports the result.
check_status() {
    skip_system && return 0
    listen=$(env_file_value RELAY_LISTEN)
    address=$(status_address "${listen:-$DEFAULT_LISTEN}")
    output=$(env_file_value RELAY_OUTPUT)

    # Pass the token through a file so it never appears in the process list.
    header="$WORK_DIR/auth-header"
    (umask 077 && printf 'Authorization: Bearer %s\n' "$(env_file_value RELAY_TOKEN)" >"$header")

    body=
    attempt=0
    while [ "$attempt" -lt 10 ]; do
        if body=$(curl -fsS --max-time 5 -H "@$header" "http://$address/status" 2>/dev/null); then
            break
        fi
        body=
        attempt=$((attempt + 1))
        sleep 1
    done
    [ -n "$body" ] ||
        die "the relay did not answer at http://$address/status; see journalctl -u $SERVICE_NAME. $TOKEN_STORED_NOTE"

    say "receipt-relay is running"
    case $body in
        *'"printer_reachable":true'*) say "Printer reachable: yes" ;;
        *)
            say "Printer reachable: no"
            case $output in
                /dev/*) say "If another program holds the printer, find it with: fuser -v $output" ;;
                *) say "Check that the printer at $output is on and reachable from this machine." ;;
            esac
            ;;
    esac
}

# print_new_token shows a generated token once so the person can store it. A
# token from a setup link is never printed.
print_new_token() {
    [ "$ENV_CREATED" = 1 ] && [ -z "$SETUP_URL" ] || return 0
    say ""
    say "Your relay token (shown only once; store it in your app):"
    say "  $TOKEN"
    say "It is also saved in $ENV_PATH, readable only by root."
}

# run_install performs a fresh install or upgrade.
run_install() {
    check_system
    detect_arch
    resolve_version
    WORK_DIR=$(mktemp -d)
    download_release

    TOKEN=
    ENV_CREATED=0
    if [ -n "$SETUP_URL" ]; then
        fetch_setup_token
    elif [ ! -f "$ENV_PATH" ]; then
        generate_token
    fi

    install_files
    ensure_user

    detect_printer
    if [ -n "$PRINTER_VENDOR" ]; then
        OUTPUT=$STABLE_DEVICE
    else
        OUTPUT=$PLACEHOLDER_DEVICE
    fi
    write_env_file
    # Show a generated token before any later step can fail, so the only
    # display of it is never lost.
    print_new_token
    if [ -n "$PRINTER_VENDOR" ]; then
        write_udev_rule
    elif [ "$ENV_CREATED" = 1 ]; then
        explain_printer_setup
    fi

    start_service
    check_status
}

# run_uninstall stops and removes the service, binary, and udev rule. With
# --purge it also removes the configuration directory. It never touches
# systemd drop-ins.
run_uninstall() {
    check_system
    if ! skip_system; then
        systemctl disable --now "$SERVICE_NAME" >/dev/null 2>&1 || true
    fi
    rm -f "$BIN_PATH" "$UNIT_PATH" "$UDEV_RULE_PATH"
    if ! skip_system; then
        systemctl daemon-reload || true
        udevadm control --reload-rules 2>/dev/null || true
    fi
    say "Removed the receipt-relay service, binary, and udev rule"

    if [ "$PURGE" = 1 ]; then
        rm -rf "$ENV_DIR"
        say "Removed $ENV_DIR"
    elif [ -f "$ENV_PATH" ]; then
        say "Kept $ENV_PATH; run with --uninstall --purge to remove it"
    fi
}

main() {
    parse_args "$@"
    trap cleanup EXIT
    trap 'exit 1' INT TERM
    if [ "$UNINSTALL" = 1 ]; then
        run_uninstall
    else
        run_install
    fi
}

main "$@"
