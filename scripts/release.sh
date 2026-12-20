#!/usr/bin/env bash
set -euo pipefail

mode=$1
tag=$GITHUB_REF_NAME
repo=$GITHUB_REPOSITORY

# Resolve through the commits API so annotated and lightweight tags agree.
verify_tag() {
    local commit
    commit=$(gh api "repos/$repo/commits/refs%2Ftags%2F$tag" --jq .sha)
    if [[ "$commit" != "$GITHUB_SHA" ]]; then
        echo "Tag $tag no longer points to $GITHUB_SHA" >&2
        exit 1
    fi
}

if [[ "$mode" == tag ]]; then verify_tag; exit 0; fi
archive="ummka-push-${tag#v}.tar.gz"
cd build/release
sha256sum -c "$archive.sha256"

# Preflight before the image push, then recheck in the release job. A
# maintainer may already have published the notes or a previous upload failed.
missing=()
placeholders=()
if release=$(gh release view "$tag" --repo "$repo" --json assets,isDraft,isImmutable 2>&1); then
    for file in "$archive" "$archive.sha256"; do
        asset=$(jq -c --arg file "$file" '.assets[] | select(.name == $file)' <<<"$release")
        if [[ -n "$asset" ]] && jq -e '.state == "uploaded"' <<<"$asset" >/dev/null; then
            gh release download "$tag" --repo "$repo" --pattern "$file" --output - | cmp - "$file"
            continue
        fi
        if jq -e .isImmutable <<<"$release" >/dev/null; then
            echo "Immutable release $tag lacks $file" >&2
            exit 1
        fi
        if [[ -n "$asset" ]]; then
            # A failed upload can leave an empty starter. Address that exact
            # asset by ID so a later successful upload can never be clobbered.
            url=$(jq -er 'select(.state == "starter" and .size == 0) | .apiUrl' <<<"$asset")
            id=${url##*/}
            [[ "$id" =~ ^[0-9]+$ ]]
            placeholders+=("repos/$repo/releases/assets/$id")
        fi
        missing+=("$file")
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
    if (( ${#placeholders[@]} )); then
        for asset in "${placeholders[@]}"; do
            gh api "$asset" | jq -e '.state == "starter" and .size == 0' >/dev/null
            gh api --method DELETE "$asset"
        done
    fi
    if (( ${#missing[@]} )); then
        gh release upload "$tag" "${missing[@]}" --repo "$repo"
    fi
    if jq -e .isDraft <<<"$release" >/dev/null; then
        verify_tag
        gh release edit "$tag" --repo "$repo" --tag "$tag" --verify-tag --draft=false
    fi
fi
