#!/bin/sh
# TraceSlice Agent Tracing installer for macOS and Linux.
#
# Usage:
#   curl -fsSL https://www.traceslice.com/install.sh | sh
#   curl -fsSL https://www.traceslice.com/install.sh | TRACESLICE_VERSION=v0.1.0 sh
#   curl -fsSL https://www.traceslice.com/install.sh | TRACESLICE_INSTALL_DIR=/custom/bin sh
#
# Wrapped in main() so a partial download over curl | sh never runs incomplete logic.

set -eu

REPO="traceslice/traceslice-agent-tracing"
BIN_NAME="traceslice-agent-tracing"
TMP_DIR=""

log() {
    printf '%s\n' "$*"
}

warn() {
    printf 'Warning: %s\n' "$*" >&2
}

die() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

cleanup() {
    if [ -n "${TMP_DIR:-}" ] && [ -d "${TMP_DIR}" ]; then
        rm -rf "${TMP_DIR}"
    fi
}

has_cmd() {
    command -v "$1" >/dev/null 2>&1
}

detect_os() {
    _os="$(uname -s 2>/dev/null || true)"
    case "${_os}" in
        Darwin) printf '%s' "darwin" ;;
        Linux)  printf '%s' "linux" ;;
        *)
            die "Unsupported operating system: '${_os:-unknown}'. Supported platforms: macOS (darwin) and Linux. For Windows, use scripts/install.ps1."
            ;;
    esac
}

detect_arch() {
    _arch="$(uname -m 2>/dev/null || true)"
    case "${_arch}" in
        arm64|aarch64) printf '%s' "arm64" ;;
        x86_64|amd64)  printf '%s' "amd64" ;;
        *)
            die "Unsupported CPU architecture: '${_arch:-unknown}'. Supported architectures: arm64 (aarch64) and amd64 (x86_64)."
            ;;
    esac
}

download_file() {
    _url="$1"
    _dest="$2"
    if has_cmd curl; then
        if ! curl -fsSL --proto '=https' --tlsv1.2 -o "${_dest}" "${_url}"; then
            return 1
        fi
    elif has_cmd wget; then
        if ! wget -q --https-only -O "${_dest}" "${_url}"; then
            return 1
        fi
    else
        die "Neither 'curl' nor 'wget' is installed. Please install curl and try again."
    fi
}

download_file_any_scheme() {
    _url="$1"
    _dest="$2"
    case "${_url}" in
        https://*)
            download_file "${_url}" "${_dest}"
            ;;
        http://127.0.0.1:*|http://localhost:*|file://*)
            # Allow local loopback / file URLs only when TRACESLICE_DOWNLOAD_BASE_URL is explicitly overridden for testing.
            if has_cmd curl; then
                curl -fsSL -o "${_dest}" "${_url}"
            elif has_cmd wget; then
                wget -q -O "${_dest}" "${_url}"
            else
                die "Neither 'curl' nor 'wget' is installed."
            fi
            ;;
        *)
            die "Refusing non-HTTPS download URL: ${_url}"
            ;;
    esac
}

resolve_latest_tag() {
    _latest_url="https://github.com/${REPO}/releases/latest"
    _tag=""

    if has_cmd curl; then
        _effective="$(curl -fsSL --proto '=https' --tlsv1.2 -o /dev/null -w '%{url_effective}' "${_latest_url}" 2>/dev/null || true)"
        case "${_effective}" in
            */releases/tag/*)
                _tag="${_effective##*/releases/tag/}"
                _tag="${_tag%%\?*}"
                _tag="${_tag%%\#*}"
                ;;
        esac
    fi

    if [ -z "${_tag}" ]; then
        _api_url="https://api.github.com/repos/${REPO}/releases/latest"
        _api_file="${TMP_DIR}/latest.json"
        if download_file "${_api_url}" "${_api_file}" 2>/dev/null; then
            _tag="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${_api_file}" | head -n 1)"
        fi
    fi

    if [ -z "${_tag}" ]; then
        die "Failed to resolve the latest release version from GitHub (${_latest_url}). Check your network connection or set TRACESLICE_VERSION=vX.Y.Z."
    fi

    printf '%s' "${_tag}"
}

compute_sha256() {
    _file="$1"
    if has_cmd sha256sum; then
        sha256sum "${_file}" | awk '{print $1}'
    elif has_cmd shasum; then
        shasum -a 256 "${_file}" | awk '{print $1}'
    else
        die "Neither 'sha256sum' nor 'shasum' is available to verify the downloaded archive."
    fi
}

verify_checksum() {
    _archive_path="$1"
    _archive_name="$2"
    _checksums_path="$3"

    _expected="$(awk -v name="${_archive_name}" '
        {
            f = $2
            sub(/^\*/, "", f)
            if (f == name) {
                print $1
                exit
            }
        }
    ' "${_checksums_path}")"

    if [ -z "${_expected}" ]; then
        die "Checksum entry for '${_archive_name}' not found in checksums.txt. Aborting without modifying existing installation."
    fi

    _actual="$(compute_sha256 "${_archive_path}")"
    if [ "${_actual}" != "${_expected}" ]; then
        die "SHA256 checksum mismatch for '${_archive_name}'!
  Expected: ${_expected}
  Actual:   ${_actual}
Aborting without modifying existing installation."
    fi
}

path_contains_dir() {
    _dir="$1"
    case ":${PATH:-}:" in
        *":${_dir}:"*) return 0 ;;
        *) return 1 ;;
    esac
}

print_path_hint() {
    _dir="$1"
    _shell_name="$(basename "${SHELL:-sh}")"
    log ""
    log "Note: '${_dir}' is not currently in your PATH."
    case "${_shell_name}" in
        zsh)
            log "Add it to ~/.zshrc:"
            log "  echo 'export PATH=\"${_dir}:\$PATH\"' >> ~/.zshrc"
            log "  source ~/.zshrc"
            ;;
        bash)
            log "Add it to ~/.bashrc (or ~/.bash_profile on macOS):"
            log "  echo 'export PATH=\"${_dir}:\$PATH\"' >> ~/.bashrc"
            log "  source ~/.bashrc"
            ;;
        fish)
            log "Add it to your fish PATH:"
            log "  fish_add_path \"${_dir}\""
            ;;
        *)
            log "Add it to ~/.profile:"
            log "  echo 'export PATH=\"${_dir}:\$PATH\"' >> ~/.profile"
            log "  export PATH=\"${_dir}:\$PATH\""
            ;;
    esac
    log ""
    log "Or run directly using the full path:"
    log "  \"${_dir}/${BIN_NAME}\" --version"
}

main() {
    if ! has_cmd tar; then
        die "'tar' is required to extract the release archive."
    fi

    OS="$(detect_os)"
    ARCH="$(detect_arch)"

    if [ -n "${TRACESLICE_INSTALL_DIR:-}" ]; then
        INSTALL_DIR="${TRACESLICE_INSTALL_DIR}"
    else
        if [ -z "${HOME:-}" ]; then
            die "HOME is not set. Please set TRACESLICE_INSTALL_DIR to specify an installation directory."
        fi
        INSTALL_DIR="${HOME}/.local/bin"
    fi

    TMP_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t traceslice-install)"
    trap cleanup EXIT INT TERM

    if [ -n "${TRACESLICE_VERSION:-}" ]; then
        RAW_VERSION="${TRACESLICE_VERSION}"
    else
        log "Fetching latest ${BIN_NAME} release..."
        RAW_VERSION="$(resolve_latest_tag)"
    fi

    case "${RAW_VERSION}" in
        v*)
            TAG="${RAW_VERSION}"
            VERSION="${RAW_VERSION#v}"
            ;;
        *)
            TAG="v${RAW_VERSION}"
            VERSION="${RAW_VERSION}"
            ;;
    esac

    if [ -z "${VERSION}" ]; then
        die "Invalid TRACESLICE_VERSION: '${RAW_VERSION}'."
    fi

    ARCHIVE_NAME="${BIN_NAME}_${VERSION}_${OS}_${ARCH}.tar.gz"
    BASE_URL="${TRACESLICE_DOWNLOAD_BASE_URL:-https://github.com/${REPO}/releases/download}"
    BASE_URL="${BASE_URL%/}"
    ARCHIVE_URL="${BASE_URL}/${TAG}/${ARCHIVE_NAME}"
    CHECKSUMS_URL="${BASE_URL}/${TAG}/checksums.txt"

    ARCHIVE_PATH="${TMP_DIR}/${ARCHIVE_NAME}"
    CHECKSUMS_PATH="${TMP_DIR}/checksums.txt"

    log "Downloading ${BIN_NAME} ${TAG} (${OS}/${ARCH})..."
    if ! download_file_any_scheme "${ARCHIVE_URL}" "${ARCHIVE_PATH}"; then
        die "Failed to download ${ARCHIVE_URL}. Please verify that version '${TAG}' exists and your network can reach GitHub Releases."
    fi

    log "Downloading checksums.txt..."
    if ! download_file_any_scheme "${CHECKSUMS_URL}" "${CHECKSUMS_PATH}"; then
        die "Failed to download ${CHECKSUMS_URL}. Aborting without modifying existing installation."
    fi

    log "Verifying SHA256 checksum..."
    verify_checksum "${ARCHIVE_PATH}" "${ARCHIVE_NAME}" "${CHECKSUMS_PATH}"

    EXTRACT_DIR="${TMP_DIR}/extract"
    mkdir -p "${EXTRACT_DIR}"
    if ! tar -xzf "${ARCHIVE_PATH}" -C "${EXTRACT_DIR}"; then
        die "Failed to extract ${ARCHIVE_NAME}."
    fi

    EXTRACTED_BIN="${EXTRACT_DIR}/${BIN_NAME}"
    if [ ! -f "${EXTRACTED_BIN}" ]; then
        die "Expected binary '${BIN_NAME}' was not found inside ${ARCHIVE_NAME}."
    fi

    if ! mkdir -p "${INSTALL_DIR}" 2>/dev/null; then
        die "Cannot create installation directory '${INSTALL_DIR}'. Check permissions or set TRACESLICE_INSTALL_DIR to a writable directory."
    fi
    if [ ! -w "${INSTALL_DIR}" ]; then
        die "Installation directory '${INSTALL_DIR}' is not writable. Check permissions or set TRACESLICE_INSTALL_DIR to a writable directory."
    fi

    TARGET_BIN="${INSTALL_DIR}/${BIN_NAME}"
    STAGED_BIN="${INSTALL_DIR}/.${BIN_NAME}.tmp.$$"

    if ! cp "${EXTRACTED_BIN}" "${STAGED_BIN}"; then
        rm -f "${STAGED_BIN}"
        die "Failed to copy binary into '${INSTALL_DIR}'."
    fi
    chmod 755 "${STAGED_BIN}"

    if ! mv -f "${STAGED_BIN}" "${TARGET_BIN}"; then
        rm -f "${STAGED_BIN}"
        die "Failed to replace '${TARGET_BIN}'."
    fi

    log ""
    log "Successfully installed ${BIN_NAME} to ${TARGET_BIN}"
    log ""
    "${TARGET_BIN}" --version || true

    if ! path_contains_dir "${INSTALL_DIR}"; then
        print_path_hint "${INSTALL_DIR}"
    fi

    log ""
    log "Next steps — connect your AI agent and verify setup:"
    log "  ${BIN_NAME} connect codex \\"
    log "    --endpoint https://<your-traceslice-host>:4318 \\"
    log "    --api-key <your-write-api-key>"
    log ""
    log "  ${BIN_NAME} doctor"
}

main "$@"
