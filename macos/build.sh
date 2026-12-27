#!/usr/bin/env bash
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: $0 OUTPUT_DIRECTORY SIGNING_IDENTITY" >&2; exit 2; }
mkdir -p "$1"
dest=$(cd "$1" && pwd)
cd "$(dirname "$0")"
xcrun swiftc -swift-version 5 -target arm64-apple-macos13.0 -O -framework Virtualization \
  -framework Security -import-objc-header channel.h main.swift Assets.swift -o "$dest/hub-vz"
codesign --force --options runtime --entitlements entitlements.plist --sign "$2" "$dest/hub-vz"
codesign --verify --strict --verbose "$dest/hub-vz"
