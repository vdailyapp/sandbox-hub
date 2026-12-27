#!/usr/bin/env bash
# Package only the runtime components from this checkout. Supply a signed
# guest image separately, after reviewing its kernel, agents and dependencies.
set -euo pipefail
umask 022
cd "$(dirname "$0")/.."
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) platform=linux-x86_64; arch=amd64 ;;
  Darwin-arm64) platform=macos-arm64; arch=arm64 ;;
  *) echo 'Build on Linux x86_64 or Apple Silicon' >&2; exit 2 ;;
esac

mkdir -p dist
temp=$(mktemp -d)
trap 'rm -r -- "$temp"' EXIT
out="$temp/sandbox-hub-$platform"
mkdir -p "$out/images"
cp LICENSE README.md "$out/"
cp images/{build.py,release.py,prepare-base.sh,hub-init} "$out/images/"
(
  cd guest
  go mod download
  go mod verify
  export CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOPROXY=off
  go build -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$out/hub-guestd" .
  {
    echo 'Go standard library'
    # Debian packages the Go license outside GOROOT. x/net carries the
    # same Go Authors license and is always a dependency of the guest.
    license="$(go env GOROOT)/LICENSE"
    if [[ ! -f $license ]]; then license="$(go list -m -f '{{.Dir}}' golang.org/x/net)/LICENSE"; fi
    cat "$license"
    go list -mod=readonly -deps -f '{{if .Module}}{{if not .Module.Main}}{{.Module.Path}} {{.Module.Version}} {{.Module.Dir}}{{end}}{{end}}' . |
      LC_ALL=C sort -u |
      while read -r mod version dir; do
        [[ -n $mod ]] || continue
        printf '\n%s %s\n' "$mod" "$version"
        if [[ -f $dir/LICENSE ]]; then cat "$dir/LICENSE"; else cat "$dir/LICENSE.md"; fi
      done
  } > "$out/THIRD-PARTY.txt"
)

if [[ $platform == linux-x86_64 ]]; then
  linux/build.sh "$out"
else
  # This ad-hoc signature is for CI verification only. A deployment signs
  # with its own trusted identity before signing the complete bundle.
  macos/build.sh "$out" -
  cp macos/entitlements.plist "$out/"
fi

COPYFILE_DISABLE=1 tar -czf "dist/sandbox-hub-$platform.tar.gz" -C "$temp" "sandbox-hub-$platform"
