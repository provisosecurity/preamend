#!/usr/bin/env bash
# Build the release files into dist/:  scripts/release.sh v0.1.0
# Archives are named after `uname -s` and `uname -m`, so one command in the
# README fits every Mac and Linux machine.
set -euo pipefail
cd "$(dirname "$0")/.."
version=${1:?usage: scripts/release.sh v0.1.0}
rm -rf dist && mkdir dist
for target in Darwin_arm64 Darwin_x86_64 Linux_x86_64 Linux_aarch64 Windows_x86_64; do
  os=$(echo "${target%%_*}" | tr '[:upper:]' '[:lower:]')
  case ${target#*_} in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
  bin=preamend; [ "$os" = windows ] && bin=preamend.exe
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "dist/$bin" ./cmd/preamend
  tar -czf "dist/preamend_$target.tar.gz" -C dist "$bin" -C .. LICENSE
  rm "dist/$bin"
done
cd dist && shasum -a 256 ./*.tar.gz | sed 's# \./# #' > checksums.txt
