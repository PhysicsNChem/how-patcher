#!/usr/bin/env python3.14
"""Deterministic builder source snapshot, read exclusively from a Git commit.

The kit holds what the build reads, never documents: Markdown files stay out (except licence and notice files, which
the kit must carry, and the READ_DOCS the build reads), and the commit it names is its content's (content_commit), so a commit that changes only
documents gives the same kit, byte for byte."""
import gzip
import io
import json
from pathlib import Path
import re
import subprocess
import tarfile

ROOTS = ('release/', 'patches/',
         'ci/contract/', 'intel/kernel/foundation/',
         'intel/kernel/kc-binder/', 'metal/live-text/', 'cryptex/rebuild/',
         'cryptex/seal/cachefix/data/', 'internal/install/efi/opencore/data/',
         'release/seeds/first-boot-seeds/', 'internal/install/recovery/gg-recovery/', 'metal/shaders/metallib/',
         'internal/install/recovery/installer-boot/')
ROOTS += ('metal/adapter/',)
# what the user's Mac runs from src/: the userspace producer (make-on-mac, unpack/ipsw-stream), the bundle format
# (build-image's ssdimg bundle), the kernel fixes kernel-foundation and kc-binder load, release/build/build for the rows
# make-on-mac builds (its table, lock and compiler record), and the NetBoot server (create-installer --netboot)
ROOTS += ('intel/kernel/fixes/',)
FILES = ('LICENSE', 'NOTICE.md', 'release/build/build', 'release/build/targets.json', 'release/build/outputs.lock',
         'third_party/llvm-toolchain/compilers.py',
         'intel/display/display-state/install_dss.py')
LICENCE = re.compile(r'(LICEN[CS]E|NOTICE|COPYING)', re.I)    # documents the kit carries: licences and notices
# documents the build reads: metallib's and the shared cache's revision (their Revisions list), the adapter's copy
READ_DOCS = ('metal/shaders/metallib/README.md', 'cryptex/rebuild/README.md', 'metal/adapter/README.md')


def selected(name):
    parts = Path(name).parts
    if not name.startswith(ROOTS) and name not in FILES:
        return False
    if any(p in ('tests', '__pycache__', '.DS_Store') for p in parts):
        return False
    if name in READ_DOCS:
        return True
    if name.endswith('.md') and not LICENCE.match(parts[-1]):
        return False   # a document: nothing the build runs reads one (but READ_DOCS)
    if name == 'metal/shaders/metallib/shader-runtime-helpers/assemble.c':
        return True  # runtime-build records its prebuilt assembler's source hash
    if name.startswith(('cryptex/rebuild/client/', 'cryptex/rebuild/native/', 'cryptex/rebuild/worker/',
                        'release/asset-build/', 'release/host-tools/oclp-source/', 'release/host-tools/ripatch/')):
        return False
    if name.endswith(('.c', '.h', '.cpp', '.m', '.mm', '.swift', '.o', '.S', '.go')):
        return False
    return True


def listing(top, commit):
    """[(mode, blob, path)] of the files of COMMIT the kit takes."""
    out = subprocess.check_output(['git', '-C', str(top), 'ls-tree', '-r', '--full-tree', commit], text=True)
    rows = [(line.split()[0], line.split()[2], line.split('\t', 1)[1]) for line in out.splitlines()]
    return [r for r in rows if selected(r[2])]


def content_commit(top, commit):
    """The oldest first-parent ancestor of COMMIT whose kit files are COMMIT's (every commit after it changed only
    what the kit leaves out): the commit the kit names, so documents-only commits name the same one."""
    want = listing(top, commit)
    found = commit
    for c in subprocess.check_output(['git', '-C', str(top), 'rev-list', '--first-parent', commit],
                                     text=True).split()[1:]:
        if listing(top, c) != want:
            break
        found = c
    return found


def build(top, commit, output, extras=None):
    """Write a normalized gzip/tar; neither ignored nor working-tree bytes enter it. It names its content's commit
    (content_commit), not COMMIT, when later commits changed only documents."""
    commit = subprocess.check_output(['git', '-C', str(top), 'rev-parse', commit + '^{commit}'], text=True).strip()
    commit = content_commit(top, commit)
    raw = subprocess.check_output(['git', '-C', str(top), 'archive', '--format=tar', commit])
    entries = {}
    with tarfile.open(fileobj=io.BytesIO(raw)) as source:
        for member in source:
            if not selected(member.name) or member.isdir():
                continue
            if not member.isfile():
                raise ValueError('builder kit requires regular source files: ' + member.name)
            entries[member.name] = (source.extractfile(member).read(), 0o755 if member.mode & 0o111 else 0o644)
    for name, data in (extras or {}).items():
        entries[name] = (data, 0o644)
    entries['release/SOURCE_COMMIT'] = ((commit + '\n').encode(), 0o644)
    entries['.hao-source'] = ((json.dumps({'commit': commit, 'dirty': False}, sort_keys=True) + '\n').encode(), 0o644)
    with Path(output).open('wb') as stream, gzip.GzipFile(filename='', fileobj=stream, mode='wb', mtime=0) as compressed:
        with tarfile.open(fileobj=compressed, mode='w', format=tarfile.USTAR_FORMAT) as archive:
            for name, (data, mode) in sorted(entries.items()):
                info = tarfile.TarInfo(name)
                info.size, info.mode, info.mtime = len(data), mode, 0
                archive.addfile(info, io.BytesIO(data))
    return sorted(entries)


BUNDLE = 'hao-%s.tar'


def sha256_file(path):
    import hashlib
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for block in iter(lambda: f.read(1 << 20), b''):
            h.update(block)
    return h.hexdigest()


def write_bundle(output, members):
    """A deterministic tar (POSIX pax, the given order, mtime 0, uid and gid 0, mode 0644, no compression) of
    MEMBERS, [(name, Path)]: plain file names only."""
    with tarfile.open(output, 'w', format=tarfile.PAX_FORMAT) as archive:
        for name, path in members:
            if Path(name).name != name or name.startswith(('.', '-')):
                raise ValueError('bundle member is not a plain file name: ' + name)
            info = tarfile.TarInfo(name)
            info.size, info.mode, info.mtime, info.uid, info.gid, info.uname, info.gname = (
                path.stat().st_size, 0o644, 0, 0, 0, '', '')
            with open(path, 'rb') as f:
                archive.addfile(info, f)


