#!/usr/bin/env bash
# Single-entry offline verification gate (L0 + L1 + L2) for agent/cliagent/engine.
# Usage:
#   ./scripts/verify.sh          # Fast inner-loop gate (-race -count=1)
#   ./scripts/verify.sh --strict # Milestone flaky-free gate (-race -count=5)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENGINE_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
STRICT=0

for arg in "$@"; do
  case "$arg" in
    --strict) STRICT=1 ;;
    -h|--help)
      echo "Usage: $0 [--strict]"
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 2
      ;;
  esac
done

cd "${ENGINE_DIR}"

GO_BIN="${GO_BIN:-go}"
if ! "${GO_BIN}" version 2>/dev/null | grep -Eq 'go1\.(2[5-9]|[3-9][0-9])'; then
  CACHED_GO="$(go env GOMODCACHE 2>/dev/null)/golang.org/toolchain@v0.0.1-go1.26.11.linux-amd64/bin/go"
  if [[ -x "${CACHED_GO}" ]]; then
    GO_BIN="${CACHED_GO}"
  else
    export GOTOOLCHAIN=auto
  fi
fi

echo "==> Using toolchain: $("${GO_BIN}" version)"

echo "==> [L0-1] Checking engine/go.mod zero-framework dependencies"
MODULES="$("${GO_BIN}" list -m all | tail -n +2 || true)"
if [[ -n "${MODULES}" ]]; then
  if echo "${MODULES}" | grep -E '(^trpc\.group/trpc-go/trpc-agent-go($| )|trpc\.group/trpc-go/trpc-go|trpc-a2a-go|ag-ui-protocol|sqlite|gorm\.io/)' >/dev/null; then
    echo "FAIL: forbidden module dependency detected in agent/cliagent/engine:" >&2
    echo "${MODULES}" >&2
    exit 1
  fi
fi
echo "PASS: module dependency boundary clean"

echo "==> [L0-2] Checking gofmt"
UNFORMATTED="$(gofmt -l .)"
if [[ -n "${UNFORMATTED}" ]]; then
  echo "FAIL: unformatted Go files detected (run 'gofmt -w .'):" >&2
  echo "${UNFORMATTED}" >&2
  exit 1
fi
echo "PASS: gofmt clean"

echo "==> [L0-3] Running go vet"
"${GO_BIN}" vet ./...
echo "PASS: go vet clean"

if [[ "${STRICT}" -eq 1 ]]; then
  echo "==> [L0+L1+L2] Running strict offline test suite (-race -count=5)"
  "${GO_BIN}" test -race -count=5 ./...
else
  echo "==> [L0+L1+L2] Running offline test suite (-race -count=1)"
  "${GO_BIN}" test -race -count=1 ./...
fi

echo "==> ALL VERIFICATION GATES PASSED"
