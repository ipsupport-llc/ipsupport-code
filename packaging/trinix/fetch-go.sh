#!/bin/sh
# packaging/trinix/fetch-go.sh DIR - the Go that builds for trinix, into DIR
# (DIR/bin/go is TRINIX_GO). For linux/amd64, from trinix's own image, by
# digest; it changes when trinix moves to another Go or changes its port.
set -eu
image=ghcr.io/ipsupport-llc/trinix-sdk:go1.27.4-a903cd9cb46a@sha256:1caa70311c1c321e6ffd80ac73437b1c92ae1ec4a088449a02a54cf3669bd6a7
[ $# -eq 1 ] || { echo "usage: packaging/trinix/fetch-go.sh DIR" >&2; exit 2; }
[ ! -e "$1" ] || { echo "fetch-go.sh: $1 is there already" >&2; exit 1; }
id=$(docker create --platform linux/amd64 "$image" none)
trap 'docker rm "$id" >/dev/null' EXIT
docker cp "$id:/go" "$1"
"$1/bin/go" version
