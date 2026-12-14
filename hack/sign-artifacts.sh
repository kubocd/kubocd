#!/usr/bin/env bash
# Unified Cosign signing, SPDX SBOM attestation, checksum bundle signing, and
# immediate verification for private (keyed, no public Rekor upload) and public
# (keyless Sigstore OIDC + Rekor) release pipelines.
set -euo pipefail

mode="${MODE:-}"
img_repo="${IMG_REPO:?IMG_REPO is required}"
img_digest="${IMG_DIGEST:?IMG_DIGEST is required}"
ctrl_chart_repo="${CTRL_CHART_REPO:?CTRL_CHART_REPO is required}"
ctrl_chart_digest="${CTRL_CHART_DIGEST:?CTRL_CHART_DIGEST is required}"
wh_chart_repo="${WH_CHART_REPO:?WH_CHART_REPO is required}"
wh_chart_digest="${WH_CHART_DIGEST:?WH_CHART_DIGEST is required}"
arch_sboms="${ARCH_SBOMS:?ARCH_SBOMS is required}"
checksums_file="${CHECKSUMS_FILE:-dist/checksums.txt}"
checksums_bundle="${CHECKSUMS_BUNDLE:-dist/checksums.txt.sigstore.json}"
skip_sign_blob="${SKIP_SIGN_BLOB:-false}"
public_key_out="${PUBLIC_KEY_OUT:-dist/cosign.pub}"

oci_flags=()
if [[ -n "${COSIGN_OCI_FLAGS:-}" ]]; then
    read -r -a oci_flags <<< "${COSIGN_OCI_FLAGS}"
fi

oci_subjects=(
    "${img_repo}@${img_digest}"
    "${ctrl_chart_repo}@${ctrl_chart_digest}"
    "${wh_chart_repo}@${wh_chart_digest}"
)

case "$mode" in
    private)
        if [[ -z "${COSIGN_PRIVATE_KEY:-}" ]]; then
            echo "ERROR: COSIGN_PRIVATE_KEY must be set for MODE=private signing." >&2
            exit 1
        fi
        mkdir -p "$(dirname "$public_key_out")" "$(dirname "$checksums_bundle")"
        if [[ -n "${COSIGN_PUBLIC_KEY:-}" ]]; then
            if [[ -f "${COSIGN_PUBLIC_KEY}" ]]; then
                if [[ "${COSIGN_PUBLIC_KEY}" != "$public_key_out" ]]; then
                    cp "${COSIGN_PUBLIC_KEY}" "$public_key_out"
                fi
            else
                printf '%s\n' "${COSIGN_PUBLIC_KEY}" >"$public_key_out"
            fi
        else
            cosign public-key --key env://COSIGN_PRIVATE_KEY >"$public_key_out"
        fi
        sign_flags=(--yes --use-signing-config=false --new-bundle-format=false --tlog-upload=false --key env://COSIGN_PRIVATE_KEY)
        verify_flags=(--insecure-ignore-tlog=true --key "$public_key_out")
        blob_verify_flags=("${verify_flags[@]}" --new-bundle-format=false)
        ;;

    public)
        expected_issuer="${EXPECTED_ISSUER:-https://token.actions.githubusercontent.com}"
        expected_identity="${EXPECTED_IDENTITY:-}"
        if [[ -z "$expected_identity" ]]; then
            echo "ERROR: EXPECTED_IDENTITY must be set for MODE=public signing." >&2
            exit 1
        fi
        mkdir -p "$(dirname "$checksums_bundle")"
        sign_flags=(--yes)
        verify_flags=(
            --certificate-oidc-issuer="$expected_issuer"
            --certificate-identity="$expected_identity"
        )
        if [[ "$skip_sign_blob" == "true" && -n "${EXPECTED_BLOB_IDENTITY_REGEXP:-}" ]]; then
            blob_verify_flags=(
                --certificate-oidc-issuer="$expected_issuer"
                --certificate-identity-regexp="${EXPECTED_BLOB_IDENTITY_REGEXP}"
            )
        else
            blob_verify_flags=("${verify_flags[@]}")
        fi
        ;;

    *)
        echo "ERROR: unsupported MODE=${mode} (expected private or public)" >&2
        exit 1
        ;;
esac

for subject in "${oci_subjects[@]}"; do
    cosign sign "${oci_flags[@]+"${oci_flags[@]}"}" "${sign_flags[@]}" "$subject"
    cosign verify "${oci_flags[@]+"${oci_flags[@]}"}" "${verify_flags[@]}" "$subject" >/dev/null
done

while IFS= read -r entry; do
    [[ -z "$entry" ]] && continue
    arch_digest="${entry%%=*}"
    sbom_path="${entry#*=}"
    if [[ -z "$arch_digest" || -z "$sbom_path" || ! -f "$sbom_path" ]]; then
        echo "ERROR: invalid ARCH_SBOMS entry: $entry" >&2
        exit 1
    fi
    cosign attest "${oci_flags[@]+"${oci_flags[@]}"}" "${sign_flags[@]}" \
        --type spdxjson --predicate "$sbom_path" "${img_repo}@${arch_digest}"
    cosign verify-attestation "${oci_flags[@]+"${oci_flags[@]}"}" "${verify_flags[@]}" \
        --type spdxjson "${img_repo}@${arch_digest}" >/dev/null
done <<< "$arch_sboms"

if [[ "$skip_sign_blob" != "true" ]]; then
    cosign sign-blob "${sign_flags[@]}" --bundle "$checksums_bundle" "$checksums_file"
fi
cosign verify-blob "${blob_verify_flags[@]}" --bundle "$checksums_bundle" "$checksums_file" >/dev/null
