#!/usr/bin/env bash
# Check workflow action SHAs, workflow tool/image pins, Dockerfile image digests, and Makefile tool/image pins.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
export LC_ALL=C
shopt -s nullglob
action='[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*@[[:xdigit:]]{40}[[:space:]]+# v[0-9]+\.[0-9]+\.[0-9]+'
local_action='\./[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*([[:space:]]+#.*)?'
uses_key="[\"']?uses[\"']?[[:space:]]*:"
uses="^[[:space:]]*(-[[:space:]]+)?uses:[[:space:]]+($action|$local_action)[[:space:]]*$"
from='^[[:space:]]*[Ff][Rr][Oo][Mm]([[:space:]]|$)'
image='[A-Za-z0-9./_:-]+:[A-Za-z0-9_][A-Za-z0-9_.-]*@sha256:[[:xdigit:]]{64}'
base="^[[:space:]]*[Ff][Rr][Oo][Mm][[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?$image([[:space:]]+[Aa][Ss][[:space:]]+[A-Za-z0-9_.-]+)?[[:space:]]*$"
wf_image_key='^[[:space:]]*image:[[:space:]]*'
wf_image="^[[:space:]]*image:[[:space:]]+$image([[:space:]]+#.*)?$"
wf_version_key='^[[:space:]]*(version|cosign-release):[[:space:]]*'
wf_version="^[[:space:]]*(version|cosign-release):[[:space:]]+[\"']?v[0-9]+\\.[0-9]+\\.[0-9]+[\"']?([[:space:]]+#.*)?$"
mk_image_key='^[A-Z0-9_]+_IMAGE[[:space:]]*[:?]?='
mk_image="^[A-Z0-9_]+_IMAGE[[:space:]]*\?=[[:space:]]*$image[[:space:]]*$"
mk_tool_key='^(GOVULNCHECK_VERSION|ENVTEST_VERSION)[[:space:]]*\?='
mk_tool='^(GOVULNCHECK_VERSION|ENVTEST_VERSION)[[:space:]]*\?=[[:space:]]*v[0-9]+\.[0-9]+\.[0-9]+[[:space:]]*$'
failed=0 actions=0 images=0 tools=0
fail() {
    printf '%s:%s: %s\n' "$1" "$2" "$3" >&2
    failed=1
}
for file in .github/workflows/*.yml .github/workflows/*.yaml Dockerfile Makefile; do
    number=0
    while IFS= read -r line || [[ -n $line ]]; do
        number=$((number + 1))
        if [[ $file == Dockerfile ]]; then
            [[ $line =~ $from ]] || continue
            images=$((images + 1))
            pattern=$base message='FROM requires image:tag@sha256:<64 hex>'
        elif [[ $file == Makefile ]]; then
            if [[ $line =~ $mk_image_key ]]; then
                images=$((images + 1))
                pattern=$mk_image message='Makefile *_IMAGE requires ?= image:tag@sha256:<64 hex>'
            elif [[ $line =~ $mk_tool_key ]]; then
                tools=$((tools + 1))
                pattern=$mk_tool message='Makefile tool pin requires exact vX.Y.Z tag'
            else
                continue
            fi
        else
            if [[ $line =~ $uses_key ]]; then
                actions=$((actions + 1))
                pattern=$uses message='uses requires owner/repo[/path]@<40 hex> # vX.Y.Z or ./path'
            elif [[ $line =~ $wf_image_key ]]; then
                images=$((images + 1))
                pattern=$wf_image message='workflow image requires image:tag@sha256:<64 hex>'
            elif [[ $line =~ $wf_version_key ]]; then
                tools=$((tools + 1))
                pattern=$wf_version message='workflow tool version requires exact vX.Y.Z tag'
            else
                continue
            fi
        fi
        if [[ ! $line =~ $pattern ]]; then
            printf '%s:%s: %s\n' "$file" "$number" "$message" >&2
            failed=1
        fi
    done < "$file"
done
[[ $actions -gt 0 ]] || fail .github/workflows 1 'empty action inventory'
[[ $images -ge 10 ]] || fail Dockerfile 1 "expected at least 10 pinned images (Dockerfile + Makefile *_IMAGE + QEMU binfmt), got $images"
[[ $tools -ge 4 ]] || fail Makefile 1 "expected at least 4 pinned tool versions (goreleaser + cosign + govulncheck + setup-envtest), got $tools"
[[ $failed -eq 0 ]] || exit 1
printf 'Build pins checked: %d actions, %d images, %d tool versions\n' "$actions" "$images" "$tools"
