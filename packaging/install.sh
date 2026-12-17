#!/usr/bin/env bash
set -euo pipefail

# databricks-mcp-proxy Installer Script
# Usage:
#   curl -sSL https://raw.githubusercontent.com/armckinney/databricks-mcp-proxy/main/packaging/install.sh | bash
# Optional env vars:
#   VERSION=0.1.0        Pin a specific release version (default: latest)
#   INSTALL_DIR=/path    Override install directory (default: /usr/local/bin, fallback ~/.local/bin)

REPO="armckinney/databricks-mcp-proxy"
BINARY="databricks-mcp-proxy"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "${ARCH}" in
  x86_64|amd64)
    ARCH="amd64"
    ;;
  aarch64|arm64)
    ARCH="arm64"
    ;;
  *)
    echo "Error: Unsupported architecture: ${ARCH}" >&2
    exit 1
    ;;
esac

case "${OS}" in
  linux)
    FORMAT="tar.gz"
    ;;
  darwin)
    FORMAT="tar.gz"
    ;;
  mingw*|msys*|cygwin*)
    OS="windows"
    FORMAT="zip"
    ;;
  *)
    echo "Error: Unsupported operating system: ${OS}" >&2
    exit 1
    ;;
esac

if [ -n "${VERSION:-}" ]; then
  TAG="v${VERSION#v}"
else
  echo "Detecting latest release for ${REPO}..."
  EFFECTIVE_URL="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
  TAG="${EFFECTIVE_URL##*/}"
  if [ -z "${TAG}" ] || [ "${TAG}" = "latest" ] || [ "${TAG}" = "releases" ]; then
    echo "Error: Unable to resolve latest release tag from ${EFFECTIVE_URL}" >&2
    exit 1
  fi
fi

CLEAN_VERSION="${TAG#v}"
FILENAME="${BINARY}_${CLEAN_VERSION}_${OS}_${ARCH}.${FORMAT}"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "Downloading ${BINARY} v${CLEAN_VERSION} for ${OS}/${ARCH}..."
curl -fsSL "${BASE_URL}/${FILENAME}" -o "${TMP_DIR}/${FILENAME}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

verify_checksum() {
  local expected actual
  expected="$(awk -v f="${FILENAME}" '$2 == f {print $1}' "${TMP_DIR}/checksums.txt")"
  if [ -z "${expected}" ]; then
    echo "Error: Checksum entry for ${FILENAME} not found in checksums.txt" >&2
    exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "${TMP_DIR}/${FILENAME}" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "${TMP_DIR}/${FILENAME}" | awk '{print $1}')"
  else
    echo "Warning: Neither sha256sum nor shasum found; skipping checksum verification." >&2
    return 0
  fi
  if [ "${actual}" != "${expected}" ]; then
    echo "Error: SHA256 mismatch for ${FILENAME} (expected ${expected}, got ${actual})" >&2
    exit 1
  fi
}

verify_checksum

cd "${TMP_DIR}"
if [ "${FORMAT}" = "tar.gz" ]; then
  tar -xzf "${FILENAME}"
else
  unzip -q "${FILENAME}"
fi

BIN_NAME="${BINARY}"
if [ "${OS}" = "windows" ]; then
  BIN_NAME="${BINARY}.exe"
fi

if [ -n "${INSTALL_DIR:-}" ]; then
  TARGET_DIR="${INSTALL_DIR}"
elif [ -w "/usr/local/bin" ]; then
  TARGET_DIR="/usr/local/bin"
else
  TARGET_DIR="${HOME}/.local/bin"
fi

mkdir -p "${TARGET_DIR}"
echo "Installing ${BIN_NAME} to ${TARGET_DIR}..."
install -m 0755 "${TMP_DIR}/${BIN_NAME}" "${TARGET_DIR}/${BIN_NAME}"

echo "✓ Successfully installed ${BINARY} v${CLEAN_VERSION} to ${TARGET_DIR}/${BIN_NAME}"
if ! command -v "${BINARY}" >/dev/null 2>&1; then
  echo "Note: Ensure ${TARGET_DIR} is on your PATH."
fi
echo "Run '${BINARY} --help' to get started."
