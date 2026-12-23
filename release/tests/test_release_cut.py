"""release/release-cut: every row of an assembly classified by content and by build record; release.json and its
staged assets.
python3.14 -I -B -m unittest discover -s release/tests -k release"""
import contextlib
import io
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest

TOP = Path(__file__).resolve().parents[2]
R = runpy.run_path(str(TOP / 'release' / 'release-cut'))
ASSEMBLY = TOP / 'profiles/mbp92-26B131.json'
RELEASE_ASSEMBLY = TOP / 'profiles/mbp92-26B131-beta-v0.0.1.json'
DEV_ASSEMBLY = TOP / 'profiles/dev-mbp92-26B131-beta-v0.0.1.json'
CONTENT = {"ours", "made-on-mac", "download", "harvested", "in-checkout", "dev-local", "private-input", "pending"}
STORE = not os.environ.get('HAO_CI') and (TOP / 'store/artifacts').is_dir()
# The region test needs the pinned region artifact itself (and its build.json, for its producer commit), not just
# a store/artifacts directory: a store fetched only in part has the directory and none of the artifacts.
_REGION_ROW = TOP / 'release/inputs/common/swift_guest_region_26B131'
_REGION_ARTIFACT = TOP / _REGION_ROW.read_text().splitlines()[-1].split()[1] if _REGION_ROW.is_file() else Path()
STORE_REGION = STORE and _REGION_ARTIFACT.is_file() and (_REGION_ARTIFACT.parent / 'build.json').is_file()


_LEDGER = tempfile.TemporaryDirectory()


def setUpModule():
    # release-cut --write refuses while the laptops' swap ledger has a proven, unresolved swap (release/swaps.py
    # gate); these tests are about the release, so they run against an empty ledger.
    os.environ['HAO_SWAP_LEDGER'] = str(Path(_LEDGER.name) / 'ledger.tsv')


def tearDownModule():
    os.environ.pop('HAO_SWAP_LEDGER', None)
    _LEDGER.cleanup()

class ReleaseCut(unittest.TestCase):
    def test_archive_gaps_finds_what_a_users_mac_cannot_rebuild(self):
        # a payload row unpacked from an archive (strip 1, into the parent): an empty folder the row counts but the
        # archive cannot carry stops a user's build at the row; the row's "# hash: without" or made-on-Mac files clear it
        import tarfile
        with tempfile.TemporaryDirectory() as d:
            d = Path(d)
            (d / 'art' / 'payload' / 'lib').mkdir(parents=True)
            (d / 'art' / 'payload' / 'lib' / 'a.dylib').write_bytes(b'a')
            (d / 'art' / 'payload' / 'defs').mkdir()                       # empty
            (d / 'art' / 'payload' / 'made').mkdir()
            (d / 'art' / 'payload' / 'made' / 'stub').write_bytes(b's')     # made on the Mac
            with tarfile.open(d / 'art' / 'pub.tar.gz', 'w:gz') as t:
                t.add(d / 'art' / 'payload' / 'lib' / 'a.dylib', 'top/payload/lib/a.dylib')
            entry = {'source': '../pub.tar.gz', 'unpack': {'strip': 1, 'into': 'parent'},
                     'made_on_mac_files': [{'path': 'payload/made'}]}
            lock = d / 'lock'; lock.mkdir()
            (lock / 'r').write_text('# hash: without nothing\n')
            bad = R['archive_gaps']('r', d / 'art' / 'payload', d / 'art' / 'pub.tar.gz', entry, lock)
            self.assertEqual(len(bad), 1)
            self.assertIn('payload/defs', bad[0])
            (lock / 'r').write_text('# hash: without defs\n')
            self.assertEqual(R['archive_gaps']('r', d / 'art' / 'payload', d / 'art' / 'pub.tar.gz', entry, lock), [])

    def test_missing_rows_are_reported(self):
        self.assertEqual(R['classify']('nothing', None)[0], 'missing')
        self.assertEqual(R['classify']('gone', (TOP, ('0' * 64, str(TOP / 'store/artifacts/none/x'))))[0], 'missing')

    def test_assembly_rows_cover_the_set_and_donors(self):
        rows = [r for r, _ in R['rows_for'](ASSEMBLY)]
        for want in ('darwin27_kernel', 'hao_runtime', 'golden_gate_userspace', 'oclp_hardware', 'tahoe_native_donors'):
            self.assertIn(want, rows)
        self.assertEqual(len(rows), len(set(rows)))

    def test_release_rows_add_the_builders_rows_and_apple_inputs(self):
        rows = [r for r, _ in R['release_rows'](ASSEMBLY)]
        for want in ('kdk', 'python_arm64', 'python_x86_64', 'python_site', 'fl', 'opencore_release',
                     'efi_record', 'efi_record_license', 'ocbinarydata_hfsplus', 'virtualsmc_release',
                     'ipsw_27_0', 'installer'):
            self.assertIn(want, rows)
        self.assertEqual(len(rows), len(set(rows)))

    def test_install_profile_uses_inputs_not_a_prebuilt_apple_cache(self):
        assembly=TOP/'profiles/mbp92-26B131-beta-v0.0.1.json'
        rows=dict(R['release_rows'](assembly))
        for row in ('shared_cache_builder','swift_metadata_catalog','hao_runtime_fold_catalog'):
            self.assertIn(row,rows);self.assertEqual(R['classes']()[row]['class'],'ours')
        self.assertNotIn('rebuilt_cache_catalog',rows)
        # Userspace cryptex stubs and OpenCore still consume the stock payload's shared files.
        self.assertIn('hao_runtime',rows)
        P = runpy.run_path(str(TOP / 'release' / 'patches.py'))
        recipes = P['names'](str(TOP / 'release/profiles/beta-v0.0.1.json'))
        self.assertIn('hao-runtime-fold-catalog',recipes)
        self.assertNotIn('hao-runtime',recipes)

    def test_cache_rebuild_is_an_explicit_post_install_input(self):
        config = R['cache_rebuild_config'](RELEASE_ASSEMBLY)
        rows = dict(R['release_rows'](RELEASE_ASSEMBLY))
        self.assertEqual(config['build'], '26B131')
        self.assertEqual(len(config["files"]), 36)      # the pinned OCLP-Metal family (48F35CB1, witness-table catalog, guest provider v3, guest records in the region file)
        for row in config['rows'].values():
            self.assertIn(row, rows)
            want = 'pending' if row == 'shared_cache_relocate' else 'ours'
            self.assertEqual(R['classes']()[row]['class'], want, row)
        self.assertNotIn('rebuilt_cache_catalog', config['rows'].values())
        self.assertIsNone(R['cache_rebuild_config'](ASSEMBLY))

    @unittest.skipUnless(STORE, 'needs the store')
    def test_dry_run_on_the_real_store(self):
        r = subprocess.run([sys.executable, '-I', str(TOP / 'release/release-cut'), '--dry-run', str(ASSEMBLY),
                            '--json'], capture_output=True, text=True)
        rows = json.loads(r.stdout)
        self.assertLessEqual({x['class'] for x in rows}, {'download', 'reproducible', 'reproducible-except', 'dirty',
                                                          'harvested', 'unrecorded', 'missing'})
        self.assertLessEqual({x['content'] for x in rows}, CONTENT | {'unclassified'})
        ok = all(x['content'] != 'unclassified' and (x['content'] != 'ours' or x['class'] in (
            'reproducible', 'reproducible-except')) for x in rows)
        self.assertEqual(r.returncode, 0 if ok else 1)


class Classes(unittest.TestCase):
    def test_every_entry_is_complete(self):
        data = R['classes']()
        for row, e in data.items():
            self.assertIn(e['class'], CONTENT, row)
            self.assertTrue(e.get('reason'), row)
            if e['class'] == 'ours':
                self.assertIn(e['publish'], ('file', 'tar'), row)
                self.assertTrue(e['publish'] == 'tar' or 'include' not in e, row)
            if e['class'] == 'made-on-mac':
                self.assertTrue(e['producer'], row)
                for i in e['inputs']:
                    self.assertIn(i, data, '%s: input %s is not classified' % (row, i))
            if e['class'] == 'download':
                self.assertTrue(e['url'].startswith('https://') and e['name'], row)
            for f in e.get('made_on_mac_files', []):
                self.assertIn(f['from_row'], data, row)

    def test_a_made_on_mac_row_without_a_make_on_mac_step_is_a_problem(self):
        self.assertIsNone(R['no_step']('golden_gate_installer_art', {'golden_gate_installer_art'}))
        self.assertIn('no step', R['no_step']('golden_gate_installer_art', {'golden_gate_basesystem'}))

    def test_every_made_on_mac_row_of_a_release_has_a_make_on_mac_step(self):
        data = R['classes']()
        for assembly in (RELEASE_ASSEMBLY, TOP / 'profiles/generic-26B131.json'):
            made = [r for r, _ in R['release_rows'](assembly) if data.get(r, {}).get('class') == 'made-on-mac']
            if assembly == RELEASE_ASSEMBLY:          # the one that names the USB installer's Recovery
                self.assertIn('golden_gate_installer_art', made)
            self.assertEqual([r for r in made if R['no_step'](r)], [], assembly.name)

    def test_a_made_row_has_the_size_of_the_files_its_sha256_covers(self):
        with tempfile.TemporaryDirectory() as d:
            lock, payload = Path(d) / 'lock', Path(d) / 'payload'
            lock.mkdir(); (payload / 'sub').mkdir(parents=True)
            (payload / 'os.dmg').write_bytes(b'12345')
            (payload / 'sub/b').write_bytes(b'12')
            (payload / 'record.json').write_bytes(b'not counted')
            (payload / 'link').symlink_to('os.dmg')
            (lock / 'images').write_text('# hash: without record.json\n- %s\n' % payload)
            self.assertEqual(R['made_size']((lock, ('-', str(payload))), 'images'), 7)
            (lock / 'one').write_text('- %s\n' % (payload / 'os.dmg'))
            self.assertEqual(R['made_size']((lock, ('-', str(payload / 'os.dmg'))), 'one'), 5)

    def test_no_download_is_read_by_range(self):
        for row, e in R['classes']().items():
            self.assertNotIn('stream', e, row)

    def test_every_row_of_the_assembly_is_classified(self):
        data = R['classes']()
        self.assertEqual([r for r, _ in R['release_rows'](ASSEMBLY) if r not in data], [])


class Archive(unittest.TestCase):
    def folder(self):
        d = Path(tempfile.mkdtemp())
        (d / 'sub').mkdir()
        (d / 'b.dylib').write_bytes(b'\xcf\xfa\xed\xfe' + bytes(60))
        os.chmod(d / 'b.dylib', 0o751)
        (d / 'sub' / 'a.json').write_text('{}')
        (d / 'build.json').write_text('{"where": "/' + 'Users/someone/x"}')
        os.symlink('b.dylib', d / 'link')
        return d

    def tar(self, d, include=None):
        b = io.BytesIO()
        R['write_archive'](b, d, include)
        return b.getvalue()

    def test_deterministic_and_normalised(self):
        d = self.folder()
        one = self.tar(d)
        os.utime(d / 'b.dylib', (time.time() - 99999, time.time() - 99999))
        self.assertEqual(one, self.tar(d))
        members = tarfile.open(fileobj=io.BytesIO(one)).getmembers()
        self.assertEqual([m.name for m in members], ['b.dylib', 'build.json', 'link', 'sub', 'sub/a.json'])
        for m in members:
            self.assertEqual((m.mtime, m.uid, m.gid, m.uname, m.gname), (0, 0, 0, '', ''))
        modes = {m.name: m.mode for m in members}
        self.assertEqual((modes['b.dylib'], modes['sub/a.json'], modes['sub']), (0o755, 0o644, 0o755))
        self.assertTrue(next(m for m in members if m.name == 'link').issym())

    def test_include_takes_the_listed_files_and_their_folders(self):
        d = self.folder()
        names = [m.name for m in tarfile.open(fileobj=io.BytesIO(self.tar(d, ['sub/a.json']))).getmembers()]
        self.assertEqual(names, ['sub', 'sub/a.json'])
        with self.assertRaises(ValueError):
            self.tar(d, ['missing.dylib'])

    def test_a_development_builder_is_never_published(self):
        import gzip, hashlib, io, tarfile
        with tempfile.TemporaryDirectory() as tmp:
            for marker in (False, True):
                raw = io.BytesIO()
                with tarfile.open(fileobj=raw, mode='w:gz') as archive:
                    for name in ['src/x'] + (['DEVELOPMENT.json'] if marker else []):
                        info = tarfile.TarInfo(name); info.size = 1
                        archive.addfile(info, io.BytesIO(b'x'))
                path = Path(tmp) / f'cache-builder-{marker}.tar.gz'
                path.write_bytes(raw.getvalue())
                hit = (None, (hashlib.sha256(raw.getvalue()).hexdigest(), str(path)))
                problems = R['make_asset']('shared_cache_builder', hit, {'publish': 'file'})[3]
                self.assertEqual(any('development builder' in p for p in problems), marker, problems)

    def test_the_json_swift_catalog_is_never_published(self):
        """Only the binary catalog is a release asset: a JSON catalog (plain or gzipped) is refused under any row,
        and a row whose class names a magic must carry it."""
        import gzip, hashlib
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            body = b'{"kind": "swift-dependency-catalog", "records": []}'
            for name, data in (('c.json', body), ('c.json.gz', gzip.compress(body))):
                (tmp / name).write_bytes(data)
                hit = (None, (hashlib.sha256(data).hexdigest(), str(tmp / name)))
                problems = R['make_asset']('swift_metadata_catalog', hit, {'publish': 'file'})[3]
                self.assertTrue(any('private build input' in p for p in problems), problems)
            (tmp / 'c.bin').write_bytes(b'HAOSWCAT' + bytes(80))
            hit = (None, (hashlib.sha256(b'HAOSWCAT' + bytes(80)).hexdigest(), str(tmp / 'c.bin')))
            entry = {'publish': 'file', 'magic': 'HAOSWCAT'}
            self.assertEqual(R['make_asset']('swift_metadata_catalog', hit, entry)[3], [])
            (tmp / 'c.bin').write_bytes(b'HAOSWCAX' + bytes(80))
            hit = (None, (hashlib.sha256(b'HAOSWCAX' + bytes(80)).hexdigest(), str(tmp / 'c.bin')))
            self.assertTrue(R['make_asset']('swift_metadata_catalog', hit, entry)[3])
        self.assertEqual(R['classes']()['swift_metadata_catalog'].get('magic'), 'HAOSWCAT')

    def test_an_asset_with_a_private_path_is_refused(self):
        d = self.folder()
        hit = (TOP, ('-', str(d)))
        _, size, _, bad = R['make_asset']('x', hit, {'publish': 'tar'})
        self.assertIsNone(size)
        self.assertTrue(any('build.json' in b and 'home folder' in b for b in bad), bad)
        stage = Path(tempfile.mkdtemp())
        name, size, digest, bad = R['make_asset']('x', hit, {'publish': 'tar', 'include': ['b.dylib', 'sub']}, stage)
        self.assertEqual(bad, [])
        self.assertEqual((name, size, digest), ('x.tar', (stage / 'x.tar').stat().st_size,
                                                R['sha256_file'](stage / 'x.tar')))
        self.assertEqual(R['make_asset']('x', hit, {'publish': 'tar', 'include': ['b.dylib', 'sub']})[1:3],
                         (size, digest))                  # hashed without staging: the same archive

    def test_a_tar_asset_must_carry_everything_its_row_sha256_covers(self):
        d = self.folder()
        (d / 'build.json').write_text('{}')
        lk = runpy.run_path(str(TOP / 'release' / 'lock.py'))
        entry = {'publish': 'tar', 'include': ['b.dylib', 'sub']}
        whole = lk['row_sha256'](str(d))                       # a row without "# hash: release-files"
        bad = R['make_asset']('x', (TOP, (whole, str(d))), entry)[3]
        self.assertTrue(any('release-files' in b for b in bad), bad)
        scoped = lk['row_sha256'](str(d), ['b.dylib', 'sub'])  # the same row with it
        self.assertEqual(R['make_asset']('x', (TOP, (scoped, str(d))), entry)[3], [])

    def test_a_file_asset_must_be_the_pinned_file(self):
        d = self.folder()
        hit = (TOP, ('0' * 64, str(d / 'b.dylib')))
        bad = R['make_asset']('x', hit, {'publish': 'file'})[3]
        self.assertTrue(any('pinned' in b for b in bad), bad)

    def test_public_archive_can_have_a_distinct_variant_filename(self):
        d = self.folder(); source=d/'b.dylib'
        hit=(TOP,(R['sha256_file'](source),str(source)))
        entry={'publish':'file','file':'runtime-fold.tar.gz'}
        name,size,digest,bad=R['make_asset']('fold',hit,entry)
        self.assertEqual(name,'runtime-fold.tar.gz');self.assertEqual(bad,[])
        self.assertEqual(digest,R['sha256_file'](source))
        for name in ('../escape','/absolute','a/b',''):
            self.assertTrue(R['make_asset']('fold',hit,dict(entry,file=name))[3])

    def test_the_cache_inventory_pins_the_runtime_the_release_installs(self):
        d = Path(tempfile.mkdtemp())
        lib = d / 'payload/root/usr/lib/hao/libhao.dylib'
        lib.parent.mkdir(parents=True)
        lib.write_bytes(b'new runtime')
        row = lambda path, sha: {'view': 'system', 'path': path, 'sha256': sha, 'size': 1}
        def check(*files):
            (d / 'x-inputs.json').write_text(json.dumps({'files': list(files)}))
            return R['inventory_problems'](d / 'x-inputs.json', [('hao_runtime_fold_catalog', d / 'payload')])
        now = R['sha256_file'](lib)
        self.assertEqual([], check(row('/usr/lib/hao/libhao.dylib', now), row('/usr/lib/dyld', 'f' * 64)))
        old, = check(row('/usr/lib/hao/libhao.dylib', 'a' * 64))          # the runtime moved, the inventory did not
        self.assertIn('hao_runtime_fold_catalog: /usr/lib/hao/libhao.dylib is not the file x-inputs.json pins', old)
        self.assertEqual(1, len(check(row('/usr/lib/hao/gone.dylib', now))))

    def test_file_variant_names_the_archive_from_its_source(self):
        d = self.folder(); source = d / 'hao-runtime-26B131-5277488223ff-public.tar.gz'
        source.write_bytes(b'archive')
        hit = (TOP, (R['sha256_file'](source), str(source)))
        name, _, _, bad = R['make_asset']('fold', hit, {'publish': 'file', 'file_variant': 'fold-8ff27903'})
        self.assertEqual((name, bad), ('hao-runtime-26B131-5277488223ff-fold-8ff27903-public.tar.gz', []))
        self.assertTrue(R['make_asset']('fold', hit, {'publish': 'file', 'file_variant': '../x'})[3])

    def test_check_stage_with_a_bundle(self):
        KIT = runpy.run_path(str(TOP / 'release' / 'builder-kit.py'))
        stage = Path(tempfile.mkdtemp())
        data = {'a.dylib': b'abc', 'b.tar': b'defg', 'hao': b'#!/bin/sh\n'}
        for name, d in data.items():
            (stage / name).write_bytes(d)
        entry = lambda n: {'file': n, 'size': len(data[n]), 'sha256': R['sha256_file'](stage / n)}
        url = R['ASSET_URL'] % ('v0.1.0', 'hao-v0.1.0.tar')
        inside = [dict(entry(n), url=url, bundle='hao-v0.1.0.tar') for n in ('a.dylib', 'b.tar')]
        KIT['write_bundle'](stage / 'hao-v0.1.0.tar', [(n, stage / n) for n in ('a.dylib', 'b.tar')])
        first = (stage / 'hao-v0.1.0.tar').read_bytes()
        KIT['write_bundle'](stage / 'again.tar', [(n, stage / n) for n in ('a.dylib', 'b.tar')])
        self.assertEqual((stage / 'again.tar').read_bytes(), first)          # two cuts: the same archive
        (stage / 'again.tar').unlink()
        bundle = {'file': 'hao-v0.1.0.tar', 'url': url, 'size': len(first),
                  'sha256': R['sha256_file'](stage / 'hao-v0.1.0.tar'), 'members': ['a.dylib', 'b.tar']}
        rel = {'assets': inside + [dict(entry('hao'), url=R['ASSET_URL'] % ('v0.1.0', 'hao'))],
               'bundle': bundle}
        # a member left loose beside the archive would be uploaded: only the archive and the bootstrap are staged
        self.assertEqual(R['check_stage'](rel, stage), ['a.dylib is staged but not an asset',
                                                        'b.tar is staged but not an asset'])
        (stage / 'a.dylib').unlink()
        (stage / 'b.tar').unlink()
        self.assertEqual(R['check_stage'](rel, stage), [])
        R['write_sums'](stage, stage / 'release.json')
        self.assertEqual([l.split()[1] for l in (stage / 'SHA256SUMS').read_text().splitlines()],
                         ['hao', 'hao-v0.1.0.tar'])
        good, inside[1]['sha256'] = inside[1]['sha256'], '0' * 64
        self.assertEqual(R['check_stage'](rel, stage),
                         ['hao-v0.1.0.tar: member b.tar is not the file release.json pins'])
        inside[1]['sha256'] = good
        bundle['members'] = ['b.tar', 'a.dylib']
        self.assertIn('hao-v0.1.0.tar: its members are not release.json\'s list, in order',
                      R['check_stage'](rel, stage))
        bundle['members'] = ['a.dylib', 'b.tar']
        del inside[1]['bundle']
        self.assertIn('hao-v0.1.0.tar: its members are not the assets that name it',
                      R['check_stage'](rel, stage))
        inside[1]['bundle'] = bundle['file']
        (stage / bundle['file']).write_bytes(first + b'x')
        self.assertEqual(R['check_stage'](rel, stage),
                         ['staged hao-v0.1.0.tar is not the file release.json pins'])
        with self.assertRaisesRegex(ValueError, 'not a plain file name'):
            KIT['write_bundle'](stage / 'bad.tar', [('../x', stage / 'hao')])

    def test_check_stage(self):
        stage = Path(tempfile.mkdtemp())
        (stage / 'a.dylib').write_bytes(b'abc')
        rel = {'assets': [{'file': 'a.dylib', 'size': 3, 'sha256': R['sha256_file'](stage / 'a.dylib')}]}
        self.assertEqual(R['check_stage'](rel, stage), [])
        sums = (Path(stage) / 'SHA256SUMS').read_text().splitlines() if (Path(stage) / 'SHA256SUMS').exists() else []
        self.assertEqual(len(sums), len(set(l.split()[1] for l in sums)), 'each file listed once')
        (stage / 'release.json').write_text('{}')
        (stage / '.DS_Store').write_text('')
        self.assertEqual(R['check_stage'](rel, stage), [])
        for sig in ('release.json.sig', 'SHA256SUMS.sig'):           # D5: the owner's signatures
            (stage / sig).write_text('untrusted comment: x\n')
        self.assertEqual(R['check_stage'](rel, stage), [])
        R['write_sums'](stage, stage / 'release.json')
        listed = [l.split()[1] for l in (stage / 'SHA256SUMS').read_text().splitlines()]
        self.assertEqual(listed, ['a.dylib', 'release.json'])
        (stage / 'extra.bin').write_text('x')
        self.assertEqual(R['check_stage'](rel, stage), ['extra.bin is staged but not an asset'])
        (stage / 'a.dylib').write_bytes(b'abd')
        self.assertIn('staged a.dylib is not the file release.json pins', R['check_stage'](rel, stage))


    def test_check_stage_with_a_corresponding_source(self):
        stage = Path(tempfile.mkdtemp())
        (stage / 'a.efi').write_bytes(b'abc')
        (stage / 'a-source.tar').write_bytes(b'src')
        rel = {'assets': [{'file': 'a.efi', 'size': 3, 'sha256': R['sha256_file'](stage / 'a.efi')}],
               'sources': [{'file': 'a-source.tar', 'size': 3, 'sha256': R['sha256_file'](stage / 'a-source.tar')}]}
        self.assertEqual(R['check_stage'](rel, stage), [])
        (stage / 'release.json').write_text('{}')
        R['write_sums'](stage, stage / 'release.json')
        listed = [l.split()[1] for l in (stage / 'SHA256SUMS').read_text().splitlines()]
        self.assertEqual(listed, ['a-source.tar', 'a.efi', 'release.json'])
        (stage / 'a-source.tar').write_bytes(b'srd')
        self.assertEqual(R['check_stage'](rel, stage), ['staged a-source.tar is not the file release.json pins'])

    def test_netboot_booter_names_its_source(self):
        data = R['classes']()
        src = data['netboot_booter']['corresponding_source']
        self.assertEqual((data[src]['class'], data[src]['publish'], data[src]['licence']), ('ours', 'file', 'GPL-2.0'))
        lock = runpy.run_path(str(TOP / 'release' / 'lock.py'))
        self.assertIn(src, lock['rows'](str(TOP / 'release/inputs/common')))


class Reproductions(unittest.TestCase):
    def test_entries_name_their_artifact_and_a_known_commit(self):
        data = json.loads((TOP / 'release/reproductions.json').read_text())
        classes = json.loads((TOP / 'release/release-classes.json').read_text())
        for row, e in data['rows'].items():
            # a harvested row is never rebuilt: its entry only names the commit of the tool or recipe that produced it
            allowed = ('identical', 'except', 'harvested') if classes['rows'].get(row, {}).get('class') == 'harvested' else ('identical', 'except')
            self.assertIn(e['result'], allowed, row)
            self.assertTrue(e['result'] != 'except' or e.get('except'), row)
            self.assertTrue(R['commit_known'](e['commit']), '%s: commit %s not found' % (row, e['commit']))

    def test_a_record_for_another_artifact_is_ignored(self):
        self.assertIsNone(R['reproduction']('io80211_compat', 'io80211-compat-some-other-build'))
        self.assertIsNotNone(R['reproduction']('io80211_compat', 'io80211-compat-26B131-20261111-c0558983229b'))


class HarvestedAssets(unittest.TestCase):
    """Shipping harvested rows is a per-target setting in release-classes.json, off unless set true."""

    def test_off_by_default_and_per_target(self):
        self.assertFalse(R['harvested_ship']({}, 'mbp92'))
        self.assertFalse(R['harvested_ship']({'harvested_assets': {'mbp92': False}}, 'mbp92'))
        self.assertTrue(R['harvested_ship']({'harvested_assets': {'mbp92': True}}, 'mbp92'))
        self.assertFalse(R['harvested_ship']({'harvested_assets': {'mbp92': True}}, 'mbp121'))
        self.assertFalse(R['harvested_ship']({'harvested_assets': {'mbp92': 'yes'}}, 'mbp92'))

    def test_only_a_public_repository_is_cited(self):
        notes = []
        self.assertEqual(R['public_provenance']('a', 'hao-patcher', 'c' * 40, notes), ('hao-patcher', 'c' * 40))
        self.assertEqual(R['public_provenance']('b', 'hao-runtime', 'd' * 40, notes), ('hao-runtime', 'd' * 40))
        self.assertEqual(notes, [])
        self.assertEqual(R['public_provenance']('c', 'elsewhere', 'e' * 40, notes), (None, ''))
        self.assertEqual(R['public_provenance']('d', None, 'f' * 40, notes), (None, ''))
        self.assertEqual(len(notes), 2)
        self.assertNotIn('elsewhere', ' '.join(notes))

    def test_a_recipe_of_a_release_set_that_needs_a_harvested_row_is_optional(self):
        # a cut without harvested assets must still build: every recipe that reads one is skipped like the caches
        data = R['classes']()
        harvested = {r for r, e in data.items() if isinstance(e, dict) and e.get('class') == 'harvested'}
        P = runpy.run_path(str(TOP / 'release/patches.py'))
        for assembly in (TOP / 'profiles').glob('mbp92-26B131*.json'):
            name = json.loads(assembly.read_text())['patch_set']
            for recipe in P['names'](P['set_path'](name)):
                patch = P['load_recipe'](recipe, str(TOP / 'patches'))
                if harvested & set(patch.get('inputs', [])):
                    self.assertTrue(patch.get('optional'), '%s in %s' % (recipe, name))

    def test_the_checked_in_setting_ships_them_for_the_9_2_only(self):
        # owner 2026-11-15: all four harvested rows, as public assets, for MacBookPro9,2 only
        targets = {k: v for k, v in R['settings']()['harvested_assets'].items() if not k.startswith('_')}
        self.assertEqual(targets, {'mbp92': True})


class PrivateInputs(unittest.TestCase):
    """The apps' capture catalogs are private inputs (owner, 2026-12-07): never published, never named by a release;
    the region file made from them ships as a harvested file, for the MacBookPro9,2 only, after its check passes."""

    def test_capture_catalogs_are_private_and_no_assembly_reaches_one(self):
        data = R['classes']()
        catalogs = {r for r in data if r.startswith('swift_guest_catalog_')}
        self.assertTrue(catalogs)
        for row in catalogs:
            self.assertEqual(data[row]['class'], 'private-input', row)
            self.assertNotIn('publish', data[row], row)
        private = {r for r, e in data.items() if e.get('class') == 'private-input'}
        for assembly in sorted((TOP / 'profiles').glob('*.json')):
            with self.subTest(assembly=assembly.name):
                self.assertEqual({r for r, _ in R['release_rows'](assembly)} & private, set())

    def test_the_region_is_a_checked_harvested_file(self):
        e = R['classes']()['swift_guest_region_26B131']
        self.assertEqual((e['class'], e['publish']), ('harvested', 'file'))
        self.assertTrue(e['check'].startswith('release/guest-region --check'))
        recipe = json.loads((TOP / 'patches/system/golden-gate-guest-region.patch.json').read_text())
        self.assertTrue(recipe.get('optional'))         # a cut that does not ship it still builds

    def test_a_failing_check_names_the_row(self):
        self.assertIsNone(R['run_check']('r', 'release/guest-region --classify'))     # every row classed: a no-op
        self.assertIn('r: its check', R['run_check']('r', 'release/guest-region --no-such-option'))

    @unittest.skipUnless(STORE_REGION, 'needs the pinned swift_guest_region_26B131 artifact in the store')
    def test_a_release_naming_a_catalog_is_refused_and_the_region_ships_for_the_9_2(self):
        from unittest import mock
        g = R['build_release'].__globals__
        rows, checks = g['release_rows'], []
        with mock.patch.dict(g, release_rows=lambda a: list(rows(a)) + [('swift_guest_catalog_dock', None)],
                             run_check=lambda row, command: checks.append((row, command))):
            rel, problems = R['build_release'](RELEASE_ASSEMBLY, 'v0.1.0', None, channel='dev')
            self.assertIn('swift_guest_catalog_dock: private input', '\n'.join(problems))
            self.assertNotIn('swift_guest_catalog_dock', json.dumps(rel))
            self.assertEqual(rel['target'], 'mbp92')
            region = [x for x in rel['assets'] if x['row'] == 'swift_guest_region_26B131']
            self.assertEqual([(x['format'], x['harvested']) for x in region], [('file', True)])
            self.assertEqual([c[0] for c in checks], ['swift_guest_region_26B131'])
            rel, _ = R['build_release'](RELEASE_ASSEMBLY, 'v0.1.0', None, channel='dev', harvested_assets=False)
            self.assertIn('swift_guest_region_26B131', rel['harvested'])
            self.assertNotIn('swift_guest_region_26B131', [x['row'] for x in rel['assets']])


@contextlib.contextmanager
def _no_store_in_ci():
    """In ci/ci --here (HAO_CI=1 with a local store/), hide store/ paths so policy tests match exported CI."""
    if not os.environ.get('HAO_CI') or not (TOP / 'store').exists():
        yield
        return
    g = R['build_release'].__globals__
    orig = g['release_rows']
    def rows_no_store(assembly):
        out = []
        for row, hit in orig(assembly):
            if hit and os.path.relpath(hit[1][1], TOP).startswith('store/'):
                hit = (hit[0], (hit[1][0], str(TOP / '.ci-no-store' / row)))
            out.append((row, hit))
        return out
    g['release_rows'] = rows_no_store
    try:
        yield
    finally:
        g['release_rows'] = orig


class Write(unittest.TestCase):
    @unittest.skipUnless(STORE, 'needs the store')
    def test_release_written_and_staged(self):
        work = Path(tempfile.mkdtemp())
        out, stage = work / 'release.json', work / 'stage'
        cmd = [sys.executable, '-I', str(TOP / 'release/release-cut'), '--write', str(out), str(ASSEMBLY),
               '--channel', 'dev', '--version', 'v0.1.0', '--stage', str(stage)]
        r = subprocess.run(cmd, capture_output=True, text=True)
        if r.returncode:                                # incomplete (pending rows): refused, nothing left staged
            self.assertIn('refused', r.stderr)
            self.assertFalse(out.exists())
            self.assertEqual(list(stage.iterdir()), [])
            r = subprocess.run(cmd + ['--allow-pending'], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        rel = json.loads(out.read_text())
        self.assertEqual((rel['contract_version'], rel['release'], rel['prerelease'], rel['channel'], rel['version']),
                         (3, 'v0.1.0', True, 'dev', 'v0.1.0'))
        self.assertNotIn('candidate', rel)
        self.assertIn('MacBookPro9,2', rel['proven_models'])
        self.assertIn('golden-gate-hello', rel['recipes'])
        placed = [x['row'] for k in ('downloads', 'assets', 'made_on_mac') for x in rel[k]] + rel['harvested']
        self.assertEqual(len(placed), len(set(placed)))
        for x in rel['downloads']:
            self.assertTrue(x['url'].startswith('https://') and isinstance(x['size'], int), x['row'])
        prefix = 'https://github.com/lythka/hao-patcher/releases/download/v0.1.0/'
        for x in rel['assets']:
            self.assertIn(x['url'], (prefix + x['file'], prefix + 'hao-v0.1.0.tar'))     # the one release place
            self.assertTrue(len(x['commit']) == 40 and x.get('repo') in R['PUBLIC_REPOS'] or
                            (x['commit'] == '' and 'repo' not in x), x['row'])
        self.assertEqual(R['check_stage'](rel, stage), [])
        for x in rel['made_on_mac']:
            self.assertNotIn('url', x)
        data = R['classes']()
        self.assertTrue(all(data[x['row']]['class'] == ('harvested' if x.get('harvested') else 'ours')
                            for x in rel['assets'] if x.get('role') not in ('builder-kit', 'bootstrap')))
        self.assertEqual(rel['target'], 'mbp92')

    def test_channel_and_version_are_required_and_checked(self):
        base = [sys.executable, '-I', str(TOP / 'release/release-cut'), '--write', '/nonexistent/r.json', str(ASSEMBLY)]
        self.assertNotEqual(subprocess.run(base, capture_output=True).returncode, 0)          # no version
        r = subprocess.run(base + ['--channel', 'nightly', '--version', 'v0.1.0'], capture_output=True, text=True)
        self.assertIn("channel 'nightly'", r.stderr)
        r = subprocess.run(base + ['--channel', 'dev', '--version', '0.1'], capture_output=True, text=True)
        self.assertIn("version '0.1'", r.stderr)
        r = subprocess.run(base + ['--channel', 'beta', '--version', 'v0.1.0', '--final'], capture_output=True,
                           text=True)
        self.assertIn('no final channel', r.stderr)

    def test_the_version_is_the_only_name_and_the_cut_is_cut_once(self):
        base = [sys.executable, '-I', str(TOP / 'release/release-cut'), '--write', '/nonexistent/r.json', str(ASSEMBLY),
                '--version', 'v0.1.0-beta.1']
        for flag in (['--release', '27.2.1-26B131.0'], ['--candidate']):
            r = subprocess.run(base + flag, capture_output=True, text=True)
            self.assertEqual(r.returncode, 2, flag)
            self.assertIn('cut once, named by --version only', r.stderr)

    def test_the_channel_follows_the_version(self):
        self.assertEqual(R['channel_of']('v0.0.1-beta.2'), 'beta')
        self.assertEqual(R['channel_of']('v0.1.0-alpha.1'), 'alpha')
        self.assertEqual(R['channel_of']('v0.1.0', 'dev'), 'dev')
        with self.assertRaisesRegex(ValueError, 'give --channel'):
            R['channel_of']('v0.1.0')
        with self.assertRaisesRegex(ValueError, 'is a beta, not channel alpha'):
            R['channel_of']('v0.0.1-beta.2', 'alpha')

    @unittest.skipUnless(STORE, 'needs the store')
    def test_a_beta_is_never_written_incomplete(self):
        work = Path(tempfile.mkdtemp())
        out = work / 'release.json'
        r = subprocess.run([sys.executable, '-I', str(TOP / 'release/release-cut'), '--write', str(out), str(ASSEMBLY),
                            '--channel', 'beta', '--version', 'v0.1.0', '--allow-pending'], capture_output=True,
                           text=True)
        if r.returncode:                    # today the runtime's public archive is missing: refused despite the flag
            self.assertIn('a beta is never written incomplete', r.stderr)
            self.assertFalse(out.exists())
        else:
            self.assertEqual(json.loads(out.read_text())['state'], 'complete')

    def test_a_release_needs_a_name(self):
        r = subprocess.run([sys.executable, '-I', str(TOP / 'release/release-cut'), '--write', '/nonexistent/r.json',
                            str(ASSEMBLY)], capture_output=True, text=True)
        self.assertNotEqual(r.returncode, 0)
        with self.assertRaises(ValueError):
            R['build_release'](ASSEMBLY, '27.2.1')

    def test_only_release_profiles_are_cut(self):
        with tempfile.TemporaryDirectory() as d, _no_store_in_ci():
            a = Path(d) / 'a.json'
            a.write_text(json.dumps(dict(json.loads(ASSEMBLY.read_text()), patch_set='dev-beta-v0.0.1')))
            rel, problems = R['build_release'](a, 'v0.1.0-alpha.1')
        self.assertIn('profile dev-beta-v0.0.1: not marked "release": true', problems)

    def test_dev_refuses_a_release_profile(self):
        with _no_store_in_ci():
            rel, problems = R['build_release'](RELEASE_ASSEMBLY, 'v0.1.0-alpha.1', dev=True)
        self.assertIn('profile beta-v0.0.1: a release profile is cut without --dev', problems)

    def test_a_dev_cut_is_marked_and_allows_the_dev_pack(self):
        with _no_store_in_ci():
            rel, problems = R['build_release'](DEV_ASSEMBLY, 'v0.1.0-alpha.1', dev=True)
        self.assertIs(rel['dev'], True)
        self.assertNotIn('candidate', rel)
        self.assertEqual([p for p in problems if 'dev-layer' in p or 'status dev' in p or 'release": true' in p
                          or 'dev-local' in p], [])
        self.assertEqual({x['row'] for x in rel['dev_local']},
                         {'test_host_key', 'test_authorized_key', 'screensharing_users'})
        self.assertTrue(any('dev-access' in u for u in rel['unvalidated']))
        # without --dev the same profile is refused, and its private rows are problems, never assets
        with _no_store_in_ci():
            plain, plain_problems = R['build_release'](DEV_ASSEMBLY, 'v0.1.0-alpha.1')
        self.assertNotIn('dev', plain)
        self.assertNotIn('dev_local', plain)
        self.assertIn('profile dev-beta-v0.0.1: not marked "release": true', plain_problems)
        self.assertIn('test_host_key: dev-local, cut only into a dev release.json (--dev)', plain_problems)
        self.assertNotIn('test_host_key', [x['row'] for x in plain['assets'] + rel['assets']])

    def test_an_experiment_recipe_is_listed_not_refused(self):
        # release-cut runs release_problems with the validated/experiment gate on; here against a small tree whose
        # release profile holds one experiment recipe.
        with tempfile.TemporaryDirectory() as d, _no_store_in_ci():
            root = Path(d)
            (root / 'patches/exp-a').mkdir(parents=True)
            (root / 'patches/exp-a/patch.json').write_text(json.dumps(
                {'pack': 'base', 'stage': 'post', 'status': 'experiment'}))
            (root / 'packs').mkdir()
            (root / 'packs/base.json').write_text(json.dumps(
                {'format': 1, 'phase': 'installer', 'layer': 'os', 'detect': {'any_intel': True}}))
            (root / 'profiles').mkdir()
            (root / 'profiles/rel.json').write_text(json.dumps({'target': 'mbp92', 'release': True}))
            (root / 'order.txt').write_text('exp-a\n')
            real = runpy.run_path(str(TOP / 'release' / 'patches.py'))
            digest = real['recipe_digest']('exp-a', str(root / 'patches'))
            packs = real['load_packs'](str(root / 'packs'), str(root / 'patches'))
            real['generate'].__globals__['detect_packs'] = lambda target, packs=None: ['base']
            fixture = lambda name, **kw: real['release_problems'](
                'rel', str(root / 'patches'), packs, str(root / 'profiles'), str(root / 'order.txt'), waivers=[], gate=kw.get('gate', True))
            g = R['build_release'].__globals__
            saved = g['runpy']
            g['runpy'] = type('runpy', (), {'run_path': staticmethod(
                lambda path, *a, **k: dict(saved.run_path(path, *a, **k), release_problems=fixture)
                if str(path).endswith('patches.py') else saved.run_path(path, *a, **k))})
            try:
                rel, problems = R['build_release'](ASSEMBLY, 'v0.1.0-alpha.1')
            finally:
                g['runpy'] = saved
        # validation belongs to the release (its walkthrough): the recipe is listed, and the cut goes on
        why = ('profile rel: exp-a %s is unproven and status experiment (no owner waiver in '
               'release/release-waivers.json)' % digest[:12])
        self.assertNotIn(why, problems)
        self.assertEqual(rel['unvalidated'], [why])
        self.assertNotIn('candidate', rel)


def fixture_repo(top, files):
    """A git repository at TOP holding FILES {path: bytes}, committed; returns (git, commit)."""
    top.mkdir(parents=True, exist_ok=True)
    def git(*args):
        return subprocess.check_output(['git', '-C', str(top), *args], stderr=subprocess.DEVNULL).decode().strip()
    git('init', '-q')
    for name, data in files.items():
        (top / name).parent.mkdir(parents=True, exist_ok=True)
        (top / name).write_bytes(data)
    git('add', '.')
    git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.org', 'commit', '-q', '-m', 'release')
    return git, git('rev-parse', 'HEAD')


class NeverReused(unittest.TestCase):
    """A version is never reused: its record (docs/releases/VERSION.md) or its tag naming another commit refuses."""

    def test_records_and_tags(self):
        with tempfile.TemporaryDirectory() as d:
            git, head = fixture_repo(Path(d) / 'repo', {'a': b'a'})
            records = Path(d) / 'records'
            records.mkdir()
            refuse = lambda v, h=head: R['version_refusal'](v, h, records, Path(d) / 'repo')
            self.assertIsNone(refuse('v0.0.1-beta.2'))                         # new: allowed
            (records / 'v0.0.1-beta.1.md').write_text('# v0.0.1-beta.1\n\n- **Status**: withdrawn: the command 404s\n')
            self.assertIn('was withdrawn', refuse('v0.0.1-beta.1'))
            (records / 'v0.0.1-beta.2.md').write_text('- **Status**: testing\n- **Commit**: `%s`\n' % head[:12])
            self.assertIsNone(refuse('v0.0.1-beta.2'))                         # the same commit cuts the same bytes
            self.assertIn('was cut from', refuse('v0.0.1-beta.2', 'f' * 40))
            git('tag', 'v0.0.1-beta.3')
            self.assertIsNone(refuse('v0.0.1-beta.3'))
            self.assertIn('tag v0.0.1-beta.3 names', refuse('v0.0.1-beta.3', 'f' * 40))

    def test_the_checked_in_records_parse(self):
        for path in sorted(R['RECORDS'].glob('v*.md')):
            rec = R['record_of'](path.stem)
            self.assertTrue(rec and rec.get('status'), path.name)
            self.assertTrue(rec['status'].split(':')[0] in ('testing', 'announced', 'withdrawn'), path.name)


class ReleaseFiles(unittest.TestCase):
    """add_builder_assets: the files of the one GitHub release, from the release commit alone."""

    def test_the_release_page_and_a_second_cut(self):
        import copy
        import hashlib
        with tempfile.TemporaryDirectory() as folder:
            top = Path(folder) / 'repo'
            files = {n: (TOP / n).read_bytes() for n in ('release/bootstrap.sh', 'release/data/release-keys.pub')}
            files['release/data/unsigned-releases.json'] = json.dumps(
                {'releases': {'v0.0.1-beta.9': 'owner: fixture', 'v0.0.1-beta.8': 'owner: older'}}).encode()
            downloads = []
            for arch in ('arm64', 'x86_64'):
                files['store/python-%s.tar.gz' % arch] = arch.encode()
                downloads.append(dict(row='python_' + arch, name='python-%s.tar.gz' % arch,
                                      url='https://example.org/python-%s.tar.gz' % arch, size=len(arch),
                                      sha256=hashlib.sha256(arch.encode()).hexdigest()))
            git, commit = fixture_repo(top, files)
            g = R['add_builder_assets'].__globals__
            saved = g['TOP']
            g['TOP'] = top
            cuts = []
            try:
                for n in (1, 2):
                    stage = Path(folder) / str(n)
                    stage.mkdir()
                    rel = dict(release='v0.0.1-beta.9', version='v0.0.1-beta.9', hao_patcher=commit,
                               downloads=copy.deepcopy(downloads), assets=[])
                    R['add_builder_assets'](rel, stage)
                    R['write_sums'](stage, stage / 'release.json')
                    (stage / 'release.json').write_text(json.dumps(rel, indent=1) + '\n')
                    R['write_sums'](stage, stage / 'release.json')
                    # the release page: hao, release.json, SHA256SUMS, hao-VERSION.tar; nothing hosted elsewhere
                    self.assertEqual(sorted(p.name for p in stage.iterdir()),
                                     ['SHA256SUMS', 'hao', 'hao-v0.0.1-beta.9.tar', 'release.json'])
                    prefix = 'https://github.com/lythka/hao-patcher/releases/download/v0.0.1-beta.9/'
                    self.assertEqual(rel['bundle']['url'], prefix + 'hao-v0.0.1-beta.9.tar')
                    self.assertEqual({x['url'] for x in rel['assets']}, {prefix + 'hao', rel['bundle']['url']})
                    self.assertEqual(R['check_stage'](rel, stage), [])
                    self.assertIs(rel['unsigned'], True)                    # the commit's own waiver names it
                    import io
                    import tarfile
                    with tarfile.open(stage / 'hao-v0.0.1-beta.9.tar') as bundle:
                        kit = bundle.extractfile('hao-kit-v0.0.1-beta.9.tar.gz').read()
                    with tarfile.open(fileobj=io.BytesIO(kit)) as kit:
                        carried = json.load(kit.extractfile('release/data/unsigned-releases.json'))
                    self.assertEqual(carried['releases'], {'v0.0.1-beta.9': 'owner: fixture'})   # its own only
                    hao = (stage / 'hao').read_text()
                    self.assertIn("version='v0.0.1-beta.9'", hao)
                    self.assertIn("unsigned='true'", hao)
                    self.assertNotRegex(hao, r'@[A-Z]+@')                     # every placeholder filled
                    self.assertTrue(hao.rstrip().endswith('main "$@"'))
                    self.assertFalse([l for l in hao.splitlines() if 'latest' in l and not l.lstrip().startswith('#')])
                    self.assertNotIn('releases/latest', json.dumps(rel))
                    cuts.append({p.name: p.read_bytes() for p in stage.iterdir()})
                    if n == 1:            # development after the cut does not change what the commit cuts
                        (top / 'release/bootstrap.sh').write_text('changed\n')
                        git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.org', 'commit', '-qam',
                            'development')
            finally:
                g['TOP'] = saved
            self.assertEqual(cuts[0], cuts[1])


class OwnWaiver(unittest.TestCase):
    """A release's hao carries only its own waiver: none for a signed release."""

    def test_cut_down_to_the_version(self):
        listed = {'about': 'x', 'releases': {'v0.0.1-beta.1': 'a', 'v0.0.1-beta.2': 'b'}}
        self.assertEqual(json.loads(R['own_waiver'](listed, 'v0.0.1-beta.2')),
                         {'about': 'x', 'releases': {'v0.0.1-beta.2': 'b'}})
        self.assertEqual(json.loads(R['own_waiver'](listed, 'v0.0.1'))['releases'], {})
        self.assertEqual(json.loads(R['own_waiver']({}, 'v0.0.1')), {'releases': {}})


class Versions(unittest.TestCase):
    def test_a_release_version_may_carry_an_alpha_or_beta_number(self):
        C = runpy.run_path(str(TOP / 'ci/contract/hao_contract.py'))
        for pattern in (R['VERSION'], C['RELEASE_VERSION']):
            for ok in ('v0.1.0', 'v0.1.0-alpha.1', 'v1.2.3-beta.12'):
                self.assertTrue(pattern.match(ok), ok)
            for bad in ('0.1.0', 'v0.1', 'v0.1.0-alpha', 'v0.1.0-rc.1', 'v0.1.0-alpha.1x'):
                self.assertFalse(pattern.match(bad), bad)


class PendingRows(unittest.TestCase):
    """--allow-pending-row ROW lets only that row's problems through; anything else still refuses."""
    def cut(self, channel, *extra):
        g = R['main'].__globals__
        saved = g['build_release']
        rel = {'channel': channel, 'state': 'incomplete', 'downloads': [], 'assets': [], 'made_on_mac': [],
               'harvested': [], 'pending': [{'row': 'a'}, {'row': 'b'}]}
        g['build_release'] = lambda *a, **k: (rel, ['a: pending (x)', 'b: pending (y)'])
        try:
            with tempfile.TemporaryDirectory() as d:
                out = Path(d) / 'r.json'
                rc = R['main'](['--write', str(out), str(ASSEMBLY), '--channel', channel, '--version', 'v0.1.0',
                                *extra])
                return rc, out.exists()
        finally:
            g['build_release'] = saved

    def test_only_the_named_rows_may_be_pending(self):
        self.assertEqual(self.cut('alpha'), (1, False))
        self.assertEqual(self.cut('alpha', '--allow-pending-row', 'a'), (1, False))
        self.assertEqual(self.cut('alpha', '--allow-pending-row', 'a', '--allow-pending-row', 'b'), (0, True))
        self.assertEqual(self.cut('beta', '--allow-pending-row', 'a', '--allow-pending-row', 'b'), (1, False))


def one_cut(profile, target, assets, downloads=(), harvested=(), problems=()):
    """A one-assembly release as build_release returns it (the fields merge_releases reads)."""
    rows = sorted([a['row'] for a in assets] + [d['row'] for d in downloads])
    rel = {'contract_version': 3, 'release': 'v0.0.1', 'version': 'v0.0.1', 'channel': 'alpha',
           'prerelease': True, 'golden_build': '26B131', 'donor_build': '25G342', 'oclp': 'fd83bda09',
           'hao_patcher': 'c' * 40, 'hao_runtime': '', 'state': 'complete' if not problems else 'incomplete',
           'proven_models': ['MacBookPro9,2'], 'assembly': '%s-26B131' % target, 'target': target,
           'patch_set': profile, 'recipes': {'base-recipe': 1}, 'dev_only_recipes': [],
           'downloads': list(downloads), 'assets': list(assets), 'made_on_mac': [], 'harvested': list(harvested),
           'in_checkout': [], 'pending': [], 'notes': [], 'expected': {}}
    rel['profiles'] = {profile: {'assembly': rel['assembly'], 'target': target, 'patch_set': profile,
                                 'recipes': rel['recipes'], 'dev_only_recipes': [],
                                 'proven_models': ['MacBookPro9,2'] if target == 'mbp92' else [], 'rows': rows,
                                 'harvested': sorted(harvested)}}
    return rel, list(problems)


def asset(row, data, harvested=False):
    import hashlib
    x = {'row': row, 'file': row + '.tar', 'url': R['ASSET_URL'] % ('v0.0.1', row + '.tar'),
         'size': len(data), 'sha256': hashlib.sha256(data).hexdigest(), 'commit': '', 'format': 'tar'}
    if harvested:
        x['harvested'] = True
    return x


DATA = {'runtime': b'shared runtime', 'esp_mbp92': b'9,2 only', 'caches': b'harvested 9,2 caches',
        'esp_generic': b'generic only'}
KDK = {'row': 'kdk', 'name': 'KDK.dmg', 'url': 'https://example.invalid/KDK.dmg', 'size': 1, 'sha256': '1' * 64}


def two_profiles():
    nine = one_cut('alpha-v0.1.0', 'mbp92', [asset('runtime', DATA['runtime']), asset('esp_mbp92', DATA['esp_mbp92']),
                                             asset('caches', DATA['caches'], harvested=True)], [KDK])
    generic = one_cut('generic', 'generic', [asset('runtime', DATA['runtime']), asset('esp_generic', DATA['esp_generic'])],
                      [KDK], harvested=['caches'])
    return [nine, generic]


class Profiles(unittest.TestCase):
    """One release, several profiles (the 9,2 image and the generic one), cut from one commit."""

    def test_cache_rebuild_survives_merge_and_conflicts_refuse(self):
        cuts = two_profiles()
        config = R['cache_rebuild_config'](RELEASE_ASSEMBLY)
        cuts[1][0]['cache_rebuild'] = config
        result, _ = R['merge_releases'](cuts)
        self.assertEqual(result['cache_rebuild'], config)
        cuts[0][0]['cache_rebuild'] = dict(config, cache_uuid='different')
        with self.assertRaisesRegex(ValueError, 'different cache rebuild'):
            R['merge_releases'](cuts)

    def test_shared_assets_once_each_profile_says_its_rows(self):
        rel, problems = R['merge_releases'](two_profiles())
        self.assertEqual(problems, [])
        self.assertEqual([x['row'] for x in rel['assets']], ['runtime', 'esp_mbp92', 'caches', 'esp_generic'])
        self.assertEqual([x['row'] for x in rel['downloads']], ['kdk'])
        self.assertEqual(rel['harvested'], [])                       # shipped for the 9,2: listed once, as an asset
        self.assertEqual(sorted(rel['profiles']), ['alpha-v0.1.0', 'generic'])
        self.assertEqual(rel['profiles']['generic']['rows'], ['esp_generic', 'kdk', 'runtime'])
        self.assertEqual(rel['profiles']['generic']['harvested'], ['caches'])
        self.assertEqual(rel['profiles']['alpha-v0.1.0']['rows'], ['caches', 'esp_mbp92', 'kdk', 'runtime'])
        # the top level is the first profile's image, as a reader without "profiles" knows it
        self.assertEqual((rel['assembly'], rel['target'], rel['patch_set']), ('mbp92-26B131', 'mbp92', 'alpha-v0.1.0'))
        C = runpy.run_path(str(TOP / 'ci/contract/hao_contract.py'))
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / 'release.json').write_text(json.dumps(rel))
            self.assertEqual(C['check_release_file'](Path(d) / 'release.json'), [])

    def test_each_profile_entry_names_its_proven_models(self):
        patches = runpy.run_path(str(TOP / 'release/patches.py'))
        packs = patches['load_packs']()
        for target, proven in (('mbp92', ['MacBookPro9,2']), ('generic', [])):
            rel = dict(assembly='x', target=target, patch_set='s', recipes={}, dev_only_recipes=[], made_on_mac=[],
                       downloads=[KDK], assets=[asset('runtime', b'r')], harvested=['caches'])
            entry = R['profile_entry'](rel, patches, packs)
            self.assertEqual((entry['proven_models'], entry['rows'], entry['harvested']),
                             (proven, ['kdk', 'runtime'], ['caches']), target)

    def test_a_row_two_profiles_make_differently_is_a_problem(self):
        cuts = two_profiles()
        cuts[1][0]['assets'][0] = asset('runtime', b'another build')
        rel, problems = R['merge_releases'](cuts)
        self.assertIn('runtime: the profiles place it differently in assets', problems)
        self.assertEqual(rel['state'], 'incomplete')

    def test_one_macos_build_per_release(self):
        cuts = two_profiles()
        cuts[1][0]['golden_build'] = '26C5'
        with self.assertRaises(ValueError):
            R['merge_releases'](cuts)
        cuts = two_profiles()
        cuts[1][0]['profiles'] = cuts[0][0]['profiles']
        with self.assertRaises(ValueError):
            R['merge_releases'](cuts)

    def test_written_staged_and_summed_once(self):
        g = R['main'].__globals__
        saved = g['build_release']
        infrastructure = g['add_builder_assets']
        g['add_builder_assets'] = lambda rel, stage: None  # this test isolates profile merging
        cuts = dict(zip(('mbp92', 'generic'), two_profiles()))

        def fake(assembly, name, stage=None, **kw):
            rel, problems = cuts[Path(assembly).stem]
            for x in rel['assets']:
                (Path(stage) / x['file']).write_bytes(DATA[x['row']])
            return json.loads(json.dumps(rel)), problems
        g['build_release'] = fake
        try:
            with tempfile.TemporaryDirectory() as d:
                out, stage = Path(d) / 'release.json', Path(d) / 'stage'
                rc = R['main'](['--write', str(out), 'mbp92.json', 'generic.json', '--channel', 'alpha',
                                '--version', 'v0.0.1', '--stage', str(stage)])
                self.assertEqual(rc, 0)
                rel = json.loads(out.read_text())
                self.assertEqual(sorted(rel['profiles']), ['alpha-v0.1.0', 'generic'])
                sums = (stage / 'SHA256SUMS').read_text().splitlines()
                self.assertEqual(sorted(l.split()[1] for l in sums),
                                 sorted(['caches.tar', 'esp_generic.tar', 'esp_mbp92.tar', 'runtime.tar', 'release.json'])
                                 if (stage / 'release.json').exists() else
                                 ['caches.tar', 'esp_generic.tar', 'esp_mbp92.tar', 'runtime.tar'])
                self.assertEqual(R['check_stage'](rel, stage), [])
        finally:
            g['build_release'] = saved
            g['add_builder_assets'] = infrastructure



class UpstreamAssets(unittest.TestCase):
    def test_upstream_source_keeps_its_authors_home_folders_but_not_our_private_names(self):
        home = ('/' 'Users/' 'someone/Downloads/tool').encode()
        self.assertEqual(R['private_refs'](home), ['home folder'])
        self.assertEqual(R['private_refs'](home, upstream=True), [])

    def test_only_oclp_source_is_declared_upstream(self):
        classes = json.loads((TOP / 'release/release-classes.json').read_text())
        rows = classes.get('rows', classes)
        self.assertEqual(sorted(k for k, v in rows.items() if isinstance(v, dict) and v.get('upstream')), ['oclp_source'])


class CutDocs(unittest.TestCase):
    """The patch tracker and catalog are made at cut time beside the stage, never staged as release assets."""

    def test_write_docs(self):
        with tempfile.TemporaryDirectory() as d:
            stage = Path(d) / 'release'
            stage.mkdir()
            out = R['write_docs'](stage)
            self.assertEqual(out, Path(d) / 'release.docs')
            self.assertEqual(sorted(p.name for p in out.iterdir()), ['PATCHES.md', 'TRACKER.md'])
            self.assertEqual(list(stage.iterdir()), [])


if __name__ == '__main__':
    unittest.main()


class Installer(unittest.TestCase):
    """The USB installer's Recovery is part of the release: the beta assembly names its set, release.json lists each
    recipe by digest and the rows it reads, and an unproven recipe is listed (not refused) unless an installer
    waiver covers it."""
    BETA = TOP / 'profiles/mbp92-26B131-beta-v0.0.1.json'

    def test_the_stock_cache_form_is_cut_with_it(self):
        # owner 2026-11-30: the shared-cache rebuild is optional; a release carries both forms of the image
        generic = str(TOP / 'profiles/generic-26B131.json')
        got = [Path(x).stem for x in R['with_cache_forms']([str(self.BETA), generic])]
        self.assertEqual(got, ['mbp92-26B131-beta-v0.0.1', 'mbp92-26B131', 'generic-26B131'])
        stock = str(TOP / 'profiles/mbp92-26B131.json')
        self.assertEqual(len(R['with_cache_forms']([str(self.BETA), stock])), 2)

    def test_entry(self):
        P = runpy.run_path(str(TOP / 'release' / 'patches.py'))
        entry, problems, unvalidated = R['installer_entry'](self.BETA, P, P['load_packs']())
        listed = P['names'](P['set_path']('recovery'))
        self.assertEqual(problems, [])
        self.assertEqual(sorted(entry['recipes']), sorted(listed))
        self.assertEqual(entry['recipes']['rec-reinstall'], P['recipe_digest']('rec-reinstall'))
        self.assertIn('tahoe_basesystem', entry['inputs'])
        target = json.loads((TOP / 'release/targets/mbp92.json').read_text())     # what stick.py reads: lock.py path
        self.assertEqual(entry['esp'], {'lock': 'release/targets/mbp92.json', 'name': 'esp',
                                        'sha256': target['esp']['sha256']})
        self.assertEqual(entry['unvalidated'], unvalidated)
        self.assertIn('tahoe_basesystem', R['installer_rows'](self.BETA))
        self.assertEqual(R['installer_entry'](ASSEMBLY, P, P['load_packs']())[0], None)

    def test_generic_entry_takes_only_the_common_recovery(self):
        # 12-03: the generic release named no installer, so a Surface Book stick stopped 8 min in (rec_install_assistant
        # not resolved); it takes the Recovery packs its target's detect rules select, as hao create-installer does
        P = runpy.run_path(str(TOP / 'release' / 'patches.py'))
        generic = str(TOP / 'profiles/generic-26B131.json')
        entry, problems, _ = R['installer_entry'](generic, P, P['load_packs']())
        self.assertEqual(problems, [])
        of = {r: pn for pn, pd in P['load_packs']().items() for r in pd.get('recipes', [])}
        self.assertTrue(entry['recipes'] and all(of[n] == 'recovery' for n in entry['recipes']))
        self.assertIn('rec-reinstall', entry['recipes'])
        self.assertIn('rec_install_assistant', entry['inputs'])
        self.assertNotIn('oclp_hardware', entry['inputs'])        # the MacBookPro9,2's drivers are left out
        self.assertNotIn('esp', entry)                              # the user's OpenCore or the kit's

    def test_waiver_scope(self):
        P = runpy.run_path(str(TOP / 'release' / 'patches.py'))
        digest = P['recipe_digest']('rec-power')
        waived = [{'installer': 'recovery', 'recipe': 'rec-power', 'digest': digest}]
        left = lambda w: [x for x in P['installer_problems']('recovery', waivers=w) if 'rec-power' in x]
        if not left([]):
            self.skipTest('rec-power is proven')
        self.assertEqual(left(waived), [])
        self.assertTrue(left([dict(waived[0], installer='other')]))
        self.assertTrue(left([{'profile': 'recovery', 'recipe': 'rec-power', 'digest': digest}]))
