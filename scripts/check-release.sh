#!/usr/bin/env bash
set -euo pipefail

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
version=$(jq -er .version plugin/plugin.json)
archive="ummka-push-$version.tar.gz"
bash scripts/package-plugin.sh "v$version" "$out"
cmp build/plugin.tar.gz "$out/$archive"
(cd "$out" && sha256sum -c "$archive.sha256")

printf x >> "$out/$archive"
if (cd "$out" && sha256sum -c "$archive.sha256") >/dev/null 2>&1; then
    echo "Accepted a modified plugin" >&2
    exit 1
fi

for tag in "v1$version" "v0$version" "$version" "v$version-rc.1" "v$version.1"; do
    if bash scripts/package-plugin.sh "$tag" "$out" >/dev/null 2>&1; then
        echo "Accepted unexpected release tag $tag" >&2
        exit 1
    fi
done
