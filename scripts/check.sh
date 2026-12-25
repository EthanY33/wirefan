#!/bin/bash
# Every check a change has to pass before it can merge. CI runs this on each PR,
# and .claude/hooks/on-stop.sh runs it whenever Claude finishes a turn in a cloud
# session, so keep it fast.
#
# Left to CI: the one test that -short skips, which holds a connection open for
# 65 seconds, govulncheck, which a new advisory can fail with no change here, and
# the shellcheck step, because not every machine has it. The systemd-unit job is
# left to CI too, because it installs a service as root. So is the demo page in a
# real Chrome, which not every machine has. After changing web/ or clients/js/src,
# run that one yourself:
#   go build ./cmd/wirefan
#   WIREFAN_BROWSER_TEST=1 npm --prefix clients/js test -- test/demo-page.test.ts
cd "$(dirname "$0")/.." || exit 1
export NO_COLOR=1 # color codes would eat the space the Stop hook has for errors

failed=()
check() {
  echo "== $1"
  "${@:2}" || failed+=("$1")
}

# Checks copies without carriage returns, because tidy writes LF and a clone on
# Windows can have CRLF.
tidy() {
  mkdir -p bin
  for f in mod sum; do tr -d '\r' < "go.$f" > "bin/tidy.$f"; done
  go mod tidy -diff -modfile=bin/tidy.mod
}

# Keep the version the same as in .github/workflows/ci.yml.
lint() {
  go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.11.4 run
}

js() {
  npm --prefix clients/js "$@"
}

# The demo page serves a copy of the client build, under a three-line header.
vendored_client() {
  tail -n +4 web/wirefan-client.js | diff -q --strip-trailing-cr - clients/js/dist/index.js && return
  echo "Run: cd clients/js && npm run vendor:web"
  return 1
}

check "go.mod and go.sum are tidy" tidy
check "go build" go build -o bin/ ./...
check "golangci-lint" lint

[ clients/js/node_modules/.package-lock.json -nt clients/js/package-lock.json ] || js ci
check "js client build" js run --silent build
# Without the server binary the end-to-end tests skip themselves.
WIREFAN_BIN=$PWD/bin/wirefan$(go env GOEXE)
export WIREFAN_BIN
check "js client tests" js test --silent
check "web/wirefan-client.js is the current build" vendored_client

# Last, because these failures are the longest and the Stop hook shows Claude only
# the end of this output.
check "go tests with the race detector" go test -race -short ./...

echo
if [ ${#failed[@]} -gt 0 ]; then
  echo "FAILED:"
  printf '  %s\n' "${failed[@]}"
  exit 1
fi
echo "All checks passed."
