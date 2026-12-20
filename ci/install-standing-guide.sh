#!/usr/bin/env bash
set -euo pipefail
REPO="${1:-rejoansardar23/gootrjberg}"
gh issue create \
  --repo "${REPO}" \
  --title "Standing Engineering & Verification Guide" \
  --body-file ci/standing-guide-issue.md
