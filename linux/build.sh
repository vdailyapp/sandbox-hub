#!/usr/bin/env bash
set -euo pipefail
[[ $# == 1 ]] || { echo "usage: $0 OUTPUT_DIRECTORY" >&2; exit 2; }
mkdir -p "$1"
dest=$(realpath "$1")
cd "$(dirname "$0")"
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOPROXY=off go build \
  -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$dest/hub-sandbox" .
cp hub-sandbox.service "$dest/"
