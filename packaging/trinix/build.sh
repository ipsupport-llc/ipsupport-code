#!/bin/sh
# packaging/trinix/build.sh amd64|riscv64 OUTPUT - ipsupport-code for trinix.
# GO is the go command of a Go that knows GOOS=trinix for that machine. The
# modules come from the module cache or the network, checked by go.sum; what
# is changed in them is in deps.py.
set -eu
cd "$(dirname "$0")/../.."
case ${1:-} in
amd64 | riscv64) arch=$1 ;;
*) echo "usage: packaging/trinix/build.sh amd64|riscv64 OUTPUT" >&2; exit 2 ;;
esac
: "${2:?an output file}" "${GO:?the go command of a Go with GOOS=trinix}"
unset GOROOT                    # another Go's, perhaps: this one knows its own
export GO GOTOOLCHAIN=local CGO_ENABLED=0
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
work=$PWD/dist/.trinix-$arch       # not dist/ipsupport-code-*: no binary of a release
dir=$(cd "$(dirname "$2")" && pwd)
out=$dir/$(basename "$2")
"$GO" mod download
python3 packaging/trinix/deps.py "$PWD" "$work"
GOWORK=$work/go.work GOOS=trinix GOARCH=$arch GOFLAGS= "$GO" build -trimpath -buildvcs=false \
    -ldflags "-s -w -buildid= -X main.version=$version" -o "$out" ./cmd/agent
