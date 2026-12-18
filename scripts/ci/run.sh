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
    go test -count=1 -race -json ./... | python3 scripts/ci/check.py unit "$tmp/expected"
    if [[ -d core ]]; then
      go list ./core/... > "$tmp/packages"
      test -s "$tmp/packages"
      go test -count=1 -coverprofile="$tmp/unit.cover" ./core/...
      python3 scripts/ci/check.py coverage "$tmp/packages" < "$tmp/unit.cover"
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
    go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...
    npm audit --audit-level=high
    if [[ "$base" = "$(git rev-parse HEAD)" ]]; then
      go run github.com/zricethezav/gitleaks/v8@v8.24.2 dir --redact --no-banner .
    else
      go run github.com/zricethezav/gitleaks/v8@v8.24.2 git --redact --no-banner --log-opts="$base..HEAD" .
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
