#!/usr/bin/env python3
"""deps.py SRC OUT: GOOS=trinix for the modules ipsupport-code is built with.

The sources and go.mod stay as they are. Modules that name their systems
one by one (golang.org/x/sys, x/term, bubbletea, ...) are copied from the
module cache into OUT and taught trinix: "|| trinix" on build lines, a few
new files. OUT/go.work uses SRC with replace lines for the copies; build
with GOWORK=OUT/go.work. A module update that moves one of these files
stops here, by name, and not in a program that misbehaves.
"""
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
SRC = Path(os.path.abspath(sys.argv[1]))  # as given: go compares it with its cwd
OUT = Path(sys.argv[2]).resolve()
GO = os.environ.get('GO', 'go')
ENV = dict(os.environ, GOWORK='off', GOTOOLCHAIN='local', GOFLAGS='-mod=mod')

# module -> list of edits:
#   ('add', file)      put "|| trinix" on the file's build line
#   ('exclude', file)  put "&& !trinix" on it
#   ('new', file, src) a new file: src is a path under overlay/ or text
EDITS = {
    'golang.org/x/sys': [
        ('new', 'unix/syscall_trinix.go', 'overlay/x-sys-unix/syscall_trinix.go'),
        ('new', 'unix/machine_trinix_amd64.go', 'overlay/x-sys-unix/machine_trinix_amd64.go'),
        ('new', 'unix/machine_trinix_riscv64.go', 'overlay/x-sys-unix/machine_trinix_riscv64.go'),
        ('add', 'unix/fdset.go'),
    ],
    'golang.org/x/term': [
        ('add', 'term_unix.go'),
        ('add', 'term_unix_other.go'),
        ('exclude', 'term_unsupported.go'),
    ],
    'github.com/mattn/go-isatty': [
        ('add', 'isatty_tcgets.go'),
    ],
    'github.com/muesli/termenv': [
        ('add', 'termenv_unix.go'),
        ('add', 'termenv_posix.go'),
        ('new', 'constants_trinix.go',
         'package termenv\n\n'
         'import "golang.org/x/sys/unix"\n\n'
         'const (\n\ttcgetattr = unix.TCGETS\n\ttcsetattr = unix.TCSETS\n)\n'),
    ],
    'github.com/charmbracelet/bubbletea': [
        ('add', 'signals_unix.go'),
        ('add', 'tty_unix.go'),
    ],
    'github.com/muesli/cancelreader': [
        ('add', 'cancelreader_unix.go'),
        ('add', 'cancelreader_select.go'),
        ('exclude', 'cancelreader_default.go'),
    ],
    'github.com/charmbracelet/x/term': [
        ('add', 'term_unix.go'),
        ('add', 'term_unix_other.go'),
        ('exclude', 'term_other.go'),
    ],
    'github.com/atotto/clipboard': [
        ('add', 'clipboard_unix.go'),
    ],
}

HEADER = ('// Copyright 2026 The Go Authors. All rights reserved.\n'
          '// Use of this source code is governed by a BSD-style\n'
          '// license that can be found in the LICENSE file.\n\n')


def go(*args):
    return subprocess.run([GO, *args], cwd=SRC, env=ENV, check=True,
                          stdout=subprocess.PIPE, text=True).stdout.strip()


def build_line(path, how):
    text = path.read_text()
    m = re.search(r'^//go:build (.+)$', text, re.M)
    if m:
        expr = m.group(1)
        new = f'({expr}) || trinix' if how == 'add' else f'({expr}) && !trinix'
        text = text[:m.start(1)] + new + text[m.end(1):]
    m = re.search(r'^// \+build (.+)$', text, re.M)
    if m:
        if how == 'add':
            text = text[:m.end(1)] + ' trinix' + text[m.end(1):]
        else:
            text = text[:m.end(1)] + '\n// +build !trinix' + text[m.end(1):]
    if not re.search(r'^//(go:build| \+build) ', text, re.M):
        raise SystemExit(f'deps: no build line in {path}')
    path.write_text(text)


def main():
    OUT.mkdir(parents=True, exist_ok=True)
    replaces = []
    for mod, edits in EDITS.items():
        info = go('list', '-m', '-f', '{{.Version}}\t{{.Dir}}', mod).split('\t')
        if len(info) < 2 or not info[1]:
            go('mod', 'download', mod)
            info = go('list', '-m', '-f', '{{.Version}}\t{{.Dir}}', mod).split('\t')
        version, src = info[0], Path(info[1])
        dst = OUT / (mod.replace('/', '_') + '@' + version)
        if dst.exists():
            shutil.rmtree(dst)
        shutil.copytree(src, dst)
        for base, _, files in os.walk(dst):
            os.chmod(base, 0o755)
            for f in files:
                os.chmod(Path(base) / f, 0o644)
        for e in edits:
            if e[0] in ('add', 'exclude'):
                build_line(dst / e[1], e[0])
            else:
                body = e[2]
                if body.startswith('overlay/'):
                    body = (HERE / body).read_text()
                else:
                    body = HEADER + '//go:build trinix\n\n' + body
                if (dst / e[1]).exists():
                    # the module has it now: look at theirs before writing ours over it
                    raise SystemExit(f'deps: {mod} has {e[1]} already')
                (dst / e[1]).write_text(body)
        replaces.append((mod, dst))
    gover = go('list', '-m', '-f', '{{.GoVersion}}')
    work = [f'go {gover}', '', f'use {json.dumps(str(SRC))}', '']
    # relative to go.work: the paths land in the binary's build info, and
    # two trees' builds are to be the same
    work += [f'replace {m} => ./{d.name}' for m, d in replaces]
    (OUT / 'go.work').write_text('\n'.join(work) + '\n')
    print(f'deps: {len(replaces)} modules in {OUT}, go.work written')


main()
