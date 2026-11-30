#!/bin/bash
#
# Pre-commit hook: report Go files that gofumpt would reformat.
#
# Runs `gofumpt -l .` over the repository, as `make fmt` formats it, and
# fails when gofumpt lists any file. This hook only reports; run
# `gofumpt -w .` (or `make fmt`) to apply the changes.
#
# When gofumpt is not installed the check cannot run, so the hook fails with an
# install hint. It never prints SKIPPED and passes.

set -euo pipefail

if ! command -v gofumpt >/dev/null 2>&1; then
    # A missing tool is a failure: a check that did not run must not pass.
    echo "gofumpt: not installed, so this check cannot run." >&2
    echo "Install the pinned version with: go install mvdan.cc/gofumpt@v0.9.2" >&2
    echo "(the sandbox does this in .schemabounce/pipeline.yaml setup; it lands in \$(go env GOPATH)/bin, which must be on PATH)" >&2
    exit 1
fi

# gofumpt exits non-zero on parse errors; set -e propagates that.
files=$(gofumpt -l .)

if [[ -n "$files" ]]; then
    echo "gofumpt would reformat these files (run: gofumpt -w .):"
    echo "$files"
    exit 1
fi

echo "gofumpt: all Go files are formatted."
