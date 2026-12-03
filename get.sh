#!/usr/bin/env bash
# Installs a cell on this machine, or updates it, from a release of the
# platform:
#
#   curl -fsSL https://get.eigen-platform.com | bash
#
# Not root, it runs through sudo itself, with the terminal as its input: so
# sudo keeps it in the foreground and the installer can ask there (sudo-rs
# runs a piped "| sudo bash" in the background, where reading the terminal
# stops it for good). "| sudo bash" works too, without the questions there.
#
# That address serves a copy of this file (GitHub Pages, branch pages):
# update the copy whenever this file changes.
#
# CELL_VERSION picks a release (default: the latest), for example
# ... | CELL_VERSION=v0.2.0 bash. Other settings (CELL_*, NO_COLOR) pass
# through to deploy/install.sh the same way. The release lands in /opt/cell; settings
# and data live elsewhere, so an update only replaces that folder. The
# release before waits in /opt/cell.old until the new one is healthy and
# goes back in when it is not (E-180).
set -euo pipefail
# Read as a whole before running: a download cut short runs nothing.
{
cell_get() {
repo=${CELL_REPO:-eigen-hq/eigen-platform}
dir=/opt/cell
log=/var/log/cell-install.log
settings=/etc/cell/install.env
fail() { printf '\n  error: %s\n\n' "$*" >&2; exit 1; }

# The key that signs the releases (deploy/release-signers, E-65). Every
# release after v0.2.5 carries SHA256SUMS and its signature; this script
# installs one only when both match.
signers='cell-release namespaces="cell-release" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJAf1fP9JzJsAF+OgS11THHJw7VAEQjk/07XFARsAQ22'
# The releases from before signing, each by its commit: a moved tag changes
# nothing.
legacy() {
  case $1 in
    v0.1.0) echo 2217f8cad299de5a8eb5abf39f65cdbf07b2da15 ;;
    v0.2.0) echo 5eac9cec0a9703bf5975b09b8eb1e81ea01b02d0 ;;
    v0.2.1) echo bf7694e3b90d7e677fa5885af76813a211f7ff14 ;;
    v0.2.2) echo c9505385d58911a77837104d2cb8327aae7a0a4c ;;
    v0.2.3) echo aff97de61d32f2f6080f3d2eae300cdce2c9a528 ;;
    v0.2.4) echo 18640548d9c9bb949bc47708d3667d522b40900a ;;
    v0.2.5) echo 8ee23ea2f8b6c24f2ac59ec5e7ca26c578061dcc ;;
    *) return 1 ;;
  esac
}
sha256() { (sha256sum "$1" 2>/dev/null || shasum -a 256 "$1") | awk '{print $1}'; }

# release <version> <download dir> <dir> unpacks the release into dir once
# its signature and checksums match, with the platform image it names in
# dir/IMAGE, then removes the download dir; dir stays empty otherwise.
release() {
  local v=$1 dl=$2 to=$3 commit file=cell-$1.tar.gz sum a
  if commit=$(legacy "$v"); then
    curl -fsSL "https://github.com/$repo/archive/$commit.tar.gz" | tar xz -C "$to" --strip-components=1 ||
      fail "could not download release $v"
    rm -rf "$dl"
    return
  fi
  [[ $signers != *PLACEHOLDER* ]] || fail "this installer has no release key yet and installs only v0.2.5 or older (CELL_VERSION=v0.2.5)"
  command -v ssh-keygen >/dev/null || fail "ssh-keygen is missing, it checks the release (apt-get install openssh-client)"
  for a in SHA256SUMS SHA256SUMS.sig "$file"; do
    curl -fsSL -o "$dl/$a" "https://github.com/$repo/releases/download/$v/$a" ||
      fail "could not download $a of release $v (every release after v0.2.5 is signed)"
  done
  printf '%s\n' "$signers" >"$dl/signers"
  ssh-keygen -Y verify -f "$dl/signers" -I cell-release -n cell-release -s "$dl/SHA256SUMS.sig" <"$dl/SHA256SUMS" >/dev/null 2>&1 ||
    fail "the signature of release $v does not match the release key: refusing it"
  sum=$(awk -v f="$file" '$2 == f {print $1}' "$dl/SHA256SUMS")
  [ -n "$sum" ] && [ "$(sha256 "$dl/$file")" = "$sum" ] ||
    fail "$file does not match the signed checksums of release $v: refusing it"
  # The platform image by digest (E-215); the releases before it build their own.
  sum=$(awk -v f="cell-$v.image" '$2 == f {print $1}' "$dl/SHA256SUMS")
  if [ -n "$sum" ]; then
    curl -fsSL -o "$dl/image" "https://github.com/$repo/releases/download/$v/cell-$v.image" ||
      fail "could not download cell-$v.image of release $v"
    [ "$(sha256 "$dl/image")" = "$sum" ] || fail "cell-$v.image does not match the signed checksums of release $v: refusing it"
  fi
  tar xzf "$dl/$file" -C "$to" --strip-components=1 || fail "could not unpack release $v"
  [ -z "$sum" ] || cp "$dl/image" "$to/IMAGE"
  rm -rf "$dl"
}

# update puts the release in $new in $dir and runs its installer, which ends
# well only once the cell is healthy. Until then the release before waits in
# $dir.old; when the new one fails, it goes back in and its installer runs
# again (E-180).
update() {
  local rc=0 back
  # $dir is never gone for good: a failed step brings the release before back.
  trap 'rm -rf "$new" "$new.gone"; [ -d "$dir" ] || [ ! -d "$dir.old" ] || mv "$dir.old" "$dir"' EXIT
  # An update that did not finish left the release before it in $dir.old:
  # that stays the way back, the unfinished one goes.
  if [ -d "$dir.old" ]; then
    [ ! -d "$dir" ] || mv "$dir" "$new.gone"
    # Going back to it by hand: with the settings it ran with, kept in $dir.old
    # until it is healthy.
    [ "$(cat "$dir.old/VERSION" 2>/dev/null)" != "$version" ] || [ ! -f "$dir.old/.install.env" ] ||
      cp -p "$dir.old/.install.env" "$settings"
  elif [ -d "$dir" ]; then
    mv "$dir" "$dir.old"
    # The installer's saved settings go back with it.
    [ ! -f "$settings" ] || cp -p "$settings" "$dir.old/.install.env"
  fi
  mv "$new" "$dir"
  rm -rf "$new.gone"
  # A closed SSH session or output pipe must not stop this script before it
  # can go back: HUP is ignored, PIPE only caught (the installer keeps its own).
  trap '' HUP
  trap : PIPE
  run_install || rc=$?
  if [ "$rc" -eq 0 ]; then
    rm -rf "$dir.old"
    exit 0
  fi
  # Stopped by a person (Ctrl-C, or the pkill the lock's error names): no
  # failure, the next run goes on from $dir.old. A first install, or a rerun
  # of the same release, has no other way back.
  case $rc in 130 | 143) exit "$rc" ;; esac
  back=$(cat "$dir.old/VERSION" 2>/dev/null) || back="the release before"
  [ -d "$dir.old" ] && [ "$back" != "$version" ] || exit "$rc"
  say "the update to $version failed: going back to $back"
  # Output that went away (a closed SSH session) would stop the installer at
  # its first line; its log gets everything anyway.
  if ! { printf '\n' 2>/dev/null && printf '\n' >&2 2>/dev/null; }; then exec >/dev/null 2>&1; fi
  mv "$dir" "$new"
  mv "$dir.old" "$dir"
  rm -rf "$new"
  # It runs as a plain update, with the settings it ran with, not this run's
  # (a rejected backup target, say), and the image of its release.
  [ ! -f "$dir/.install.env" ] || mv "$dir/.install.env" "$settings"
  (unset "${!CELL_@}" OPERATOR_IMAGE OPERATOR_IMAGE_TAR; run_install) || {
    say "error: the update to $version failed, and going back to $back failed too; $dir holds $back (log: $log)"
    exit 1
  }
  say "error: the update to $version failed; the cell runs $back again (log: $log)"
  exit 1
}

# Piped into bash, stdin is this script: the installer asks on the terminal,
# when this is its foreground job.
run_install() { if on_terminal; then "$dir/deploy/install.sh" </dev/tty; else "$dir/deploy/install.sh"; fi; }
# say tells the terminal, while it is there, and the installer's log, which is
# root's own file, never a link (as the installer checks).
say() {
  printf '\n  %s\n\n' "$*" >&2 2>/dev/null || true
  [ -L "$log" ] || printf '%s get.sh: %s\n' "$(date -u +%FT%TZ)" "$*" 2>/dev/null >>"$log" || true
}

[ "$(id -u)" -eq 0 ] || fail "run as root"
for c in curl tar flock; do command -v "$c" >/dev/null || fail "$c is missing (apt-get install $c)"; done
[ ! -d "$dir/.git" ] || fail "$dir is a git clone: run deploy/install.sh there"
# One run at a time, from before the release in $dir is replaced to the end
# of the installer and of going back; the installer keeps this lock (fd 8).
exec 8>/run/cell-install.lock
flock -n 8 || fail "another installation is running: follow it with sudo tail -f /var/log/cell-install.log, or stop it with sudo pkill -f 'deploy/(install|bootstrap).sh' and run again"

version=${CELL_VERSION:-}
if [ -z "$version" ]; then
  # The latest release, from GitHub's redirect: no API call, no rate limit.
  url=$(curl -fsSIL -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
    fail "could not reach github.com to find the latest release"
  version=${url##*/}
fi
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]] || fail "no release found (got \"$version\"); set CELL_VERSION=v<x.y.z>"

new=$(mktemp -d "$dir.XXXXXX")
dl=$(mktemp -d)
trap 'rm -rf "$new" "$dl"' EXIT
release "$version" "$dl" "$new"
echo "$version" >"$new/VERSION"
chmod 755 "$new"
update
}

# on_terminal: this is the terminal's foreground job (in the background,
# reading the terminal would stop it for good).
on_terminal() {
  local fg
  fg=$(ps -o pgid=,tpgid= -p $$ 2>/dev/null | awk '{print ($1 == $2)}') || fg=0
  [ "$fg" = 1 ] && { true </dev/tty; } 2>/dev/null
}

if [ "$(id -u)" -ne 0 ]; then
  command -v sudo >/dev/null || { printf '\n  error: run this as root (sudo is missing)\n\n' >&2; exit 1; }
  # sudo drops the environment: the settings go along by name.
  keep=$(compgen -e | grep -E '^(CELL_[A-Z0-9_]+|NO_COLOR)$' | paste -sd, -) || keep=
  run=(sudo ${keep:+--preserve-env=$keep} bash -c "set -euo pipefail; $(declare -f cell_get on_terminal); cell_get")
  if on_terminal; then exec "${run[@]}" </dev/tty; fi
  exec "${run[@]}" </dev/null
fi
cell_get
}
