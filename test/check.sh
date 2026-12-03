#!/usr/bin/env bash
# Fast check of what changed (make check): format, vet, lint, unit tests and build, only for the
# packages the changed files sit in, never their dependents. Takes seconds, never starts a cell;
# the envtest suites skip (make test-pkg runs them). Docs-only changes run nothing.
# Changed = uncommitted changes and untracked files against BASE (default HEAD).
# BASE=origin/main make check covers everything a branch changed.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
BASE=${BASE:-HEAD}
CHANGED=$( { git diff --name-only --no-renames "$BASE"; git ls-files --others --exclude-standard; } | sort -u)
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
  # Only the packages the changed files sit in (a non-Go file counts for the nearest package
  # above it, e.g. an embedded manifest); dependents are not checked. A go.mod change checks all.
  if has '^go\.(mod|sum)$'; then PKGS=./...; else
    PKGS=$(while read -r f; do
      # Files tested from another package.
      case $f in (test/apps/*|catalog/*) echo ./deploy ;; (deploy/base/*) echo ./internal/cell ;; (api/openapi.yaml) printf "./internal/api\n./internal/agent\n" ;; esac
      d=$(dirname "$f")
      while [ "$d" != . ] && ! compgen -G "$d/*.go" >/dev/null; do d=$(dirname "$d"); done
      [ "$d" = . ] || echo "./$d"
    done <<<"$CODE" | sort -u | grep -v '^\./test/e2e$' || true)
  fi
  if [ -n "$PKGS" ]; then
    step "go vet, golangci-lint, go test: $(echo $PKGS)"
    go vet $PKGS
    golangci-lint run $PKGS
    go test $PKGS
  fi
  if has '^test/e2e/|^go\.(mod|sum)$'; then step go vet e2e; go vet -tags 'e2e dr' ./test/e2e/...; fi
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
