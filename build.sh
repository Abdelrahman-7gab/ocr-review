#!/usr/bin/env bash
# Builds bin/ocr: Open Code Review's own CLI, at the version go.mod pins (go.sum checks
# the source), plus the bridge in bridge/. Three lines of OCR's cmd/opencodereview (the model
# endpoint and client in shared.go, the tool registry in review_cmd.go) are routed through
# the bridge; the build stops if any no longer matches exactly once.
#
#   ./build.sh          build if bin/ocr is missing or older than go.mod, go.sum or the bridge
#   ./build.sh --force  always build
#   ./build.sh --test   always build, then run the bridge's tests inside OCR's package
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
mod=github.com/alibaba/open-code-review

force='' tests=''
for arg in "$@"; do
  case "$arg" in
    --force) force=1 ;;
    --test) tests=1 ;;
    *) echo "build.sh: unknown option $arg" >&2; exit 2 ;;
  esac
done
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) exe=.exe ;; *) exe='' ;; esac
if [[ -z "$force$tests" && -x "bin/ocr$exe" && -z "$(find go.mod go.sum bridge -newer "bin/ocr$exe")" ]]; then
  exit 0
fi

# A shell opened before Go was installed does not have it on PATH yet.
command -v go >/dev/null || PATH="$PATH:/c/Program Files/Go/bin:/usr/local/go/bin:/opt/homebrew/bin"
command -v go >/dev/null || { echo "Go is required: brew install go, winget install GoLang.Go, or https://go.dev/dl" >&2; exit 1; }

ver=$(go list -m -f '{{.Version}}' "$mod")
go mod download "$mod"
src=$(go list -m -f '{{.Dir}}' "$mod")
work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
cp -R "$src/." "$work/"
chmod -R u+w "$work"

route() { # file, OCR's text, ours: replace exactly one occurrence
  local n
  n=$(grep -cF -- "$2" "$work/$1" || true)
  [[ "$n" == 1 ]] || { echo "build.sh: expected one '$2' in $1, found $n; OCR changed it, update build.sh" >&2; exit 1; }
  OLD="$2" NEW="$3" perl -0pi -e 's/\Q$ENV{OLD}\E/$ENV{NEW}/' "$work/$1"
}
route cmd/opencodereview/shared.go 'llm.ResolveEndpointWithOptions(cfgPath, resolveOpts)' 'bridgeResolveEndpoint(cfgPath, resolveOpts)'
route cmd/opencodereview/shared.go 'llm.NewLLMClient(ep, retryCollector, rawHolder)' 'bridgeNewClient(ep, retryCollector, rawHolder)'
route cmd/opencodereview/review_cmd.go 'tools := buildToolRegistryWithCodeAccess(rt.Collector, codeTools.reader, codeTools.access)' \
  'tools := bridgeTools(buildToolRegistryWithCodeAccess(rt.Collector, codeTools.reader, codeTools.access), cc.Template)'
cp bridge/bridge.go "$work/cmd/opencodereview/zz_claude_bridge.go"
cp bridge/alive_unix.go "$work/cmd/opencodereview/zz_claude_alive_unix.go"
cp bridge/alive_windows.go "$work/cmd/opencodereview/zz_claude_alive_windows.go"

mkdir -p bin
(cd "$work" && go build -trimpath -ldflags "-X main.Version=${ver#v}+claude-code" -o "$here/bin/ocr$exe" ./cmd/opencodereview)
if [[ -n "$tests" ]]; then
  cp bridge/bridge_test.go "$work/cmd/opencodereview/zz_claude_bridge_test.go"
  (cd "$work" && go test ./cmd/opencodereview -run 'TestBridge' -count=1)
fi
echo "built bin/ocr: Open Code Review $ver with the claude-code bridge"
