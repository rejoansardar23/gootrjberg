#!/usr/bin/env bash
set -euo pipefail
REPO="${1:-rejoansardar23/gootrjberg}"
gh api \
  --method PUT \
  -H "Accept: application/vnd.github+json" \
  "/repos/${REPO}/branches/main/protection" \
  --input ci/main-rules.json
echo "Branch protection applied to ${REPO}:main"
