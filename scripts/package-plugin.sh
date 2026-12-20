#!/usr/bin/env bash
set -euo pipefail

tag=$1
out=$2
number='(0|[1-9][0-9]*)'
if [[ ! "$tag" =~ ^v${number}[.]${number}[.]${number}$ ]]; then
    echo "Expected a vX.Y.Z release tag" >&2
    exit 1
fi

# Inspect the bundle that passed both Mattermost installations.
version=${tag#v}
if ! tar -xOzf build/plugin.tar.gz plugin.json |
    jq -e --arg version "$version" '.id == "app.ummka.push" and .version == $version' >/dev/null; then
    echo "Expected Ummka Push $version in build/plugin.tar.gz" >&2
    exit 1
fi

archive="ummka-push-$version.tar.gz"
mkdir -p "$out"
cp build/plugin.tar.gz "$out/$archive"
cd "$out"
sha256sum "$archive" > "$archive.sha256"
