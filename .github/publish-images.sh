#!/usr/bin/env bash
#
# Tags every image in release.json with VERSION, for amd64 and arm64 together,
# and prints NAME=IMAGE@DIGEST for each.
#
#   publish-images.sh REGISTRY VERSION DIGESTS
#
# DIGESTS holds a file NAME.ARCH with the digest of each build. A tag that is
# already there is only accepted if it is this very build: a release that
# stopped halfway can be run again, and a version never changes.
#
# The same file in every app.
set -euo pipefail

registry="$1" version="$2" digests="$3"
names="$(jq -er '.images[].name' "$(dirname "${BASH_SOURCE[0]}")/release.json")"

# First look at all of them, then change anything.
todo=()
for name in $names; do
    want="$(sort "$digests/$name.amd64" "$digests/$name.arm64")"
    [[ "$(grep -cE '^sha256:[0-9a-f]{64}$' <<<"$want")" == 2 ]] || { echo "no two digests for $name" >&2; exit 1; }
    if raw="$(docker buildx imagetools inspect --raw "$registry/$name:$version" 2>/dev/null)"; then
        [[ "$(jq -r '.manifests[].digest' <<<"$raw" | sort)" == "$want" ]] ||
            { echo "::error::$name:$version is already published with other contents; use a new version" >&2; exit 1; }
    else
        todo+=("$name")
    fi
done
for name in "${todo[@]}"; do
    docker buildx imagetools create -t "$registry/$name:$version" \
        "$registry/$name@$(cat "$digests/$name.amd64")" "$registry/$name@$(cat "$digests/$name.arm64")" >&2
done
for name in $names; do
    digest="$(docker buildx imagetools inspect "$registry/$name:$version" --format '{{json .Manifest}}' | jq -er .digest)"
    echo "$name=$registry/$name@$digest"
done
