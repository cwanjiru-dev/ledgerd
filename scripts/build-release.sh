#!/usr/bin/env bash
# Builds release archives and SHA256SUMS into dist/.
#   scripts/build-release.sh v0.2.0
# Used by .github/workflows/release.yml; runnable locally for a dry run.
set -euo pipefail

version=${1:?usage: build-release.sh <version tag>}
targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64)

rm -rf dist build
mkdir -p dist build
for target in "${targets[@]}"; do
  goos=${target%/*}
  goarch=${target#*/}
  ext=""
  [[ $goos == windows ]] && ext=".exe"
  name="ledgerd_${version}_${goos}_${goarch}"
  mkdir -p "build/$name"
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch \
    go build -trimpath -ldflags "-s -w -X main.version=${version}" \
    -o "build/$name/ledgerd$ext" ./cmd/ledgerd
  cp README.md LICENSE CHANGELOG.md "build/$name/"
  if [[ $goos == windows ]]; then
    (cd build && zip -qr "../dist/$name.zip" "$name")
  else
    tar -C build -czf "dist/$name.tar.gz" "$name"
  fi
done
(cd dist && sha256sum -- * > SHA256SUMS)
rm -rf build
ls -l dist
