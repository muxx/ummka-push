#!/usr/bin/env bash
set -euo pipefail

mode=$1
case "$mode" in check|tag|publish) ;; *) exit 2 ;; esac
tag=$GITHUB_REF_NAME
repo=$GITHUB_REPOSITORY
releases="repos/$repo/releases"

# Resolve through the commits API so annotated and lightweight tags agree.
verify_tag() {
    local commit
    commit=$(gh api "repos/$repo/commits/refs%2Ftags%2F$tag" --jq .sha)
    if [[ "$commit" != "$GITHUB_SHA" ]]; then
        echo "Tag $tag no longer points to $GITHUB_SHA" >&2
        exit 1
    fi
}

if [[ "$mode" == tag ]]; then
    if [[ "$PREFLIGHT_ATTEMPT" != "$GITHUB_RUN_ATTEMPT" ]]; then
        echo "Rerun the workflow from preflight before publishing the image" >&2
        exit 1
    fi
    verify_tag
    exit 0
fi
archive="ummka-push-${tag#v}.tar.gz"
cd build/release
sha256sum -c "$archive.sha256"

# The write-authorized jobs can see drafts. Only a successful, complete
# listing can establish that no release exists for this tag.
lookup() {
    gh api "$releases?per_page=100" --paginate --slurp |
        jq -ce --arg tag "$tag" '[.[][] | select(.tag_name == $tag)] |
            if length > 1 then error("Ambiguous release tag") else .[0] // {} end'
}

inspect_assets() {
    local file asset id
    missing=()
    placeholders=()
    for file in "$archive" "$archive.sha256"; do
        asset=$(jq -c --arg file "$file" '.assets[] | select(.name == $file)' <<<"$release")
        if [[ -n "$asset" ]]; then
            id=$(jq -er '.id | numbers' <<<"$asset")
            if jq -e '.state == "uploaded"' <<<"$asset" >/dev/null; then
                gh api "$releases/assets/$id" -H "Accept: application/octet-stream" | cmp - "$file"
                continue
            fi
            jq -e '.state == "starter" and .size == 0' <<<"$asset" >/dev/null
            placeholders+=("$id")
        fi
        if jq -e .immutable <<<"$release" >/dev/null; then
            echo "Immutable release $tag lacks $file" >&2
            exit 1
        fi
        missing+=("$file")
    done
}

verify_tag
release=$(lookup)
if [[ "$release" == '{}' ]]; then
    if [[ "$mode" == check ]]; then exit 0; fi
    release=$(gh api "$releases" -X POST -f tag_name="$tag" \
        -F draft=true -F generate_release_notes=true)
fi
release_id=$(jq -er '.id | numbers' <<<"$release")
inspect_assets
if [[ "$mode" == check ]]; then exit 0; fi

# Never replace a completed asset. A failed upload may leave an empty starter.
if (( ${#placeholders[@]} )); then
    for id in "${placeholders[@]}"; do
        gh api "$releases/assets/$id" | jq -e '.state == "starter" and .size == 0' >/dev/null
        gh api "$releases/assets/$id" -X DELETE
    done
fi
if (( ${#missing[@]} )); then
    for file in "${missing[@]}"; do
        printf 'Authorization: Bearer %s\n' "$GH_TOKEN" |
            curl -fsS -H @- -H 'Content-Type: application/octet-stream' --data-binary "@$file" \
                "https://uploads.github.com/$releases/$release_id/assets?name=$file" >/dev/null
    done
fi

# A concurrent change to the draft must never publish a different release.
release=$(lookup)
if [[ $(jq -er '.id | numbers' <<<"$release") != "$release_id" ]]; then
    echo "Release for $tag changed during upload" >&2
    exit 1
fi
inspect_assets
test "${#missing[@]}" -eq 0
verify_tag
if jq -e .draft <<<"$release" >/dev/null; then
    # The protected tag fixes the code. A manual draft may still carry an
    # old workflow target that the Actions token cannot use for an update.
    branch=$(gh api "repos/$repo" --jq .default_branch)
    test -n "$branch"
    gh api "$releases/$release_id" -X PATCH -f tag_name="$tag" -F draft=false \
        -f target_commitish="$branch" -f make_latest=legacy --silent
fi
