#!/usr/bin/env bash
# Fast check of what changed (make check): format, vet, lint, unit tests and build, only for the
# parts the changed files touch. Takes seconds to under a minute, never starts a cell; the envtest
# suites skip (make test-pkg runs them). Docs-only changes run nothing.
# Changed = uncommitted changes and untracked files against BASE (default HEAD).
# BASE=origin/main make check covers everything a branch changed.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
BASE=${BASE:-HEAD}
CHANGED=$( { git diff --name-only "$BASE"; git ls-files --others --exclude-standard; } | sort -u)
# Docs never need a check; prompt.md and other files under the code directories still count.
CODE=$(grep -vE '^docs/|^[^/]+\.md$' <<<"$CHANGED" || true)
has() { grep -qE "$1" <<<"$CODE"; }
step() { printf '== %s\n' "$*"; }

if [ -z "$CODE" ]; then echo "check: nothing but docs changed, nothing to run"; exit 0; fi

if has '\.go$|^go\.(mod|sum)$|^(api|catalog|cmd|deploy|internal|test/e2e|test/apps)/'; then
  GOFILES=$(grep -E '\.go$' <<<"$CODE" | while read -r f; do [ -f "$f" ] && echo "$f"; done || true)
  if [ -n "$GOFILES" ]; then
    step gofmt
    BAD=$(gofmt -l $GOFILES)
    [ -z "$BAD" ] || { echo "gofmt needed: $BAD"; exit 1; }
  fi
  step go vet; go vet ./...
  go vet -tags 'e2e dr' ./test/...
  step golangci-lint; golangci-lint run ./...
  step go test; go test ./...
fi

if has '^console/|^api/openapi\.yaml$'; then
  step console
  ( cd console
    if [ ! -d node_modules ] || has '^console/package(-lock)?\.json$'; then npm ci --no-audit --no-fund; fi
    npm run build )
fi

SH=$(grep -E '\.sh$' <<<"$CODE" | while read -r f; do [ -f "$f" ] && echo "$f"; done || true)
for f in $SH; do bash -n "$f"; done
if has '^deploy/lib(_test)?\.sh$'; then step deploy/lib_test.sh; deploy/lib_test.sh; fi

echo "check: ok"
