#!/usr/bin/env bash
# Stage a draft GitHub Release via `make cli-release`, or reuse an already
# atomically published final release without overwriting immutable assets (F19).
# Prints release_published=true or release_published=false on stdout for
# $GITHUB_OUTPUT, and sends informational logs to stderr.
# Usage: hack/prepare-cli-release.sh <app-version> <snapshot> <visibility>
set -euo pipefail

if [[ $# -ne 3 ]]; then
    echo "usage: $0 <app-version> <snapshot> <visibility>" >&2
    exit 2
fi

app_version="$1"
snapshot="$2"
visibility="$3"

mkdir -p dist
err_file="$(mktemp)"
trap 'rm -f "$err_file"' EXIT

if [[ "$snapshot" != "true" ]]; then
    if draft_state="$(gh release view "$app_version" --json isDraft --jq .isDraft 2>"$err_file")"; then
        if [[ "$draft_state" == "false" ]]; then
            echo "Immutable GitHub Release $app_version is already published, downloading signed checksums." >&2
            dl_patterns=(-p checksums.txt -p checksums.txt.sigstore.json)
            if [[ "$visibility" != "public" ]]; then
                dl_patterns+=(-p cosign.pub)
            fi
            gh release download "$app_version" "${dl_patterns[@]}" -D dist --clobber >&2
            echo "release_published=true"
            exit 0
        elif [[ "$draft_state" == "true" ]]; then
            echo "Deleting incomplete draft GitHub Release $app_version from prior interrupted run." >&2
            gh release delete "$app_version" --yes >&2
        else
            echo "ERROR: unexpected isDraft value '${draft_state}' for $app_version" >&2
            exit 1
        fi
    elif grep -Eiq 'release not found|HTTP 404' "$err_file" && \
        ! grep -Eiq 'unauthorized|forbidden|bad credentials|authentication' "$err_file"; then
        :
    else
        cat "$err_file" >&2
        exit 1
    fi
fi

make cli-release >&2
echo "release_published=false"
