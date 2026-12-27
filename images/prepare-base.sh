#!/usr/bin/env bash
# Run inside a clean Linux release builder of the guest architecture.
# Base input is a reviewed set of ELF binaries and terminal definitions.
set -euo pipefail
umask 022
[[ $# -ge 2 ]] || { echo "usage: $0 OPENCODE BASE.tar [EXTRA_ELF ...]" >&2; exit 2; }
out=$(realpath -m "$2")
[[ ! -e $out ]]
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$stage"/{bin,sbin,usr/bin,usr/local/bin,proc,sys,dev,tmp,run,home,root,workspace,etc}

# Only run ldd on authenticated builder inputs.
dependencies() {
  local libs dep
  if ! libs=$(ldd "$1" 2>&1); then
    [[ $libs == *"not a dynamic executable"* || $libs == *"statically linked"* ]] || return 1
    return
  fi
  [[ $libs != *"not found"* ]]
  while IFS= read -r dep; do
    cp -L --parents "$dep" "$stage"
  done < <(awk '/=> \// {print $3} $1 ~ /^\// {print $1}' <<<"$libs")
}

for name in busybox bash tmux rg node git tini resize2fs; do
  file=$(command -v "$name")
  dest=usr/bin
  case "$name" in busybox|bash) dest=bin ;; esac
  install -m 0755 "$file" "$stage/$dest/$name"
  dependencies "$file"
done
dependencies "$1"
for file in "${@:3}"; do
  dependencies "$file"
done
# OpenCode extracts the OpenTUI renderer at runtime. Its shared objects do
# not appear in ldd output for the CLI, and ACP alone does not exercise them.
libdir="/lib/$(uname -m)-linux-gnu"
cp -L --parents "$libdir"/{librt.so.1,libdl.so.2,libpthread.so.0,libutil.so.1} "$stage"
while IFS= read -r app; do
  case "$app" in su|sudo|login|passwd|busybox|bash) continue ;; esac
  ln -s busybox "$stage/bin/$app"
done < <(busybox --list)
for app in sh ip mount mkdir chown chmod sync poweroff touch; do
  [[ -x $stage/bin/$app ]] || { echo "BusyBox lacks $app" >&2; exit 1; }
done
cp -rL --parents /lib/terminfo /usr/lib/locale/C.utf8 "$stage"
printf 'root:x:0:0:root:/root:/bin/sh\nagent:x:1000:1000:agent:/home/agent:/bin/bash\n' >"$stage/etc/passwd"
printf 'root:x:0:\ntty:x:5:\nagent:x:1000:\n' >"$stage/etc/group"
printf '127.0.0.1 localhost\n' >"$stage/etc/hosts"
tar --sort=name --mtime=@1700000000 --owner=0 --group=0 --numeric-owner -cf "$out" -C "$stage" .
