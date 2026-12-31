# ipsupport-code for trinix

[trinix](https://trinixos.com) is one of the release's platforms, on x86_64 and
riscv64. Go does not know it, so its binaries are built by a Go that does:

    sh packaging/trinix/fetch-go.sh /tmp/trinix-go      # linux/amd64, needs docker
    make release TRINIX_GO=/tmp/trinix-go/bin/go

Without `TRINIX_GO` the trinix targets are left out, and the build says so.

In CI, the nightly and the release build trinix in a job of its own: it can
read the repository and nothing else, so the image's Go never sees the
release token or the other platforms' binaries. The publishing job builds the
rest, adds the two trinix binaries when that job succeeded (`make package`),
and publishes either way: a trinix failure leaves a release without trinix,
not without a release.

- `build.sh` builds one machine's binary. Two builds of one commit are the same
  bytes.
- `deps.py` gives trinix to the modules that name their systems one by one
  (golang.org/x/sys, x/term, bubbletea, ...): copies of them in `dist/`, used
  through a `go.work`. `go.mod` and the sources stay as they are. When an
  update of a module moves a file it changes, it stops with the file's name.
- `overlay/` is what golang.org/x/sys/unix lacks.

On trinix there is no sandbox for `run` (`internal/sandbox`), and no pasting
of images from the clipboard.
