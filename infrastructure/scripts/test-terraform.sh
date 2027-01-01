#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INFRA_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${INFRA_DIR}/.." && pwd)"

# 安全な公式イメージとバージョンの完全固定 (タイポスクワッティング・偽イメージ防止)
TF_IMAGE="docker.io/hashicorp/terraform:1.11.4"

CONTAINER_CLI=""
RUNNER_LABEL=""
if command -v podman &> /dev/null; then
    CONTAINER_CLI="podman"
    RUNNER_LABEL="Rootless Podman"
elif command -v docker &> /dev/null; then
    CONTAINER_CLI="docker"
    RUNNER_LABEL="Docker"
elif command -v terraform &> /dev/null || command -v terraform.exe &> /dev/null; then
    RUNNER_LABEL="Native Terraform CLI"
else
    echo "❌ Error: Neither podman, docker, nor terraform is installed on this host."
    exit 1
fi

echo "========================================================"
echo " Running Terraform Quality Gate via ${RUNNER_LABEL}"
echo " Image:     ${TF_IMAGE}"
echo " Directory: ${INFRA_DIR}"
echo "========================================================"

if [ -n "${CONTAINER_CLI}" ]; then
    echo "▶ 1. Checking HCL2 format (fmt -check)..."
    "${CONTAINER_CLI}" run --rm -v "${REPO_ROOT}:/workspace:ro" -w /workspace/infrastructure "${TF_IMAGE}" fmt -check

    echo "▶ 2. Initializing stateless provider schema (init -backend=false)..."
    "${CONTAINER_CLI}" run --rm -v "${REPO_ROOT}:/workspace" -w /workspace/infrastructure "${TF_IMAGE}" init -backend=false -no-color

    echo "▶ 3. Validating provider schema & syntax (validate)..."
    "${CONTAINER_CLI}" run --rm -v "${REPO_ROOT}:/workspace" -w /workspace/infrastructure "${TF_IMAGE}" validate -no-color

    echo "▶ 4. Running native unit assertions (test)..."
    "${CONTAINER_CLI}" run --rm -v "${REPO_ROOT}:/workspace" -w /workspace/infrastructure "${TF_IMAGE}" test -no-color "$@"
else
    TF_CMD="terraform"
    if ! command -v terraform &> /dev/null; then
        TF_CMD="terraform.exe"
    fi
    echo "ℹ️ Container runtime not found; running via host native Terraform CLI (${TF_CMD})."
    cd "${INFRA_DIR}"

    echo "▶ 1. Checking HCL2 format (fmt -check)..."
    "${TF_CMD}" fmt -check

    echo "▶ 2. Initializing stateless provider schema (init -backend=false)..."
    "${TF_CMD}" init -backend=false -no-color

    echo "▶ 3. Validating provider schema & syntax (validate)..."
    "${TF_CMD}" validate -no-color

    echo "▶ 4. Running native unit assertions (test)..."
    "${TF_CMD}" test -no-color "$@"
fi

echo "========================================================"
echo "✅ All Terraform Tests PASSED Successfully!"
echo "========================================================"
