#!/usr/bin/env bash
#
# Writes update.json, which tells an updater what a release is and what it
# asks of the person running it. Attached to every GitHub release.
#
#   update-json.sh VERSION PREVIOUS NAME=IMAGE@DIGEST...
#
#   manual_steps   something in release.json's manual_steps changed since
#                  PREVIOUS: swapping the images is not enough
#   schema_change  something in its schema changed: so does the database
#
# PREVIOUS is the release before this one, or "" for the first, which counts
# as both: there is nothing to compare with.
#
# The same file in every app; what differs is in release.json.
set -euo pipefail

version="$1" previous="$2"
shift 2
config="$(dirname "${BASH_SOURCE[0]}")/release.json"

images='{}'
for pair in "$@"; do
    [[ "$pair" =~ ^[a-z0-9-]+=[^=]+@sha256:[0-9a-f]{64}$ ]] || { echo "not NAME=IMAGE@DIGEST: '$pair'" >&2; exit 1; }
    images="$(jq -c --arg n "${pair%%=*}" --arg i "${pair#*=}" '. + {($n): $i}' <<<"$images")"
done
# Every image of the app, or an updater would leave one behind.
jq -e --argjson have "$images" '([.images[].name] | sort) == ($have | keys)' "$config" >/dev/null ||
    { echo "expected exactly the images in release.json, got: $*" >&2; exit 1; }

# true if anything under release.json's list $1 differs between the releases.
changed() {
    local paths rc=0
    paths="$(jq -er ".$1[]?" "$config" || [[ $? == 4 ]])"
    [[ -n "$paths" ]] || { echo false; return; }
    [[ -n "$previous" ]] || { echo true; return; }
    mapfile -t paths <<<"$paths"
    git diff --quiet "$previous" "$version" -- "${paths[@]}" || rc=$?
    case $rc in
        0) echo false ;;
        1) echo true ;;
        *) echo "cannot compare $previous with $version" >&2; return 1 ;;
    esac
}

manual_steps="$(changed manual_steps)"
schema_change="$(changed schema)"

jq -n --arg v "$version" --arg p "$previous" --argjson i "$images" \
    --argjson m "$manual_steps" --argjson s "$schema_change" \
    '{version: $v, previous: $p, images: $i, manual_steps: $m, schema_change: $s}'
