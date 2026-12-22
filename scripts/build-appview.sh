#!/usr/bin/env bash
# Build only. Print the short tag to stdout for both setup and deploy.
set -euo pipefail
cd "$(dirname "$0")/.."

# Resolve once: the tag, label and Docker context must describe the same
# commit even if HEAD moves or the checkout contains local production files.
export GIT_NO_REPLACE_OBJECTS=1
revision=$(git rev-parse --verify 'HEAD^{commit}')
tag=$(git rev-parse --short "$revision")
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
git archive --format=tar "$revision" | tar -xf - -C "$context"
docker build --load --label "org.opencontainers.image.revision=$revision" \
    -t "coves/appview:$tag" "$context" >&2
printf '%s\n' "$tag"
