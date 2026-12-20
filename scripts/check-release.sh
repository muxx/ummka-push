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

# Exercise the exact publication commands offline, including partial retries.
script="$PWD/scripts/release.sh"
cd "$out"
export GITHUB_REPOSITORY=example/test GITHUB_REF_NAME="v$version" GITHUB_SHA=original
export PATH="$out:$PATH"
cat > gh <<'STUB'
#!/usr/bin/env bash
set -eu
case "$1 $2" in
    "api repos/example/test/commits/refs%2Ftags%2F$GITHUB_REF_NAME") echo "${MOCK_SHA:-original}" ;;
    "api repos/example/test/releases/assets/42") cat ../../asset ;;
    "api --method") echo "$*" >> ../../writes ;;
    "release view")
        if [[ ! -f ../../release ]]; then echo "release not found" >&2; exit 1; fi
        cat ../../release ;;
    "release download") cat "../../$7" ;;
    "release create"|"release upload"|"release edit") echo "$*" >> ../../writes ;;
    *) exit 2 ;;
esac
STUB
chmod +x gh
expect_failure() {
    if bash "$script" "$1" >/dev/null 2>&1; then
        echo "Unexpected release success" >&2
        exit 1
    fi
    test ! -f writes
}
MOCK_SHA=moved expect_failure tag
MOCK_SHA=moved expect_failure check
MOCK_SHA=moved expect_failure publish
bash "$script" check
test ! -f writes
bash "$script" publish
grep -Fx "release create v$version $archive $archive.sha256 --repo example/test --verify-tag --generate-notes" writes
rm writes

echo '{"assets":[],"isImmutable":true}' > release
expect_failure check
cp "$dir/$archive" .
printf '{"assets":[{"name":"%s","state":"uploaded"}],"isDraft":true}\n' "$archive" > release
bash "$script" publish
grep -Fx "release upload v$version $archive.sha256 --repo example/test" writes
grep -Fx "release edit v$version --repo example/test --tag v$version --verify-tag --draft=false" writes
rm writes
cp "$dir/$archive.sha256" .
printf '{"assets":[{"name":"%s","state":"uploaded"},{"name":"%s.sha256","state":"uploaded"}]}\n' "$archive" "$archive" > release
bash "$script" publish
test ! -f writes
printf x >> "$archive"
expect_failure check
expect_failure publish
printf '{"assets":[{"name":"%s","state":"starter","size":0,"apiUrl":"https://api.github.com/repos/example/test/releases/assets/42"}]}\n' "$archive" > release
echo '{"state":"uploaded","size":10}' > asset
expect_failure publish
echo '{"state":"starter","size":0}' > asset
bash "$script" check
test ! -f writes
bash "$script" publish
grep -Fx "api --method DELETE repos/example/test/releases/assets/42" writes
grep -Fx "release upload v$version $archive $archive.sha256 --repo example/test" writes
rm writes release
printf x >> "$dir/$archive"
expect_failure publish
