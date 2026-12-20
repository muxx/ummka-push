#!/usr/bin/env bash
set -euo pipefail

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
version=$(jq -er .version plugin/plugin.json)
archive="ummka-push-$version.tar.gz"
dir="$out/build/release"
bash scripts/package-plugin.sh "v$version" "$dir"
cmp build/plugin.tar.gz "$dir/$archive"
(cd "$dir" && sha256sum -c "$archive.sha256")

for tag in "v1$version" "v0$version" "$version" "v$version-rc.1" "v$version.1"; do
    if bash scripts/package-plugin.sh "$tag" "$out" >/dev/null 2>&1; then
        echo "Accepted unexpected release tag $tag" >&2
        exit 1
    fi
done

# Exercise the release API offline, including retries and a replaced draft.
script="$PWD/scripts/release.sh"
cd "$out"
export GITHUB_REPOSITORY=example/test GITHUB_REF_NAME="v$version" GITHUB_SHA=original
export PATH="$out:$PATH" GH_TOKEN=fixture GITHUB_RUN_ATTEMPT=2 PREFLIGHT_ATTEMPT=2
export fixture="$out"
cat > gh <<'STUB'
#!/usr/bin/env bash
set -eu
cd "$fixture"
case "$2" in
    repos/example/test) echo main ;;
    "repos/example/test/commits/refs%2Ftags%2F$GITHUB_REF_NAME")
        if [[ -n "${RETAG:-}" && -f release ]]; then
            jq '.tag_name="v0.0.0"' release > next && mv next release
        fi
        echo "${MOCK_SHA:-original}" ;;
    'repos/example/test/releases?per_page=100')
        [[ "$*" == *"--paginate --slurp" ]] || exit 2
        # A newer version has already shipped when the older draft is retried.
        if [[ -f release ]]; then
            jq -c '[[{id:8,tag_name:"v999999.0.0",draft:false}],[.]]' release
        else
            echo '[[]]'
        fi ;;
    repos/example/test/releases)
        [[ "$*" == *"-X POST"* && "$*" == *"draft=true"* ]] || exit 2
        [[ "$*" == *"tag_name=$GITHUB_REF_NAME"* && "$*" != *"target_commitish"* ]] || exit 3
        echo create >> writes
        echo '{"id":7,"draft":true,"assets":[]}' | jq --arg tag "$GITHUB_REF_NAME" '.tag_name=$tag' | tee release ;;
    repos/example/test/releases/assets/42)
        if [[ "$*" == *"-X DELETE"* ]]; then echo delete >> writes; else cat asset; fi ;;
    repos/example/test/releases/assets/1|repos/example/test/releases/assets/2) cat "file-${2##*/}" ;;
    repos/example/test/releases/7)
        [[ "$*" == *"-X PATCH -f tag_name=$GITHUB_REF_NAME -F draft=false"* ]] || exit 2
        [[ "$*" == *"-f make_latest=legacy"* ]] || exit 2
        if jq -e '.target_commitish == "old-sha"' release >/dev/null; then
            [[ "$*" == *"-f target_commitish=main"* ]] || exit 2
        fi
        echo publish >> writes
        jq --arg tag "${6#tag_name=}" '.draft=false | .tag_name=$tag' release > next && mv next release ;;
    *) exit 2 ;;
esac
STUB
cat > curl <<'STUB'
#!/usr/bin/env bash
set -eu
read -r auth
test "$auth" = "Authorization: Bearer fixture"
url=${!#}
file=${url#https://uploads.github.com/repos/example/test/releases/7/assets?name=}
[[ "$file" != "$url" && "$*" == *"--data-binary @$file"* ]] || exit 2
id=1
if [[ "$file" == *.sha256 ]]; then id=2; fi
cp "$file" "$fixture/file-$id"
cd "$fixture"
echo "upload $id" >> writes
jq --arg name "$file" --argjson id "$id" --argjson owner "${OWNER:-7}" \
    '.id=$owner | .assets |= (map(select(.name != $name)) + [{name:$name,state:"uploaded",id:$id}])' release > next
mv next release
STUB
chmod +x gh curl
expect_failure() {
    if bash "$script" "$1" >/dev/null 2>&1; then
        echo "Unexpected release success" >&2
        exit 1
    fi
    test ! -f writes
}
bash "$script" tag
PREFLIGHT_ATTEMPT=1 expect_failure tag
MOCK_SHA=moved expect_failure tag
MOCK_SHA=moved expect_failure check
MOCK_SHA=moved expect_failure publish
echo invalid > release
expect_failure check
rm release
bash "$script" check
test ! -f writes
RETAG=1 bash "$script" publish
jq -e --arg tag "$GITHUB_REF_NAME" '.tag_name == $tag' release >/dev/null
test "$(cat writes)" = $'create\nupload 1\nupload 2\npublish'
rm writes
bash "$script" publish
test ! -f writes

jq '.assets |= .[:1] | .immutable=true' release > partial
cp partial release
expect_failure check
jq '.immutable=false | .draft=true | .target_commitish="old-sha"' partial > release
bash "$script" publish
test "$(cat writes)" = $'upload 2\npublish'
rm writes
printf x >> file-1
expect_failure check
expect_failure publish
jq '.assets[0] |= (.state="starter" | .id=42 | .size=0)' release > next && mv next release
echo '{"state":"uploaded","size":10}' > asset
expect_failure publish
echo '{"state":"starter","size":0}' > asset
bash "$script" check
test ! -f writes
bash "$script" publish
test "$(cat writes)" = $'delete\nupload 1'
rm writes release
if OWNER=8 bash "$script" publish 2>error; then exit 1; fi
grep -q "changed during upload" error
test "$(cat writes)" = $'create\nupload 1\nupload 2'
rm writes release
printf x >> "$dir/$archive"
expect_failure publish
