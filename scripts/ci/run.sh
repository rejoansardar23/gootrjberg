#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
base=${BASE_SHA:-$(git rev-parse HEAD)}
case "${1:-}" in
  unit)
    if [[ -z ${CHROMIUM_BIN_PATH:-} ]]; then
      CHROMIUM_BIN_PATH=$(command -v google-chrome || command -v chromium)
      export CHROMIUM_BIN_PATH
    fi
    test -x "$CHROMIUM_BIN_PATH"
    go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./... > "$tmp/expected"
    go test -count=1 -p=2 -race -json ./... | python3 scripts/ci/check.py unit "$tmp/expected"
    if [[ -d core ]]; then
      go list ./core/... > "$tmp/packages"
      test -s "$tmp/packages"
      go test -count=1 -p=2 -coverprofile="$tmp/unit.cover" ./core/...
      python3 scripts/ci/check.py coverage "$tmp/packages" < "$tmp/unit.cover"
      # Time the real large-index and sustained-dispatch benchmarks without race instrumentation.
      benchmark() {
        local package=$1 name=$2 reps=$3
        go test -count=1 -timeout=10m -run '^$' -bench "^$name$" -benchtime="${reps}x" "$package" | tee "$tmp/bench"
        grep -Eq "^$name(-[0-9]+)?[[:space:]]+$reps[[:space:]]+" "$tmp/bench"
      }
      if [[ -d core/worker ]]; then
        benchmark ./core/worker BenchmarkComplexQuery10M 100
        benchmark ./core/worker BenchmarkSpillToDisk512MiBCeiling 10
      fi
      if [[ -d core/grpc ]]; then
        benchmark ./core/grpc BenchmarkSustainedSchedulerMinute 1
      fi
      # Exercise each available Go fuzz target beyond its seed corpus.
      while read -r pkg; do
        go test -list '^Fuzz' "$pkg" > "$tmp/targets"
        while read -r target; do
          if [[ $target =~ ^Fuzz[A-Za-z0-9_]+$ ]]; then
            go test -run '^$' -fuzz "^$target$" -fuzztime=5s -parallel=2 "$pkg"
          fi
        done < "$tmp/targets"
      done < "$tmp/packages"
    fi
    ;;
  integration)
    export GOOTRJBERG_STRICT_TESTS=1
    docker compose -f docker-compose.local.yml config --quiet
    make build
    image=$(make -s print-test-image)
    docker image inspect "$image" > /dev/null
    cid=$(docker run -d -p 127.0.0.1::3000 "$image")
    trap 'docker rm -f "$cid" >/dev/null; rm -rf "$tmp"' EXIT
    host=$(docker port "$cid" 3000/tcp)
    curl --fail --retry 12 --retry-all-errors --retry-delay 5 --max-time 10 "http://$host/health"
    curl --fail --max-time 40 -F files=@test/integration/testdata/page_1.pdf -F files=@test/integration/testdata/page_2.pdf "http://$host/forms/pdf/merge" -o "$tmp/out.pdf"
    python3 scripts/ci/pdf_check.py "$tmp/out.pdf"
    docker rm -f "$cid" > /dev/null
    trap 'rm -rf "$tmp"' EXIT
    make test-integration CONCURRENCY=2 TAGS=
    make test-corpus CONCURRENCY=2 TAGS=
    ;;
  policy)
    python3 -m unittest discover -s scripts/ci -p 'test_*.py' -v
    python3 scripts/ci/check.py policy "$base"
    if git cat-file -e "$base:scripts/ci/check.py" 2> /dev/null; then
      git show "$base:scripts/ci/check.py" > "$tmp/base-check.py"
      python3 "$tmp/base-check.py" policy "$base"
    fi
    go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.9
    if [[ -d contracts ]]; then
      for f in contracts/*.yaml; do
        if git cat-file -e "$base:$f" 2> /dev/null && ! git diff --quiet "$base" HEAD -- "$f"; then
          git show "$base:$f" > "$tmp/old.yaml"
          go run github.com/oasdiff/oasdiff@v1.11.7 breaking "$tmp/old.yaml" "$f" --fail-on ERR
        fi
      done
    fi
    ;;
  security)
    go mod verify
    # Module mode needs a Go package as its current directory. The full
    # binary includes every standard module. Also inspect symbols in all packages.
    (cd cmd/gootrjberg && go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 -scan module)
    go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
    npm audit --audit-level=high
    GOBIN="$tmp" go install github.com/zricethezav/gitleaks/v8@v8.24.2
    config=scripts/ci/gitleaks.toml
    if git cat-file -e "$base:$config" 2> /dev/null; then
      git show "$base:$config" > "$tmp/trusted.toml"
      config="$tmp/trusted.toml"
    fi
    python3 scripts/ci/scan_control.py "$tmp/gitleaks" "$config"
    touch "$tmp/.gitleaksignore"
    flags=(--no-banner --redact --ignore-gitleaks-allow --config "$config" --gitleaks-ignore-path "$tmp/.gitleaksignore")
    if [[ "$base" = "$(git rev-parse HEAD)" ]]; then
      "$tmp/gitleaks" dir "${flags[@]}" .
    else
      "$tmp/gitleaks" git "${flags[@]}" --log-opts="$base..HEAD" .
    fi
    ;;
  build)
    go build ./...
    go vet ./...
    GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/...
    ;;
  *)
    echo 'Use build, policy, unit, integration or security' >&2
    exit 2
    ;;
esac
