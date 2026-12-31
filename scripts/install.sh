#!/usr/bin/env sh
# Download an ipsupport-code binary for this machine from GitHub Releases.
#
#   ./install.sh                # newest nightly build (tracks main)
#   ./install.sh latest         # newest stable release
#   ./install.sh v0.1.0         # a specific tag
#   ./install.sh nightly ~/bin/ipsupport-code   # custom destination
#
# Or straight from the web:
#   curl -fsSL https://raw.githubusercontent.com/ipsupport-llc/ipsupport-code/main/scripts/install.sh | sh
set -eu

REPO="ipsupport-llc/ipsupport-code"
TAG="${1:-nightly}"

# Where to install: an explicit 2nd arg wins; otherwise a personal bin dir —
# an existing ~/.local/bin or ~/bin, else ~/.local/bin is created. Only when
# there's no HOME do we fall back to the current directory.
if [ "${2:-}" ]; then
  DEST="$2"
elif [ -n "${HOME:-}" ]; then
  bindir=""
  for d in "$HOME/.local/bin" "$HOME/bin"; do
    [ -d "$d" ] && { bindir="$d"; break; }
  done
  [ -z "$bindir" ] && bindir="$HOME/.local/bin"
  mkdir -p "$bindir"
  DEST="$bindir/ipsupport-code"
else
  DEST="./ipsupport-code"
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
  arm64 | aarch64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  riscv64) arch=riscv64 ;;   # built for trinix only; elsewhere the release has no asset, and that is said
  *) echo "unsupported arch: $arch" >&2; exit 1 ;;
esac
case "$os" in
  darwin | linux | trinix) ;;
  *) echo "this script handles macOS/Linux/trinix; for Windows grab the .zip from Releases" >&2; exit 1 ;;
esac

# fetch URL FILE: curl where there is one, else wget (trinix has its own)
fetch() {
  if command -v curl >/dev/null 2>&1; then curl -fsSL "$1" -o "$2"; else wget -q -O "$2" "$1"; fi
}

tmp=$(mktemp -d)
# trinix's sh has no trap: there die and the end of the script do it
trap 'rm -rf "$tmp"' EXIT 2>/dev/null || :
die() { echo "$1" >&2; rm -rf "$tmp"; exit 1; }

if [ "$TAG" = "latest" ]; then
  api="https://api.github.com/repos/$REPO/releases/latest"
else
  api="https://api.github.com/repos/$REPO/releases/tags/$TAG"
fi

echo "→ resolving $TAG release for ${os}-${arch}…"
fetch "$api" "$tmp/release.json" || die "cannot download $api"
json=$(cat "$tmp/release.json")
url=$(printf '%s' "$json" | grep -o "https://[^\"]*_${os}-${arch}\.tar\.gz" | head -n1)
sums=$(printf '%s' "$json" | grep -o "https://[^\"]*checksums\.txt" | head -n1)
[ -n "$url" ] || die "no ${os}-${arch} asset in the $TAG release"
# Nothing to check a download against, nothing installed: a nightly caught
# between its uploads can list the archives before checksums.txt.
[ -n "$sums" ] || die "the $TAG release has no checksums.txt — try again in a minute"

# A release can carry more than one build for a platform — the rolling nightly
# does while a run swaps its assets, and did for days when stale ones were left
# behind. checksums.txt names the current build, so install that one rather
# than whichever the API happens to list first.
if [ -n "$sums" ]; then
  fetch "$sums" "$tmp/checksums.txt" || die "cannot download $sums"
  want=$(sed -n "s/^[0-9a-fA-F]*[ *][ *]*\(..*_${os}-${arch}\.tar\.gz\)\$/\1/p" "$tmp/checksums.txt" | head -n1)
  [ -n "$want" ] || die "checksums.txt in the $TAG release lists no ${os}-${arch} build"
  url=$(printf '%s' "$json" | grep -o "https://[^\"]*/${want}" | head -n1)
  [ -n "$url" ] || die "the $TAG release has no asset $want"
fi
file=$(basename "$url")

echo "→ downloading $file"
fetch "$url" "$tmp/$file" || die "cannot download $url"

if [ -n "$sums" ]; then
  expected=$(sed -n "s/^\([0-9a-fA-F]*\)[ *][ *]*$file\$/\1/p" "$tmp/checksums.txt")
  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$tmp/$file" | cut -d' ' -f1)
  else
    actual=$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1)
  fi
  [ -n "$expected" ] && [ "$expected" = "$actual" ] && echo "→ checksum OK" ||
    die "checksum mismatch for $file"
fi

tar -xzf "$tmp/$file" -C "$tmp" || die "cannot unpack $file"
mkdir -p "$(dirname "$DEST")"
mv "$tmp/ipsupport-code" "$DEST"
chmod +x "$DEST"
[ "$os" = darwin ] && xattr -d com.apple.quarantine "$DEST" 2>/dev/null || true

rm -rf "$tmp"

echo "→ installed: $DEST"
"$DEST" -version

# The short name: ipco, a relative symlink beside it — made only where the name
# is free (not even a dangling link), or already ours. Any other ipco, link or
# file, keeps its name.
link="$(dirname "$DEST")/ipco"
ours="$(basename "$DEST")"
if [ ! -e "$link" ] && [ ! -L "$link" ]; then
  ln -s "$ours" "$link" && echo "→ also as:   ipco"
elif [ -L "$link" ] && [ "$(readlink "$link")" = "$ours" ]; then
  echo "→ also as:   ipco"
fi

# How to run it: on PATH → by name; otherwise the full path + per-shell hint.
dir=$(cd "$(dirname "$DEST")" 2>/dev/null && pwd)
echo
case ":$PATH:" in
  *":$dir:"*)
    echo "✓ $dir is on your PATH — run it with:  ipsupport-code"
    ;;
  *)
    echo "ⓘ $dir is not on your PATH."
    echo "  run it now:    $DEST"
    case "$(basename "${SHELL:-sh}")" in
      fish)
        echo "  add to PATH:   fish_add_path $dir"
        ;;
      zsh)
        echo "  add to PATH:   echo 'export PATH=\"$dir:\$PATH\"' >> ~/.zshrc && exec zsh"
        ;;
      bash)
        rc="~/.bashrc"; [ "$os" = darwin ] && rc="~/.bash_profile"
        echo "  add to PATH:   echo 'export PATH=\"$dir:\$PATH\"' >> $rc && exec bash"
        ;;
      *)
        echo "  add to PATH:   put  export PATH=\"$dir:\$PATH\"  in your shell's startup file"
        ;;
    esac
    ;;
esac
