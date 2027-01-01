#!/usr/bin/env bash
# ==============================================================================
# Instructions for AI agents:
# Specification tests for Cloud Run entrypoint.sh bootstrap script.
# ==============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TARGET_SCRIPT="${SCRIPT_DIR}/../entrypoint.sh"
EXPECTED_SYNC_PY="$(dirname "${TARGET_SCRIPT}")/sync.py"

echo "=== Running Specification Tests for entrypoint.sh ==="

test_syntax_check() {
  echo -n "Testing shell script syntax (bash -n)... "
  bash -n "${TARGET_SCRIPT}"
  echo "PASS"
}

test_executes_uv_run_when_uv_already_installed() {
  echo -n "Testing direct uv run execution when uv is installed... "
  local tmp_dir
  tmp_dir=$(mktemp -d)
  trap "rm -rf '${tmp_dir}'" RETURN

  local uv_calls_file="${tmp_dir}/uv_calls.txt"
  local mock_bin="${tmp_dir}/bin"
  mkdir -p "${mock_bin}"

  cat << 'EOF' > "${mock_bin}/wget"
#!/usr/bin/env bash
echo "FAIL: wget should not be called when uv is already installed" >&2
exit 1
EOF
  chmod +x "${mock_bin}/wget"

  cat << 'EOF' > "${mock_bin}/uv"
#!/usr/bin/env bash
echo "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH:-}" >> "${UV_CALLS_FILE}"
echo "$*" >> "${UV_CALLS_FILE}"
exit 0
EOF
  chmod +x "${mock_bin}/uv"

  PATH="${mock_bin}:${PATH}" \
  UV_CALLS_FILE="${uv_calls_file}" \
  bash "${TARGET_SCRIPT}"

  if ! grep -Fxq "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/google-chrome" "${uv_calls_file}"; then
    echo "FAIL: Expected PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/google-chrome"
    exit 1
  fi

  if ! grep -Fxq "run ${EXPECTED_SYNC_PY}" "${uv_calls_file}"; then
    echo "FAIL: Expected uv run ${EXPECTED_SYNC_PY}"
    exit 1
  fi

  echo "PASS"
}

test_installs_uv_via_wget_when_missing() {
  echo -n "Testing uv installation via wget when missing... "
  local tmp_dir
  tmp_dir=$(mktemp -d)
  trap "rm -rf '${tmp_dir}'" RETURN

  local wget_calls_file="${tmp_dir}/wget_calls.txt"
  local uv_calls_file="${tmp_dir}/uv_calls.txt"
  local fake_home="${tmp_dir}/home"
  local mock_bin="${tmp_dir}/bin"
  mkdir -p "${mock_bin}" "${fake_home}"

  for cmd in bash dirname env sh mkdir chmod cat; do
    ln -s "$(command -v "${cmd}")" "${mock_bin}/${cmd}"
  done

  cat << 'EOF' > "${mock_bin}/wget"
#!/usr/bin/env bash
echo "$*" >> "${WGET_CALLS_FILE}"
cat << 'INSTALLER'
mkdir -p "${UV_INSTALL_DIR}"
cat << 'MOCK_UV' > "${UV_INSTALL_DIR}/uv"
#!/usr/bin/env bash
echo "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH:-}" >> "${UV_CALLS_FILE}"
echo "$*" >> "${UV_CALLS_FILE}"
exit 0
MOCK_UV
chmod +x "${UV_INSTALL_DIR}/uv"
INSTALLER
EOF
  chmod +x "${mock_bin}/wget"

  HOME="${fake_home}" \
  PATH="${mock_bin}" \
  WGET_CALLS_FILE="${wget_calls_file}" \
  UV_CALLS_FILE="${uv_calls_file}" \
  bash "${TARGET_SCRIPT}"

  if ! grep -Fq -- "-qO- https://astral.sh/uv/install.sh" "${wget_calls_file}"; then
    echo "FAIL: Expected wget to fetch uv installer script"
    exit 1
  fi

  if [[ ! -x "${fake_home}/.local/bin/uv" ]]; then
    echo "FAIL: Expected uv binary to be installed under ${fake_home}/.local/bin/uv"
    exit 1
  fi

  if ! grep -Fxq "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/google-chrome" "${uv_calls_file}"; then
    echo "FAIL: Expected PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/google-chrome"
    exit 1
  fi

  if ! grep -Fxq "run ${EXPECTED_SYNC_PY}" "${uv_calls_file}"; then
    echo "FAIL: Expected uv run ${EXPECTED_SYNC_PY}"
    exit 1
  fi

  echo "PASS"
}

test_syntax_check
test_executes_uv_run_when_uv_already_installed
test_installs_uv_via_wget_when_missing

echo "All specification tests for entrypoint script passed successfully!"
