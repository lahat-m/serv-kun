#!/usr/bin/env bash
set -euo pipefail

REPO="lahat-m/serv-kun"
BIN_DIR="/usr/local/bin"
BIN_NAME="serv-kun"

# Detect architecture
ARCH=$(uname -m)
case "$ARCH" in
  x86_64)  ARCH_SUFFIX="linux-amd64" ;;
  aarch64) ARCH_SUFFIX="linux-arm64" ;;
  *)
    echo "Unsupported architecture: $ARCH" >&2
    exit 1
    ;;
esac

# Resolve the release tag. SERV_KUN_VERSION pins one (e.g. v1.4.8).
#
# The tag comes from the redirect github.com/<repo>/releases/latest makes to
# .../releases/tag/<tag>, not from api.github.com: the API allows 60
# unauthenticated requests an hour per IP, and cloud/VPS addresses are shared,
# so it routinely answers 403 and the install died on its very first request.
# The API stays as a fallback only.
LATEST="${SERV_KUN_VERSION:-}"

if [[ -z "$LATEST" ]]; then
  REDIRECT=$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
    "https://github.com/${REPO}/releases/latest" || true)
  case "$REDIRECT" in
    */releases/tag/*) LATEST="${REDIRECT##*/releases/tag/}" ;;
  esac
fi

if [[ -z "$LATEST" ]]; then
  LATEST=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null \
    | grep '"tag_name"' | sed -E 's/.*"([^"]+)".*/\1/' || true)
fi

if [[ -z "$LATEST" ]]; then
  echo "Could not determine the latest serv-kun release." >&2
  echo "Check that this machine can reach https://github.com, or pin a version:" >&2
  echo "  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sudo SERV_KUN_VERSION=v1.4.8 bash" >&2
  exit 1
fi

BASE_URL="https://github.com/${REPO}/releases/download/${LATEST}"
BIN_FILE="serv-kun-${ARCH_SUFFIX}"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

echo "Downloading serv-kun ${LATEST} (${ARCH_SUFFIX})..."
curl -fsSL "${BASE_URL}/${BIN_FILE}" -o "${TMP_DIR}/${BIN_FILE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

echo "Verifying checksum..."
if ! (cd "$TMP_DIR" && grep " ${BIN_FILE}\$" checksums.txt | sha256sum -c -); then
  echo "Checksum verification failed — refusing to install." >&2
  exit 1
fi

install -m 0755 "${TMP_DIR}/${BIN_FILE}" "${BIN_DIR}/${BIN_NAME}"

echo "Installed → ${BIN_DIR}/${BIN_NAME}"
echo "Run: sudo serv-kun --help"
