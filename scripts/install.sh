#!/bin/sh
# TraceSlice Agent Tracing installer for macOS and Linux.
#
# Usage:
#   # Install or upgrade CLI only:
#   curl -fsSL https://dl.traceslice.com/install.sh | sh
#
#   # Install and connect an agent (interactive setup):
#   curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex
#
#   # Install and connect an agent (non-interactive, one-line copy/paste):
#   curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex --api-key <your-write-api-key>
#
#   # Pin version or custom directory:
#   curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_VERSION=v0.0.1 sh
#   curl -fsSL https://dl.traceslice.com/install.sh | TRACESLICE_INSTALL_DIR=/custom/bin sh
#
# Wrapped in main() so a partial download over curl | sh never runs incomplete logic.

set -eu

REPO="traceslice/traceslice-agent-tracing"
BIN_NAME="traceslice-agent-tracing"
DEFAULT_ENDPOINT="https://cloud.traceslice.com"
CDN_BASE_URL="https://dl.traceslice.com/agent-tracing"
GITHUB_DOWNLOAD_BASE_URL="https://github.com/${REPO}/releases/download"
TMP_DIR=""
TTY_ECHO_DISABLED=0
C_RESET=""
C_BOLD=""
C_GREEN=""
C_YELLOW=""
C_RED=""

init_colors() {
    if [ -t 1 ] && [ -t 2 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-}" != "dumb" ]; then
        _esc="$(printf '\033')"
        C_RESET="${_esc}[0m"
        C_BOLD="${_esc}[1m"
        C_GREEN="${_esc}[32m"
        C_YELLOW="${_esc}[33m"
        C_RED="${_esc}[31m"
    fi
}

log() {
    printf '%s\n' "$*"
}

log_step() {
    printf '\n%s%s%s\n' "${C_BOLD}" "$*" "${C_RESET}"
}

log_ok() {
    printf '  %s✓%s %s\n' "${C_GREEN}" "${C_RESET}" "$*"
}

log_success() {
    printf '%s%s✓ %s%s\n' "${C_BOLD}" "${C_GREEN}" "$*" "${C_RESET}"
}

log_fail() {
    printf '%s%s✗ %s%s\n' "${C_BOLD}" "${C_RED}" "$*" "${C_RESET}" >&2
}

warn() {
    printf '%sWarning:%s %s\n' "${C_YELLOW}" "${C_RESET}" "$*" >&2
}

die() {
    printf '\n%s%s✗ Installation failed:%s %s\n' "${C_BOLD}" "${C_RED}" "${C_RESET}" "$*" >&2
    exit 1
}

cleanup() {
    if [ "${TTY_ECHO_DISABLED:-0}" -eq 1 ] && has_cmd stty; then
        stty echo </dev/tty 2>/dev/null || true
        TTY_ECHO_DISABLED=0
    fi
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
    _tag=""
    _cdn_latest_url="${CDN_BASE_URL}/latest.txt"
    _latest_file="${TMP_DIR}/latest.txt"

    if [ -n "${TRACESLICE_DOWNLOAD_BASE_URL:-}" ]; then
        _custom_latest_url="${TRACESLICE_DOWNLOAD_BASE_URL%/}/latest.txt"
        if download_file_any_scheme "${_custom_latest_url}" "${_latest_file}" 2>/dev/null; then
            _tag="$(tr -d '\r\n[:space:]' < "${_latest_file}")"
        fi
    else
        if download_file "${_cdn_latest_url}" "${_latest_file}" 2>/dev/null; then
            _tag="$(tr -d '\r\n[:space:]' < "${_latest_file}")"
        fi
    fi

    if [ -z "${_tag}" ]; then
        _latest_url="https://github.com/${REPO}/releases/latest"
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
    fi

    if [ -z "${_tag}" ]; then
        _api_url="https://api.github.com/repos/${REPO}/releases/latest"
        _api_file="${TMP_DIR}/latest.json"
        if download_file "${_api_url}" "${_api_file}" 2>/dev/null; then
            _tag="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${_api_file}" | head -n 1)"
        fi
    fi

    if [ -z "${_tag}" ]; then
        die "Failed to resolve the latest release version from ${_cdn_latest_url} or GitHub. Check your network connection or set TRACESLICE_VERSION=vX.Y.Z."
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

read_existing_config_field() {
    _field="$1"
    _cfg_dir="${TRACESLICE_CONFIG_DIR:-${HOME}/.traceslice}"
    _cfg_file="${_cfg_dir}/config.json"
    if [ ! -f "${_cfg_file}" ]; then
        return 0
    fi
    sed -n "s/^[[:space:]]*\"${_field}\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "${_cfg_file}" | head -n 1
}

prompt_tty_secret() {
    _prompt="$1"
    _val=""
    printf '%s' "${_prompt}" >/dev/tty
    if has_cmd stty; then
        stty -echo </dev/tty 2>/dev/null || true
        TTY_ECHO_DISABLED=1
    fi
    if ! IFS= read -r _val </dev/tty; then
        _val=""
    fi
    if has_cmd stty; then
        stty echo </dev/tty 2>/dev/null || true
        TTY_ECHO_DISABLED=0
    fi
    printf '\n' >/dev/tty
    printf '%s' "${_val}"
}

prompt_tty_line() {
    _prompt="$1"
    _val=""
    printf '%s' "${_prompt}" >/dev/tty
    if ! IFS= read -r _val </dev/tty; then
        _val=""
    fi
    printf '%s' "${_val}"
}

run_connect_flow() {
    _bin="$1"
    _agent="$2"
    shift 2

    _has_api_key_flag=0
    _has_endpoint_flag=0
    for _arg in "$@"; do
        case "${_arg}" in
            --api-key|--api-key=*|-api-key|-api-key=*)
                _has_api_key_flag=1
                ;;
            --endpoint|--endpoint=*|-endpoint|-endpoint=*)
                _has_endpoint_flag=1
                ;;
        esac
    done

    _existing_key="$(read_existing_config_field "api_key")"
    _existing_ep="$(read_existing_config_field "endpoint")"
    _default_ep="${_existing_ep:-${DEFAULT_ENDPOINT}}"

    _env_key="${TRACESLICE_API_KEY:-}"
    _env_ep="${TRACESLICE_OTLP_ENDPOINT:-}"

    _final_key=""
    _final_ep=""
    _interactive=0

    if [ "${_has_api_key_flag}" -eq 0 ] && [ -z "${_env_key}" ]; then
        if [ -n "${_existing_key}" ]; then
            log "  Reusing existing TraceSlice credentials from ${TRACESLICE_CONFIG_DIR:-${HOME}/.traceslice}/config.json."
        elif (: </dev/tty >/dev/tty) 2>/dev/null; then
            _interactive=1
            log "  Configuring TraceSlice for agent '${_agent}'..."
            _final_key="$(prompt_tty_secret "  TraceSlice API Key: ")"
            if [ -z "${_final_key}" ]; then
                printf '\n' >&2
                log_fail "Setup incomplete: ${BIN_NAME} was installed to ${_bin}, but API Key is required."
                printf '  Retry connecting:\n' >&2
                printf '    "%s" connect %s --api-key <your-write-api-key>\n' "${_bin}" "${_agent}" >&2
                return 1
            fi
        else
            printf '\n' >&2
            log_fail "Setup incomplete: ${BIN_NAME} was installed to ${_bin}, but API Key is required in non-interactive mode."
            printf '  Re-run with --api-key <key>, set TRACESLICE_API_KEY, or run:\n' >&2
            printf '    "%s" connect %s --api-key <your-write-api-key>\n' "${_bin}" "${_agent}" >&2
            return 1
        fi
    elif [ "${_has_api_key_flag}" -eq 0 ] && [ -n "${_env_key}" ]; then
        _final_key="${_env_key}"
    fi

    if [ "${_has_endpoint_flag}" -eq 0 ] && [ -z "${_env_ep}" ] && [ "${_interactive}" -eq 1 ]; then
        _input_ep="$(prompt_tty_line "  TraceSlice Endpoint [${_default_ep}]: ")"
        if [ -n "${_input_ep}" ]; then
            _final_ep="${_input_ep}"
        fi
    elif [ "${_has_endpoint_flag}" -eq 0 ] && [ -n "${_env_ep}" ]; then
        _final_ep="${_env_ep}"
    fi

    if [ -n "${_final_key}" ]; then
        set -- "$@" --api-key "${_final_key}"
    fi
    if [ -n "${_final_ep}" ]; then
        set -- "$@" --endpoint "${_final_ep}"
    fi

    if "${_bin}" connect "${_agent}" "$@"; then
        return 0
    else
        _rc=$?
        printf '\n' >&2
        log_fail "Setup incomplete: ${BIN_NAME} was installed to ${_bin}, but connecting '${_agent}' failed (exit code ${_rc})."
        printf '  Retry connecting:\n' >&2
        printf '    "%s" connect %s --api-key <your-write-api-key>\n' "${_bin}" "${_agent}" >&2
        printf '  Or run diagnostics:\n' >&2
        printf '    "%s" doctor\n' "${_bin}" >&2
        return "${_rc}"
    fi
}

main() {
    init_colors

    CONNECT_AGENT=""
    if [ "$#" -gt 0 ]; then
        case "$1" in
            connect)
                shift
                if [ "$#" -eq 0 ]; then
                    die "Missing agent name after 'connect'. Example: curl -fsSL https://dl.traceslice.com/install.sh | sh -s -- codex"
                fi
                CONNECT_AGENT="$1"
                shift
                ;;
            -*)
                die "Expected an agent name as the first argument (e.g. 'codex', 'claude-code'). Got: '$1'"
                ;;
            *)
                CONNECT_AGENT="$1"
                shift
                ;;
        esac
    elif [ -n "${TRACESLICE_AGENT:-}" ]; then
        CONNECT_AGENT="${TRACESLICE_AGENT}"
    fi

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

    if [ -n "${CONNECT_AGENT}" ]; then
        TOTAL_STEPS=2
    else
        TOTAL_STEPS=1
    fi

    log_step "[1/${TOTAL_STEPS}] Installing ${BIN_NAME} (${OS}/${ARCH})..."

    if [ -n "${TRACESLICE_VERSION:-}" ]; then
        RAW_VERSION="${TRACESLICE_VERSION}"
    else
        log "  Fetching latest release..."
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
    ARCHIVE_PATH="${TMP_DIR}/${ARCHIVE_NAME}"
    CHECKSUMS_PATH="${TMP_DIR}/checksums.txt"

    if [ -n "${TRACESLICE_DOWNLOAD_BASE_URL:-}" ]; then
        BASE_URL="${TRACESLICE_DOWNLOAD_BASE_URL%/}"
        ARCHIVE_URL="${BASE_URL}/${TAG}/${ARCHIVE_NAME}"
        CHECKSUMS_URL="${BASE_URL}/${TAG}/checksums.txt"

        log "  Downloading ${BIN_NAME} ${TAG} (${OS}/${ARCH})..."
        if ! download_file_any_scheme "${ARCHIVE_URL}" "${ARCHIVE_PATH}"; then
            die "Failed to download ${ARCHIVE_URL}. Please verify that version '${TAG}' exists and is reachable."
        fi

        log "  Downloading checksums.txt..."
        if ! download_file_any_scheme "${CHECKSUMS_URL}" "${CHECKSUMS_PATH}"; then
            die "Failed to download ${CHECKSUMS_URL}. Aborting without modifying existing installation."
        fi
    else
        PRIMARY_ARCHIVE_URL="${CDN_BASE_URL}/${TAG}/${ARCHIVE_NAME}"
        PRIMARY_CHECKSUMS_URL="${CDN_BASE_URL}/${TAG}/checksums.txt"
        FALLBACK_ARCHIVE_URL="${GITHUB_DOWNLOAD_BASE_URL}/${TAG}/${ARCHIVE_NAME}"
        FALLBACK_CHECKSUMS_URL="${GITHUB_DOWNLOAD_BASE_URL}/${TAG}/checksums.txt"

        log "  Downloading ${BIN_NAME} ${TAG} (${OS}/${ARCH})..."
        if download_file "${PRIMARY_ARCHIVE_URL}" "${ARCHIVE_PATH}" 2>/dev/null; then
            log "  Downloading checksums.txt..."
            if ! download_file "${PRIMARY_CHECKSUMS_URL}" "${CHECKSUMS_PATH}" 2>/dev/null; then
                warn "Failed to download checksums.txt from dl.traceslice.com, falling back to GitHub Releases..."
                if ! download_file "${FALLBACK_CHECKSUMS_URL}" "${CHECKSUMS_PATH}"; then
                    die "Failed to download ${FALLBACK_CHECKSUMS_URL}. Aborting without modifying existing installation."
                fi
            fi
        else
            warn "Failed to download from dl.traceslice.com, falling back to GitHub Releases..."
            if ! download_file "${FALLBACK_ARCHIVE_URL}" "${ARCHIVE_PATH}"; then
                die "Failed to download ${BIN_NAME} ${TAG} from dl.traceslice.com or GitHub Releases. Please verify that version '${TAG}' exists and check your network."
            fi
            log "  Downloading checksums.txt..."
            if ! download_file "${FALLBACK_CHECKSUMS_URL}" "${CHECKSUMS_PATH}"; then
                die "Failed to download ${FALLBACK_CHECKSUMS_URL}. Aborting without modifying existing installation."
            fi
        fi
    fi

    log "  Verifying SHA256 checksum..."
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

    INSTALLED_VERSION="$("${TARGET_BIN}" --version 2>/dev/null | head -n 1 || true)"
    log_ok "Installed ${INSTALLED_VERSION:-${BIN_NAME} ${TAG}} to ${TARGET_BIN}"

    NEED_PATH_HINT=0
    if ! path_contains_dir "${INSTALL_DIR}"; then
        NEED_PATH_HINT=1
    fi

    if [ -n "${CONNECT_AGENT}" ]; then
        log_step "[2/${TOTAL_STEPS}] Connecting ${CONNECT_AGENT}..."
        if run_connect_flow "${TARGET_BIN}" "${CONNECT_AGENT}" "$@"; then
            log ""
            log_success "Setup complete! '${CONNECT_AGENT}' is now connected to TraceSlice."
            log "  Start a new ${CONNECT_AGENT} session to begin capturing traces."
            if [ "${NEED_PATH_HINT}" -eq 1 ]; then
                print_path_hint "${INSTALL_DIR}"
            fi
        else
            _connect_rc=$?
            if [ "${NEED_PATH_HINT}" -eq 1 ]; then
                print_path_hint "${INSTALL_DIR}"
            fi
            exit "${_connect_rc}"
        fi
    else
        log ""
        log_success "Installation complete! ${BIN_NAME} is ready."
        if [ "${NEED_PATH_HINT}" -eq 1 ]; then
            print_path_hint "${INSTALL_DIR}"
        fi
        log ""
        log "Next steps — connect your AI agent and verify setup:"
        log "  ${BIN_NAME} connect codex \\"
        log "    --api-key <your-write-api-key>"
        log ""
        log "  ${BIN_NAME} doctor"
    fi
}

main "$@"
