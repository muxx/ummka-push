#!/usr/bin/env bash
set -euo pipefail

mode=$1
tag=$GITHUB_REF_NAME
repo=$GITHUB_REPOSITORY
archive="ummka-push-${tag#v}.tar.gz"
cd build/release
sha256sum -c "$archive.sha256"

# Resolve through the commits API so annotated and lightweight tags agree.
verify_tag() {
    local commit
    commit=$(gh api "repos/$repo/commits/refs%2Ftags%2F$tag" --jq .sha)
    if [[ "$commit" != "$GITHUB_SHA" ]]; then
        echo "Tag $tag no longer points to $GITHUB_SHA" >&2
        exit 1
    fi
}

# Preflight before the image push, then recheck in the release job. A
# maintainer may already have published the notes or a previous upload failed.
missing=()
if release=$(gh release view "$tag" --repo "$repo" --json assets,isDraft,isImmutable 2>&1); then
    for file in "$archive" "$archive.sha256"; do
        if jq -e --arg file "$file" 'any(.assets[]; .name == $file)' <<<"$release" >/dev/null; then
            gh release download "$tag" --repo "$repo" --pattern "$file" --output - | cmp - "$file"
        elif jq -e .isImmutable <<<"$release" >/dev/null; then
            echo "Immutable release $tag lacks $file" >&2
            exit 1
        else
            missing+=("$file")
        fi
    done
elif [[ "$release" != "release not found" ]]; then
    echo "$release" >&2
    exit 1
fi

verify_tag
if [[ "$mode" == check ]]; then exit 0; fi
[[ "$mode" == publish ]]
if [[ "$release" == "release not found" ]]; then
    gh release create "$tag" "$archive" "$archive.sha256" --repo "$repo" --verify-tag --generate-notes
else
    if (( ${#missing[@]} )); then
        gh release upload "$tag" "${missing[@]}" --repo "$repo"
    fi
    if jq -e .isDraft <<<"$release" >/dev/null; then
        verify_tag
        gh release edit "$tag" --repo "$repo" --verify-tag --draft=false
    fi
fi
