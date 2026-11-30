#!/bin/bash
#
# Pre-commit hook: run the gosec security scanner over the root module.
#
# Runs `gosec -quiet ./...`, the command `make security` (part of
# verify-all) runs, and fails when gosec reports an issue or cannot run.
# Unlike `make security`, it fails on findings.
#
# gosec skips a file it cannot parse and still exits 0, so the hook first
# checks that every Go file parses (`gofmt -e -l .` exits non-zero on a
# syntax error) and fails if one does not.
#
# When gosec is not installed the check cannot run, so the hook fails with an
# install hint. It never prints SKIPPED and passes.

set -euo pipefail

if ! command -v gosec >/dev/null 2>&1; then
    # A missing tool is a failure: a check that did not run must not pass.
    echo "gosec: not installed, so this check cannot run." >&2
    echo "Install the pinned version with: go install github.com/securego/gosec/v2/cmd/gosec@v2.30.0" >&2
    echo "(the sandbox does this in .schemabounce/pipeline.yaml setup; it lands in \$(go env GOPATH)/bin, which must be on PATH)" >&2
    exit 1
fi

if ! gofmt -e -l . >/dev/null; then
    echo "gosec: a Go file failed to parse (errors above); gosec would skip it, so failing."
    exit 1
fi

exec gosec -quiet ./...
