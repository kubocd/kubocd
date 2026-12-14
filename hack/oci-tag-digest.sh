#!/usr/bin/env bash
# Inspect a remote OCI image or chart tag without swallowing registry errors.
# Usage: hack/oci-tag-digest.sh <oci-ref> <digest-out-file>
# Outputs "present" (and writes sha256:<64 hex> to <digest-out-file>) when the tag exists,
# outputs "absent" only on narrow manifest-absence diagnostics for <oci-ref>, and exits 1
# fail-closed on missing tools, auth/keychain failures, timeouts, or 5xx errors.
set -euo pipefail

if [[ $# -ne 2 ]]; then
    echo "usage: $0 <oci-ref> <digest-out-file>" >&2
    exit 2
fi

ref="$1"
out_file="$2"
if [[ -n "${BUILDX:-}" && -x "${BUILDX}" ]]; then
    buildx_cmd=("${BUILDX}")
else
    read -r -a buildx_cmd <<< "${BUILDX:-docker buildx}"
fi

if ! command -v "${buildx_cmd[0]}" >/dev/null 2>&1; then
    echo "ERROR: buildx command not found: ${buildx_cmd[0]}" >&2
    exit 1
fi

raw_file="$(mktemp)"
err_file="$(mktemp)"
trap 'rm -f "$raw_file" "$err_file"' EXIT

if "${buildx_cmd[@]}" imagetools inspect --raw "$ref" >"$raw_file" 2>"$err_file"; then
    if [[ ! -s "$raw_file" ]]; then
        echo "ERROR: empty manifest returned for $ref" >&2
        cat "$err_file" >&2
        exit 1
    fi
    if command -v sha256sum >/dev/null 2>&1; then
        digest="$(sha256sum "$raw_file" | awk '{print $1}')"
    else
        digest="$(shasum -a 256 "$raw_file" | awk '{print $1}')"
    fi
    mkdir -p "$(dirname "$out_file")"
    printf 'sha256:%s\n' "$digest" >"$out_file"
    printf 'present\n'
    exit 0
fi

if ! grep -Eiq 'unauthorized|forbidden|access denied|authentication required|bad credentials|getting credentials' "$err_file" && \
    { grep -Fq "${ref}: not found" "$err_file" || grep -Eiq 'manifest unknown|name unknown|no such manifest' "$err_file"; }; then
    printf 'absent\n'
    exit 0
fi

cat "$err_file" >&2
exit 1
