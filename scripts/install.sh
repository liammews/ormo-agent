#!/bin/sh
set -eu

# ormo-monitor agent one-line installer (macOS & Linux)
# Usage:
#   curl -fsSL https://get.ormo.dev/install.sh | sh -s -- --endpoint https://ingest.ormo.dev/v1/ingest --code oic_...
#   (--code is a one-time install code from the dashboard; it is swapped for the agent token
#    on this machine. --token ormo_... still works for passing a token directly.)

ENDPOINT=""
TOKEN=""
CODE=""
INTERVAL="5s"
REPO="${ORMO_GITHUB_REPO:-liammews/ormo-agent}"
BASE_URL=""
NO_SERVICE="0"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --endpoint) ENDPOINT="$2"; shift 2 ;;
    --token) TOKEN="$2"; shift 2 ;;
    --code) CODE="$2"; shift 2 ;;
    --interval) INTERVAL="$2"; shift 2 ;;
    --base-url) BASE_URL="$2"; shift 2 ;;
    --repo) REPO="$2"; shift 2 ;;
    --no-service) NO_SERVICE="1"; shift 1 ;;
    *) echo "Unknown argument: $1" >&2; exit 1 ;;
  esac
done

if [ -z "$ENDPOINT" ] || { [ -z "$TOKEN" ] && [ -z "$CODE" ]; }; then
  echo "Usage: install.sh --endpoint <URL> (--code <INSTALL_CODE> | --token <TOKEN>) [--interval 5s] [--base-url <URL>] [--no-service]" >&2
  exit 1
fi

RAW_OS=$(uname -s)
RAW_ARCH=$(uname -m)

case "$RAW_OS" in
  Linux)  OS="linux" ;;
  Darwin) OS="darwin" ;;
  *) echo "Unsupported OS: $RAW_OS" >&2; exit 1 ;;
esac

# Unraid keeps nothing in /usr/local/bin across reboots and has no service manager.
# Stop before the one-time install code is spent.
if [ "$OS" = "linux" ] && [ "$NO_SERVICE" = "0" ] && [ -f /etc/unraid-version ]; then
  echo "This is Unraid: run the agent with Docker instead (see the README, or Ormo → Add machine → Docker)." >&2
  echo "Your install code hasn't been used." >&2
  exit 1
fi

case "$RAW_ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $RAW_ARCH" >&2; exit 1 ;;
esac

BINARY_NAME="ormo-agent-${OS}-${ARCH}"

if [ -n "$BASE_URL" ]; then
  DOWNLOAD_URL="${BASE_URL%/}/${BINARY_NAME}"
else
  DOWNLOAD_URL="https://github.com/${REPO}/releases/latest/download/${BINARY_NAME}"
fi

if [ "$(id -u)" -eq 0 ]; then
  INSTALL_DIR="/usr/local/bin"
else
  INSTALL_DIR="${HOME}/.local/bin"
fi

mkdir -p "$INSTALL_DIR"
TARGET="${INSTALL_DIR}/ormo-agent"
TMP_FILE="${TARGET}.tmp.$$"

echo "==> Installing ormo-agent (${OS}/${ARCH}) to ${TARGET}"
echo "==> Downloading ${DOWNLOAD_URL}"
curl -fsSL "$DOWNLOAD_URL" -o "$TMP_FILE"

# Check the download against the release's published SHA-256 before running it.
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SUM=$(sha256sum "$TMP_FILE" | cut -d ' ' -f 1)
else
  ACTUAL_SUM=$(shasum -a 256 "$TMP_FILE" | cut -d ' ' -f 1)
fi
if [ -n "$BASE_URL" ]; then
  EXPECTED_SUM=$(curl -fsSL "${BASE_URL%/}/${BINARY_NAME}.sha256" 2>/dev/null | cut -d ' ' -f 1) || EXPECTED_SUM=""
else
  EXPECTED_SUM=$(curl -fsSL "https://github.com/${REPO}/releases/latest/download/checksums.txt" |
    awk -v name="$BINARY_NAME" '$2 == name { print $1 }')
fi
if [ -z "$EXPECTED_SUM" ]; then
  if [ -n "$BASE_URL" ]; then
    echo "==> Warning: no checksum published at ${BASE_URL}; skipping verification" >&2
  else
    rm -f "$TMP_FILE"
    echo "Couldn't find a checksum for ${BINARY_NAME} in the release" >&2
    exit 1
  fi
elif [ "$ACTUAL_SUM" != "$EXPECTED_SUM" ]; then
  rm -f "$TMP_FILE"
  echo "Checksum mismatch for ${BINARY_NAME}: download is corrupt or has been tampered with" >&2
  exit 1
else
  echo "==> Checksum verified"
fi
chmod +x "$TMP_FILE"

# Place the new binary first, then cleanly replace any pre-existing service unit
# (even if a prior install ran from a different path such as ~/ormo-agent).
mv "$TMP_FILE" "$TARGET"

# Swap the one-time install code for this machine's agent token. Done after the download
# so a failed download doesn't burn the code.
if [ -z "$TOKEN" ]; then
  REDEEM_URL="${ENDPOINT%/v1/ingest}/v1/install/redeem"
  echo "==> Exchanging install code"
  RESPONSE=$(curl -sS -X POST "$REDEEM_URL" -H "Content-Type: application/json" \
    -d "{\"code\":\"${CODE}\"}" -w '\n%{http_code}') || {
    echo "Couldn't reach ${REDEEM_URL}" >&2
    exit 1
  }
  STATUS=$(printf '%s' "$RESPONSE" | tail -n 1)
  BODY=$(printf '%s' "$RESPONSE" | sed '$d')
  if [ "$STATUS" != "200" ]; then
    MESSAGE=$(printf '%s' "$BODY" | sed -n 's/.*"error":"\([^"]*\)".*/\1/p')
    echo "Install code rejected: ${MESSAGE:-HTTP $STATUS}" >&2
    exit 1
  fi
  TOKEN=$(printf '%s' "$BODY" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
  if [ -z "$TOKEN" ]; then
    echo "Unexpected response from ${REDEEM_URL}" >&2
    exit 1
  fi
fi

if [ "$NO_SERVICE" = "0" ]; then
  "$TARGET" --service stop >/dev/null 2>&1 || true
  "$TARGET" --service uninstall >/dev/null 2>&1 || true
  echo "==> Registering background service..."
  "$TARGET" --endpoint "$ENDPOINT" --token "$TOKEN" --interval "$INTERVAL" --service install
  "$TARGET" --service start
  echo "==> ormo-agent installed and running in the background!"
else
  echo "==> Installed binary at ${TARGET} (--no-service set)."
  if [ -n "$CODE" ]; then
    # The token only exists on this machine; show the command to start the agent with it.
    echo "==> Start the agent with:"
    echo "    ${TARGET} --endpoint ${ENDPOINT} --token ${TOKEN} --interval ${INTERVAL}"
    echo "    Keep this token private: anyone with it can send data as this machine."
  fi
fi
