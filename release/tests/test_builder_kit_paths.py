"""Every repository path the kit's code reaches is in the kit.

The kit (release/builder-kit.py) is all of the repository a user's Mac has: create-installer, build-image and the
installer run from it. A file the kit's code names, by a path constant ('src/a/b', TOP / 'src' / 'a') or by an import
of a package that lives in this repository, must be in the kit too, or the user's command stops there. The references
are read from the code (Python's syntax tree), not from a list; DEVELOPER names the few that only developer commands
reach, each with the reason."""
import ast
from pathlib import Path
import re
import runpy
import subprocess
import sys
import unittest

TOP = Path(__file__).resolve().parents[2]
KIT = runpy.run_path(str(TOP / 'release' / 'builder-kit.py'))
HEADS = ('src', 'tools', 'pipeline', 'patches', 'packs', 'third_party', 'release', 'cmd', 'internal',
         'app', 'ci', 'core', 'cryptex', 'gen', 'image', 'installer', 'intel', 'metal', 'netboot', 'patcher')
IMPORT_IN_TEXT = re.compile(r'\bfrom ([A-Za-z_]\w*)[\w.]* import\b|^\s*import ([A-Za-z_]\w*)', re.M)

# (the kit file, the path it names outside the kit): reached only by a developer command
DEVELOPER = {
    ('release/builder-kit.py', 'cryptex/rebuild/client'): 'builder-kit explicitly excludes Go client packages',
    ('release/builder-kit.py', 'cryptex/rebuild/native'): 'builder-kit explicitly excludes C++ cache-rebuild worker source',
    ('release/builder-kit.py', 'cryptex/rebuild/worker'): 'builder-kit explicitly excludes worker protocol source',
    ('release/builder-kit.py', 'release/asset-build'): 'builder-kit explicitly excludes developer asset-build tools',
    ('release/builder-kit.py', 'release/host-tools/oclp-source'): 'builder-kit explicitly excludes developer oclp-source tool',
    ('release/builder-kit.py', 'release/host-tools/ripatch'): 'builder-kit explicitly excludes developer ripatch tool',
    ('release/qemu-first-boot', 'ci/vm/qemu-vm'): 'a developer QEMU first boot',
    ('release/qemu-first-boot', 'tools/bin/ssdimg'): 'a developer QEMU first boot',
    ('release/golden-run', 'tools/bin/ssdimg'): 'commit_image: the builder VM commits to an image repository; '
                                                 'build-image --here makes a bundle with src/installer/ssdimg',
    ('internal/install/recovery/installer-boot/installer-boot', 'third_party/fetch'): 'the producer of row installer_boot '
                                                                         '(the user\'s Mac runs prepare)',
    ('intel/kernel/fixes/kernel-fixes', 'third_party/fetch'): 'its build commands (kernel-foundation\'s package '
                                                           'commands); the user\'s Mac runs kernel-foundation kernel',
    ('release/host-tools/oclp-integration/oclp-integration', 'third_party/fetch'): 'reconstructs the OCLP source',
    # the user's cache rebuild runs the pinned builder archive (row shared_cache_builder, tools/hao/src/cachebuild.py),
    # not the kit's src/cache/shared-cache: these are its producers and developer commands
    ('cryptex/rebuild/make', 'tools/bin/ssdimg'): 'make --run: a developer image repository',
    ('cryptex/rebuild/package-user-inputs', 'third_party/fetch'): 'the producer of row shared_cache_builder',
    ('cryptex/rebuild/toolchain/toolchain', 'third_party/fetch'): 'the builder\'s toolchain, built by developers',
    ('cryptex/rebuild/src/dyld_rebuild/third_party.py', 'third_party/fetch'): 'the builder\'s toolchain',
    ('release/build/build', 'third_party'): 'only a target with {third_party:NAME}; make-on-mac builds none',
    ('release/build/build', 'third_party/fetch'): 'only a target with {third_party:NAME}; make-on-mac builds none',
    ('cryptex/rebuild/llvm-disasm/llvm-disasm', 'third_party'): 'the producer of row llvm_disasm',
    ('cryptex/rebuild/llvm-disasm/llvm-disasm', 'third_party/fetch'): 'the producer of row llvm_disasm',
    ('release/host-tools/oclp-integration/oclp-integration',
     'third_party/patches/OpenCore-Legacy-Patcher/target.patch'): 'reconstructs the OCLP source (row oclp_source)',
}


def tracked():
    return [t for t in subprocess.check_output(['git', '-C', str(TOP), 'ls-files'], text=True).split('\n') if t]


def python_source(path):
    if path.suffix == '.py':
        return True
    if path.suffix:
        return False
    try:
        first = path.read_bytes()[:80].split(b'\n')[0]
    except OSError:
        return False
    return first.startswith(b'#!') and b'python' in first


def joined(node):
    """'a/b/c' for X / 'a' / 'b' / 'c' (the string parts of a / chain), else None."""
    parts = []
    while isinstance(node, ast.BinOp) and isinstance(node.op, ast.Div):
        if not (isinstance(node.right, ast.Constant) and isinstance(node.right.value, str)):
            return None
        parts.insert(0, node.right.value)
        node = node.left
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        parts.insert(0, node.value)
    return '/'.join(parts) if parts else None


def references(tree):
    """(line, path) for each repository path the code names, and (line, module) for each module it imports, in
    statements or in code it hands to another Python (python -c TEXT). Docstrings are documents, not code."""
    docs = {id(n.body[0].value) for n in ast.walk(tree)
            if isinstance(n, (ast.Module, ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)) and n.body
            and isinstance(n.body[0], ast.Expr) and isinstance(n.body[0].value, ast.Constant)}
    paths, modules = [], []
    for n in ast.walk(tree):
        if isinstance(n, ast.BinOp) and isinstance(n.op, ast.Div):
            p = joined(n)
            if p:
                paths.append((n.lineno, p))
        elif isinstance(n, ast.Constant) and isinstance(n.value, str) and id(n) not in docs:
            if '/' in n.value and ' ' not in n.value:
                paths.append((n.lineno, n.value))
            for a, b in IMPORT_IN_TEXT.findall(n.value) if 'import' in n.value else ():
                modules.append((n.lineno, a or b))
        elif isinstance(n, ast.Import):
            modules += [(n.lineno, a.name.split('.')[0]) for a in n.names]
        elif isinstance(n, ast.ImportFrom) and n.level == 0 and n.module:
            modules.append((n.lineno, n.module.split('.')[0]))
    return paths, modules


def outside_the_kit():
    files = tracked()
    kit = {t for t in files if KIT['selected'](t)}
    folders = {str(p) for t in files for p in Path(t).parents if str(p) != '.'}
    # a module of this repository: a package folder (NAME/__init__.py) or a module file (NAME.py)
    homes = {}
    for t in files:
        p = Path(t)
        name = p.parent.name if p.name == '__init__.py' else p.stem if p.suffix == '.py' else None
        if name and '/tests/' not in '/' + t:
            homes.setdefault(name, []).append(t)
    found = []
    for t in sorted(kit):
        if not python_source(TOP / t):
            continue
        try:
            tree = ast.parse((TOP / t).read_text())
        except (SyntaxError, UnicodeDecodeError, ValueError):
            continue
        paths, modules = references(tree)
        for line, p in paths:
            p = p.strip('/')
            if p.split('/')[0] not in HEADS or p in kit or p not in set(files) | folders:
                continue
            if '/' not in p and p not in ('src', 'tools', 'pipeline', 'patches', 'packs', 'third_party'):
                continue
            if p in folders and any(k.startswith(p + '/') for k in kit):
                continue
            if (t, p) not in DEVELOPER:
                found.append('%s:%d names %s' % (t, line, p))
        for line, m in modules:
            if m in sys.stdlib_module_names or m not in homes:
                continue
            if not any(h in kit for h in homes[m]) and (t, 'import ' + m) not in DEVELOPER:
                found.append('%s:%d imports %s (%s)' % (t, line, m, ', '.join(homes[m][:2])))
    return found


class KitPathsTests(unittest.TestCase):
    def test_every_path_the_kit_names_is_in_the_kit(self):
        self.assertEqual(outside_the_kit(), [])

    def test_the_developer_exceptions_still_exist(self):
        """A stale exception would hide a new reference: each one is still named by its file and still outside."""
        files = set(tracked())
        kit = {t for t in files if KIT['selected'](t)}
        for (where, path), why in DEVELOPER.items():
            self.assertIn(where, kit, why)
            text = (TOP / where).read_text()
            if path.startswith('import '):
                self.assertIn(path.split()[1], text, (where, path))
                continue
            self.assertIn(path.split('/')[0], HEADS)
            self.assertTrue(path in text or "'%s'" % path.split('/')[-1] in text, (where, path))
            self.assertNotIn(path, kit, (where, path, 'now in the kit: drop the exception'))

    def test_the_user_commands_find_their_tools(self):
        """The files the user's commands run by name, checked directly (the reason this test exists: a kit
        without them stopped create-installer at its first made-on-Mac row)."""
        kit = {t for t in tracked() if KIT['selected'](t)}
        for need in ('release/host-tools/userspace-payload/userspace-payload',   # make-on-mac, unpack/ipsw-stream
                     'release/build/build', 'release/build/targets.json', 'release/build/outputs.lock',     # make-on-mac: release/build/build NAME
                     'third_party/llvm-toolchain/compilers.py'):          # release/build/build's toolchain record
            self.assertIn(need, kit)

    def test_a_readme_the_kit_reads_is_in_the_kit(self):
        """A kit file that names 'README.md' (a unit's Revisions list, a copy into a row) finds one in the kit in its
        own folder or above: metallib's revision() stopped make-on-mac when the kit left every document out.
        release/patches.py (recipe READMEs, checked by developers) and release/build/targets.json (release/build/build sources) are
        the known others."""
        kit = {t for t in tracked() if KIT['selected'](t)}
        missing = []
        for name in sorted(kit - {'release/patches.py', 'release/build/targets.json'}):
            try:
                text = (TOP / name).read_text()
            except (UnicodeDecodeError, OSError):
                continue
            if re.search(r'''['"]README\.md['"]''', text):
                if not any(str(p / 'README.md') in kit for p in Path(name).parents if str(p) != '.'):
                    missing.append(name)
        self.assertEqual(missing, [])
        for doc in KIT['READ_DOCS']:
            self.assertIn(doc, kit)


if __name__ == '__main__':
    unittest.main()
