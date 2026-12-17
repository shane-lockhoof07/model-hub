#!/usr/bin/env bash
#
# Writes update.json, which tells an updater what a release is and what it
# asks of the person running it. Attached to every GitHub release.
#
#   update-json.sh VERSION PREVIOUS NAME=IMAGE@DIGEST...
#
#   manual_steps   something in release.json's manual_steps changed since
#                  PREVIOUS: swapping the images is not enough. A change that
#                  only moves third-party image pins (same tag, or the next
#                  patch release) is not one: see pin_only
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

# The app's own image repositories, without tag or digest.
mapfile -t own < <(jq -r '.[] | sub("@.*"; "") | sub(":[^:/]*$"; "")' <<<"$images")

# pin_only PATH...: exit 0 if, between the releases, the paths differ only in
# third-party image pins (`image: NAME[:TAG]@sha256:...` lines in files that
# were modified, not added or removed), and each pin keeps its tag or moves to
# the next patch release of it (17.7-alpine -> 17.8-alpine; never 17 -> 18).
# Nothing to do by hand then: the updater swaps the app's images, and
# nightly-jobs moves the pins after a backup. The app's own images ($own)
# never count as pins.
pin_only() {
    local status line ref repo tag
    local -A old=() new=()
    status="$(git diff --name-status "$previous" "$version" -- "$@")" || return 2
    [[ -z "$(grep -v '^M' <<<"$status")" ]] || return 1
    while IFS= read -r line; do
        [[ "$line" =~ ^[+-][[:space:]]*(-[[:space:]]+)?image:[[:space:]]*[\"\']?([^[:space:]\"\'@\$]+)@sha256:[0-9a-f]{64}[\"\']?[[:space:]]*(#.*)?$ ]] || return 1
        ref="${BASH_REMATCH[2]}"
        if [[ "$ref" == *:* && "${ref##*:}" != */* ]]; then repo="${ref%:*}" tag="${ref##*:}"; else repo="$ref" tag=latest; fi
        for o in "${own[@]}"; do [[ "$repo" == "$o" ]] && return 1; done
        if [[ "$line" == -* ]]; then
            [[ -z "${old[$repo]:-}" || "${old[$repo]}" == "$tag" ]] || return 1
            old[$repo]="$tag"
        else
            [[ -z "${new[$repo]:-}" || "${new[$repo]}" == "$tag" ]] || return 1
            new[$repo]="$tag"
        fi
    done < <(git diff -U0 --no-color "$previous" "$version" -- "$@" | grep -E '^[+-]' | grep -Ev '^(\+\+\+|---)( |$)')
    for repo in "${!old[@]}" "${!new[@]}"; do
        [[ -n "${old[$repo]:-}" && -n "${new[$repo]:-}" ]] || return 1
        patch_step "${old[$repo]}" "${new[$repo]}" || return 1
    done
}

# patch_step A B: the same tag, or only the last number of a dotted version
# moved up (1.2.3 -> 1.2.4, 17.7-alpine -> 17.8-alpine).
patch_step() {
    [[ "$1" == "$2" ]] && return 0
    local re='^(v?)(([0-9]+\.)+)([0-9]+)([^0-9.].*)?$'
    [[ "$1" =~ $re ]] || return 1
    local a_pre="${BASH_REMATCH[1]}${BASH_REMATCH[2]}" a_last="${BASH_REMATCH[4]}" a_suf="${BASH_REMATCH[5]}"
    [[ "$2" =~ $re ]] || return 1
    [[ "${BASH_REMATCH[1]}${BASH_REMATCH[2]}" == "$a_pre" && "${BASH_REMATCH[5]}" == "$a_suf" ]] &&
        (( 10#${BASH_REMATCH[4]} > 10#$a_last ))
}

manual_steps="$(changed manual_steps)"
if [[ "$manual_steps" == true && -n "$previous" ]]; then
    mapfile -t paths < <(jq -r '.manual_steps[]?' "$config")
    rc=0
    pin_only "${paths[@]}" || rc=$?
    case $rc in
        0) manual_steps=false ;;
        1) ;;
        *) echo "cannot compare $previous with $version" >&2; exit 1 ;;
    esac
fi
schema_change="$(changed schema)"

jq -n --arg v "$version" --arg p "$previous" --argjson i "$images" \
    --argjson m "$manual_steps" --argjson s "$schema_change" \
    '{version: $v, previous: $p, images: $i, manual_steps: $m, schema_change: $s}'
