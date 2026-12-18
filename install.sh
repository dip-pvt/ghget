
#!/usr/bin/env bash
set -euo pipefail

REPO="ghget/ghget"
BINARY_NAME="ghget"

# Termux sets PREFIX to its private user-space prefix. Do not use sudo there.
if [ -n "${PREFIX:-}" ] && [[ "$PREFIX" == *"com.termux/files/usr"* ]]; then
    INSTALL_DIR="$PREFIX/bin"
    IS_TERMUX=1
else
    INSTALL_DIR="/usr/local/bin"
    IS_TERMUX=0
fi

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)

case "$ARCH" in
    x86_64|amd64)
        GO_ARCH="amd64"
        ;;
    aarch64|arm64)
        GO_ARCH="arm64"
        ;;
    *)
        echo "Error: Unsupported architecture ($ARCH). ghget supports amd64 and arm64."
        exit 1
        ;;
esac

if [ "$IS_TERMUX" -eq 1 ]; then
    # Termux runs Linux userland on Android; uses linux-arm64 Go binary
    BIN_FILE="ghget-linux-${GO_ARCH}"
else
    case "$OS" in
        linux|darwin)
            BIN_FILE="ghget-${OS}-${GO_ARCH}"
            ;;
        *)
            echo "Error: Unsupported operating system ($OS). ghget supports Linux, macOS, and Termux."
            exit 1
            ;;
    esac
fi

SUDO=""
if [ "$IS_TERMUX" -eq 0 ] && [ "$EUID" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
        SUDO="sudo"
    else
        echo "Error: Root privileges or sudo are required to install into ${INSTALL_DIR}."
        exit 1
    fi
fi

URL="https://github.com{REPO}/releases/latest/download/${BIN_FILE}"
echo "==> Downloading ghget (${BIN_FILE})..."
TMP_FILE=$(mktemp)
trap 'rm -f "$TMP_FILE"' EXIT

if ! curl --fail --location --progress-bar "$URL" --output "$TMP_FILE"; then
    echo "Error: Failed to download binary from $URL"
    exit 1
fi

if [ ! -s "$TMP_FILE" ]; then
    echo "Error: Downloaded file is empty."
    exit 1
fi

echo "==> Installing to ${INSTALL_DIR}/${BINARY_NAME}..."
if [ -n "$SUDO" ]; then
    $SUDO install -m 755 "$TMP_FILE" "${INSTALL_DIR}/${BINARY_NAME}"
else
    install -m 755 "$TMP_FILE" "${INSTALL_DIR}/${BINARY_NAME}"
fi

echo "==> ghget installed successfully!"
echo "Run 'ghget' or 'ghget <username>' to get started."
