"""Behaviour of release/patches.py (sets, applies, stages). python3 -m unittest discover -s release/tests"""
import contextlib, hashlib, io, json, os, subprocess, sys, tempfile, unittest
from pathlib import Path

TOP = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(TOP / 'release'))
import patches


class Plan(unittest.TestCase):
    def setUp(self):
        self.d = Path(tempfile.mkdtemp())
        self.target = self.d / 'm.json'; self.target.write_text(json.dumps({'model': 'MacBookPro9,2'}))

    def patch(self, name, **p):
        (self.d / name).mkdir(); (self.d / name / 'patch.json').write_text(json.dumps(p))

    def plan(self, text, build='25G332'):
        s = self.d / 'set.txt'; s.write_text(text)
        return patches.plan(s, self.target, build, root=self.d)

    def test_set_order_comments_and_stages(self):
        self.patch('hook', applies='any', stage='oclp-hook')
        self.patch('data', applies='any', stage='post', inputs=['row_a', 'row_b'])
        self.patch('rec', applies='any', stage='recovery', inputs=['row_c'])
        self.assertEqual(self.plan('# a set\n\ndata   # trailing note\nhook\nrec\n'),
                         [('post', 'data', ['row_a', 'row_b']), ('oclp-hook', 'hook', []), ('recovery', 'rec', ['row_c'])])
        self.assertEqual(self.plan(''), [])

    def test_applies_by_model_and_build(self):
        self.patch('only332', applies={'builds': ['25G332']}, stage='post')
        self.patch('other', applies={'models': ['MacBookPro8,1']}, stage='post')
        self.assertEqual([n for _, n, _ in self.plan('only332\nother\n')], ['only332'])
        self.assertEqual(self.plan('only332\n', build='25G241'), [])

    def test_bad_patch_stops(self):
        self.patch('nostage', applies='any')
        self.patch('badkey', applies={'gpu': ['x']}, stage='post')
        self.patch('noapplies', stage='post')
        self.patch('badstage', applies='any', stage='s9')
        for n in ('nostage', 'badkey', 'noapplies', 'badstage'):
            with self.assertRaises(ValueError, msg=n):
                self.plan(n + '\n')
        with self.assertRaises(OSError):
            self.plan('missing\n')


class Optional(unittest.TestCase):
    """Optional patches: skipped when a row or its path is missing or the group is skipped, never on a hash mismatch;
    needs_any skips a consumer when no provider of its group runs."""
    def setUp(self):
        self.d = Path(tempfile.mkdtemp()); self.lock = self.d / 'lock'; self.lock.mkdir()
        self.target = self.d / 'm.json'; self.target.write_text(json.dumps({'model': 'MacBookPro9,2'}))
        self.patch('base', stage='post', inputs=['base_row'])
        self.patch('seed', stage='post', optional='caches', needs_any='caches')
        self.patch('icons', stage='post', optional='caches', inputs=['icons_row'])
        self.patch('fonts', stage='post', optional='caches', inputs=['fonts_row'])
        self.artifact('icons_row'); self.artifact('fonts_row')

    def patch(self, name, **p):
        (self.d / name).mkdir(); (self.d / name / 'patch.json').write_text(json.dumps({'applies': 'any', **p}))

    def artifact(self, row, body=b'payload', sha=None):
        f = self.d / ('store-' + row); f.write_bytes(body)
        (self.lock / row).write_text('# fixture\n%s %s\n' % (sha or hashlib.sha256(body).hexdigest(), f))

    def plan(self, skip=()):
        s = self.d / 'set.txt'; s.write_text('base\nseed\nicons\nfonts\n'); record = {}
        with contextlib.redirect_stderr(io.StringIO()) as err:
            out = patches.plan(s, self.target, '25G342', root=self.d, locks=[str(self.lock)], skip=skip, record=record)
        return [n for _, n, _ in out], record, err.getvalue()

    def test_present_rows_run(self):
        names, record, _ = self.plan()
        self.assertEqual(names, ['base', 'seed', 'icons', 'fonts'])
        self.assertEqual(record, {'ran': {'seed': 'caches', 'icons': 'caches', 'fonts': 'caches'}, 'skipped': {}})

    def test_absent_row_or_path_skips_only_that_patch(self):
        (self.lock / 'icons_row').unlink(); (self.d / 'store-fonts_row').unlink()
        names, record, err = self.plan()
        self.assertEqual(names, ['base'])   # seed: no provider left
        self.assertIn('optional icons skipped: no row icons_row in', err)
        self.assertIn('optional fonts skipped: row fonts_row: %s is not there' % (self.d / 'store-fonts_row'), err)
        self.assertEqual(record['skipped']['seed']['reason'], 'no provider of optional group caches runs')
        self.assertEqual(record['ran'], {})

    def test_one_provider_keeps_the_consumer(self):
        (self.lock / 'icons_row').unlink()
        self.assertEqual(self.plan()[0], ['base', 'seed', 'fonts'])

    def test_hash_mismatch_stops(self):
        self.artifact('icons_row', sha='0' * 64)
        with self.assertRaisesRegex(ValueError, 'icons_row: .* is not 0{64} \\(a corrupted input stops'):
            self.plan()

    def test_forced_skip_even_when_present(self):
        names, record, err = self.plan(skip=['caches'])
        self.assertEqual(names, ['base'])
        self.assertEqual({n: v['reason'] for n, v in record['skipped'].items()},
                         {n: 'group caches skipped (--skip-optional)' for n in ('seed', 'icons', 'fonts')})

    def test_required_patch_is_never_skipped_here(self):
        # base_row has no row: plan keeps base; staging (inputs.sh) stops on it as before
        self.assertIn('base', self.plan()[0])

    def test_cli_without_harvest_rows(self):
        # the repository's dev-ssh-alpha-v0.1.0 set with no rows at all: the cache group is skipped, the rest planned as before
        rec = self.d / 'optional.json'; empty = self.d / 'empty'; empty.mkdir()
        cmd = [sys.executable, '-I', str(TOP / 'release/patches.py'), 'plan', str(TOP / 'release/profiles/dev-ssh-alpha-v0.1.0.json'),
               str(TOP / 'release/targets/mbp92.json'), '26B131/25G342']
        full = subprocess.run(cmd + ['--locks', str(empty), '--skip-optional', 'none'], capture_output=True, text=True)
        r = subprocess.run(cmd + ['--locks', str(empty), '--record', str(rec)], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        got = json.loads(rec.read_text())
        self.assertEqual(got['ran'], {})
        self.assertIn('golden-gate-user-seed', got['skipped'])
        self.assertTrue(got['skipped']['golden-gate-icon-caches']['reason'].startswith('no row icon_caches_golden_gate in '))
        self.assertIn('optional golden-gate-shader-caches skipped: no row shader_caches_golden_gate', r.stderr)
        names = [l.split()[1] for l in r.stdout.splitlines()]
        self.assertEqual(names, [l.split()[1] for l in full.stdout.splitlines() if l.split()[1] not in got['skipped']])
        self.assertIn('dev-access', names)
        self.assertIn('no patch of optional group none', full.stderr)


class MissingRow(unittest.TestCase):
    """missing_row reads a row's sha256 as lock.py does: a file's sha256, or a sealed folder row's content hash."""
    def test_sealed_folder_row_is_checked_by_content(self):
        import runpy
        lock = runpy.run_path(str(TOP / 'release' / 'lock.py'))
        with tempfile.TemporaryDirectory() as d:
            d = Path(d); folder = d / 'art'; (folder / 'sub').mkdir(parents=True)
            (folder / 'a').write_bytes(b'a'); (folder / 'sub' / 'b').write_bytes(b'b')
            f = d / 'one.bin'; f.write_bytes(b'x')
            locks = d / 'lock'; locks.mkdir()
            (locks / 'folder_row').write_text('%s %s\n' % (lock['row_sha256'](str(folder)), folder))
            (locks / 'file_row').write_text('%s %s\n' % (hashlib.sha256(b'x').hexdigest(), f))
            self.assertIsNone(patches.missing_row('folder_row', [str(locks)]))
            self.assertIsNone(patches.missing_row('file_row', [str(locks)]))
            (folder / 'sub' / 'b').write_bytes(b'changed')
            with self.assertRaises(ValueError):
                patches.missing_row('folder_row', [str(locks)])


class Repo(unittest.TestCase):
    def test_assemblies_plan_for_their_builds(self):
        # every assembly of a macOS 27 build this tree has rows for plans its set with its own OS/DONOR pair
        # (requires stops a set on another pair; the matrix shows those)
        golden = {d.name for d in (TOP / 'release/inputs/golden').iterdir() if d.is_dir()}
        n = 0
        for f in sorted((TOP / 'profiles').glob('*.json')):
            a = json.loads(f.read_text())
            if a.get('golden_build') not in golden:
                continue
            n += 1
            r = subprocess.run([sys.executable, '-I', str(TOP / 'release/patches.py'), 'plan',
                                patches.set_path(a['patch_set']), str(TOP / 'release/targets' / (a['target'] + '.json')),
                                '%s/%s' % (a['golden_build'], a['donor_build'])], capture_output=True, text=True)
            self.assertEqual(r.returncode, 0, '%s: %s' % (f.name, r.stderr))
        self.assertGreater(n, 5)

    def test_every_patch_folder_has_its_recipe(self):
        # a target step is the stage's script (oclp-hook: src/kc-hook.sh, or src/hook.sh in the legacy runner;
        # post and recovery: apply.sh); a recipe without one declares the files the overlays install; inputs are rows
        rows = set()
        for lock in (TOP / 'release/inputs').iterdir():
            if lock.is_dir():
                rows |= {f.name for f in lock.iterdir() if f.is_file()}
        for lock in (TOP / 'release/inputs/golden').iterdir():   # golden-run reads inputs/golden/<build> first
            rows |= {f.name for f in lock.iterdir() if f.is_file()}
        for pj in (TOP / 'patches').glob('*/patch.json'):
            p, d = json.loads(pj.read_text()), pj.parent
            if p.get('status') == 'unfinished':   # no recipe yet, in no set (patches.check keeps it out of shipping)
                continue
            if 'target_step' not in p:
                self.assertTrue(p.get('files'), d.name)
            elif p['stage'] == 'oclp-hook':
                self.assertTrue((d / 'src/hook.sh').is_file() or (d / 'src/kc-hook.sh').is_file(), d.name)
            else:
                self.assertTrue((d / 'apply.sh').is_file(), d.name)
            for r in p.get('inputs', []):
                self.assertIn(r, rows, d.name)

    def test_tracker_and_catalog_are_made_not_committed(self):
        # made at cut time (patches.py tracker OUT, catalog OUT); a committed copy would be a document to keep current
        import patches
        self.assertFalse((TOP / 'patches/TRACKER.md').exists())
        self.assertFalse((TOP / 'docs/PATCHES.md').exists())
        self.assertIn('| hao-command | %s |' % patches.recipe_digest('hao-command')[:12], patches.tracker())
        self.assertIn('## hao-command', patches.catalog())


class Packs(unittest.TestCase):
    """packs/*.json: detection from the target, plan filtering, and the 9,2 plan unchanged under --packs auto."""
    DEFS = {'base': {'format': 1, 'detect': {'any_intel': True}, 'phase': 'installer', 'recipes': ['a']},
            'gpu': {'format': 1, 'detect': {'oclp_patchsets': ['Intel Ivy Bridge']}, 'phase': 'installer',
                    'recipes': ['b']},
            'other': {'format': 1, 'detect': {'board_ids': ['Mac-0000']}, 'phase': 'live-capable', 'recipes': ['c']}}

    def test_detection_for_the_real_target(self):
        got = patches.detect_packs(TOP / 'release/targets/mbp92.json', self.DEFS)
        self.assertEqual(sorted(got), ['base', 'gpu'])

    def test_plan_filters_unselected_packs(self):
        d = Path(tempfile.mkdtemp())
        for n in 'abcd':
            (d / n).mkdir(); (d / n / 'patch.json').write_text(json.dumps({'stage': 'post', 'applies': 'any'}))
        s = d / 'set.txt'; s.write_text('a\nb\nc\nd\n')
        t = d / 't.json'; t.write_text(json.dumps({'model': 'MacBookPro9,2'}))
        run = lambda packs: [n for _, n, _ in patches.plan(s, t, '25G342', root=d, packs=packs, pack_defs=self.DEFS)]
        self.assertEqual(run(None), ['a', 'b', 'c', 'd'])
        self.assertEqual(run(['base', 'gpu']), ['a', 'b', 'd'])      # d is in no pack: applies as before

    def test_pack_rules(self):
        bad = patches.pack_problems({'x': {'format': 1, 'detect': {}, 'phase': 'sometimes', 'recipes': ['nope']},
                                     'y': {'format': 1, 'detect': {'any_intel': True}, 'phase': 'installer',
                                           'recipes': ['hao-runtime']},
                                     'z': {'format': 1, 'detect': {'any_intel': True}, 'phase': 'installer',
                                           'recipes': ['hao-runtime']}})
        got = '\n'.join(bad)
        for want in ('x.json: needs format 1 and phase', 'x.json: detect is one of', 'x.json: no recipe nope',
                     'z.json: hao-runtime is already in pack y'):
            self.assertIn(want, got)

    def test_opt_in_packs_are_never_detected(self):
        defs = dict(self.DEFS, trial={'format': 1, 'detect': {'board_ids': ['Mac-6F01561E16C75D06']},
                                      'phase': 'live-capable', 'opt_in': True, 'recipes': ['c']})
        defs.pop('other')
        self.assertEqual(sorted(patches.detect_packs(TOP / 'release/targets/mbp92.json', defs)), ['base', 'gpu'])
        self.assertEqual(patches.pack_problems({'t': dict(defs['trial'], opt_in=False, recipes=[])}),
                         ['packs/t.json: opt_in is true or absent'])
        real = patches.load_packs()
        self.assertTrue(real['metal27']['opt_in'])
        self.assertNotIn('metal27', patches.detect_packs(TOP / 'release/targets/mbp92.json'))

    def test_mbp92_plan_is_unchanged_with_detected_packs(self):
        target = TOP / 'release/targets/mbp92.json'
        for s in ('golden-gate-26B131',):
            setfile = TOP / 'release/profiles' / (s + '.json')
            for build in ('26B131/25G342',):
                with contextlib.redirect_stderr(io.StringIO()):
                    self.assertEqual(patches.plan(setfile, target, build),
                                     patches.plan(setfile, target, build, packs=patches.detect_packs(target)), s)


class NoProfileStops(unittest.TestCase):
    """A target without its OCLP hardware profile stops detection (and so set generation and plan --packs auto)."""

    def test_missing_profile_stops(self):
        with tempfile.TemporaryDirectory() as d:
            t = Path(d) / 'nosuchmac.json'
            t.write_text(json.dumps({'model': 'X', 'board_id': 'Mac-0'}))
            with self.assertRaises(ValueError) as e:
                patches.detect_packs(t)
            self.assertIn('no OCLP hardware profile', str(e.exception))
            with self.assertRaises(ValueError):
                patches.generate({'target': 'nosuchmac'})

    def test_every_target_has_its_profile(self):
        for t in (TOP / 'release/targets').glob('*.json'):
            sets = patches.oclp_patchsets(t)                 # stops when the profile is missing
            # only the generic target (software graphics) has an empty list: no OCLP patch sets
            self.assertEqual(bool(sets), not json.loads(t.read_text()).get('generic'), t.name)


class DevPack(unittest.TestCase):
    """An end-user image carries nothing of a bench image's: dev recipes live in opt-in packs and dev sets only."""

    def test_bench_set_is_the_end_user_set_plus_pack_dev(self):
        profiles = TOP / 'release/profiles'
        dev = patches.load_packs()['dev']
        self.assertTrue(dev['opt_in'])
        for bench, end_user in (('dev-ssh-alpha-v0.1.0', 'golden-gate-26B131'), ('dev-beta-v0.0.1', 'beta-v0.0.1')):
            b, e = patches.names(profiles / (bench + '.json')), patches.names(profiles / (end_user + '.json'))
            self.assertEqual([n for n in b if n not in dev['recipes']], e, bench)
            self.assertEqual(sorted(set(b) - set(e)), ['dev-access'], bench)
        self.assertNotIn('dev', patches.detect_packs(TOP / 'release/targets/mbp92.json'))

    def test_the_repository_passes(self):
        self.assertEqual(patches.dev_problems(patches.load_packs()), [])

    def test_refusals(self):
        with tempfile.TemporaryDirectory() as d:
            root, sets = Path(d) / 'patches', Path(d) / 'sets'
            for name, status, script in (('probe', 'dev', ''), ('fix', 'product', 'x=$IMAGE_DEV_BUILD\n'),
                                         ('ok', 'product', '')):
                (root / name).mkdir(parents=True)
                (root / name / 'patch.json').write_text(json.dumps({'status': status}))
                (root / name / 'apply.sh').write_text(script)
            sets.mkdir()
            (sets / 'release.txt').write_text('ok\nprobe\n')
            (sets / 'dev-bench.txt').write_text('ok\nprobe\n')
            got = '\n'.join(patches.dev_problems({}, str(root), str(sets)))
            self.assertIn('probe: status dev, but in no opt-in pack', got)
            self.assertIn('set release: probe is a dev recipe', got)
            self.assertNotIn('set dev-bench', got)
            self.assertIn('fix: fix/apply.sh reads IMAGE_DEV_BUILD', got)
            packs = {'dev': {'opt_in': True, 'recipes': ['probe']}}
            (sets / 'release.txt').write_text('ok\n')
            (root / 'fix' / 'apply.sh').write_text('')
            self.assertEqual(patches.dev_problems(packs, str(root), str(sets)), [])


class Format(unittest.TestCase):
    """patches.check: patch.json keys and values, proof by digest, shipping sets select product patches only. The
    README is a document: only that it exists is checked."""
    README = '# x\n\n## Verify\nrun it\n\n## Validation\n%s\n'

    def setUp(self):
        self.d = Path(tempfile.mkdtemp()); self.sets = self.d / 'sets'; self.sets.mkdir()
        (self.d / 'patches').mkdir()

    def patch(self, name, validation='In use.', **p):
        d = self.d / 'patches' / name; d.mkdir()
        (d / 'patch.json').write_text(json.dumps({'stage': 'post', 'applies': 'any', 'status': 'product', **p}))
        (d / 'README.md').write_text(self.README % validation)

    def check(self, shipping=''):
        (self.sets / 'recovery.txt').write_text(shipping)
        return patches.check(self.d / 'patches', self.sets)

    def test_a_patch_in_the_format_passes(self):
        self.patch('ok'); self.patch('wip', validation='NEEDS VALIDATION: OPEN.')
        self.assertEqual(self.check('ok\nwip\n'), [])

    def test_each_rule(self):
        self.patch('nostatus', status='later'); self.patch('devship', status='dev')
        self.patch('oldrev', revision=2); self.patch('oldval', validated=True, validated_digest='0' * 64)
        (self.d / 'patches' / 'nojson').mkdir()
        self.patch('noreadme'); (self.d / 'patches' / 'noreadme' / 'README.md').unlink()
        got = '\n'.join(self.check('devship\n'))
        for want in ('nostatus: status', 'devship: status dev, but set recovery', 'oldrev: "revision" is gone',
                     'oldval: "validated" is gone', 'oldval: "validated_digest" is gone', 'nojson: no patch.json',
                     'noreadme: no README.md'):
            self.assertIn(want, got)
        self.assertNotIn('unknown patch.json keys', got)

    def test_optional_keys(self):
        self.patch('opt', optional='caches'); self.patch('cons', optional='caches', needs_any='caches')
        self.patch('badgroup', optional=True); self.patch('loose', needs_any='caches')
        got = '\n'.join(self.check())
        self.assertNotIn('opt:', got); self.assertNotIn('cons:', got)
        self.assertIn('badgroup: optional must be a group name', got)
        self.assertIn('loose: needs_any without optional', got)

    def edits(self, name, spec_name, spec):
        d = self.d / 'patches' / name / 'edits'; d.mkdir(exist_ok=True)
        (d / spec_name).write_text(json.dumps(spec))

    SPEC = {'format': 1, 'path': 'usr/lib/libx.dylib', 'origin': {'kind': 'apple'},
            'edits': [{'id': 'e', 'kind': 'literal', 'at': 16, 'find': '01', 'replace': '00', 'reason': 'why'}]}

    def test_declared_files(self):
        self.patch('good', inputs=['row_a'], files=[{'path': 'usr/lib/libx.dylib', 'edits': 'edits/x.json'},
                                                    {'path': 'usr/lib/new', 'origin': {'kind': 'hao', 'row': 'row_a'}}])
        self.edits('good', 'x.json', self.SPEC)
        self.assertEqual(self.check(), [])
        self.assertIn('1. e  literal at 0x10', patches.explain('libx.dylib', root=self.d / 'patches'))
        self.assertIn('origin   hao (row row_a)', patches.explain('good', root=self.d / 'patches'))

    def test_tree_and_install(self):
        self.patch('t', files=[{'path': 'usr/lib/hao', 'origin': {'kind': 'hao'}, 'tree': True,
                                'install': {'mode': '0755', 'owner': 'root:wheel', 'flags': ['restricted']}}])
        self.patch('badtree', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'tree': 'yes'}])
        self.patch('badinst', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'install': {'mode': 'rwx'}}])
        got = '\n'.join(self.check())
        self.assertFalse([l for l in got.splitlines() if l.startswith('t: ')])
        self.assertIn('badtree: files: a: "tree": true goes with an origin', got)
        self.assertIn('badinst: files: a: install is', got)
        self.assertIn('every file under it from hao', patches.explain('t', root=self.d / 'patches'))
        self.assertIn('install  mode 0755, owner root:wheel, flags restricted', patches.explain('t', root=self.d / 'patches'))
        self.assertIn('Installed mode 0755, owner root:wheel, flags restricted.', patches.catalog(root=self.d / 'patches'))

    def test_seed_content_needs_a_reason(self):
        why = 'macOS appends to this Metal cache on first GPU use'
        self.patch('seed', files=[{'path': 'Library/c/functions.data', 'origin': {'kind': 'hao'}, 'content': 'seed',
                                   'reason': why}])
        self.patch('badvalue', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'content': 'mutable', 'reason': why}])
        self.patch('noreason', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'content': 'seed'}])
        self.patch('blank', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'content': 'seed', 'reason': ' '}])
        self.patch('stray', files=[{'path': 'a', 'origin': {'kind': 'hao'}, 'reason': why}])
        got = '\n'.join(self.check())
        self.assertFalse([l for l in got.splitlines() if l.startswith('seed: ')], got)
        self.assertIn('badvalue: files: a: content is "seed"', got)
        self.assertIn('noreason: files: a: "content": "seed" needs a "reason"', got)
        self.assertIn('blank: files: a: "content": "seed" needs a "reason"', got)
        self.assertIn('stray: files: a: "reason" goes with "content": "seed"', got)
        self.assertIn('content  seed: ' + why, patches.explain('seed', root=self.d / 'patches'))
        self.assertIn('Seed (macOS changes it after install): M', patches.catalog(root=self.d / 'patches'))

    def test_explain_and_catalog_show_install_and_after(self):
        stamp = {'format': 1, 'path': 'EFI/x', 'origin': {'kind': 'hao', 'row': 'row_a'},
                 'edits': [{'id': 's', 'kind': 'op', 'op': 'hao.stamp', 'reason': 'why',
                            'args': {'kernel_collection': 'System/Library/KernelCollections/BootKernelExtensions.kc'}}]}
        self.patch('late', inputs=['row_a'], files=[
            {'path': 'usr/lib/list', 'origin': {'kind': 'hao'}, 'after': ['overlays', 'usr/lib/other'],
             'install': {'mode': '0644', 'owner': 'root:wheel'}},
            {'path': 'EFI/x', 'edits': 'edits/x.json', 'after': ['usr/lib/list']},
            {'path': 'usr/lib/plain', 'origin': {'kind': 'hao', 'row': 'row_a'}}])
        self.edits('late', 'x.json', stamp)
        self.assertEqual(self.check(), [])
        text = patches.explain('late', root=self.d / 'patches')
        self.assertIn('install  mode 0644, owner root:wheel\n  after    every overlay file installed first; usr/lib/other',
                      text)
        self.assertIn('after    System/Library/KernelCollections/BootKernelExtensions.kc (hao.stamp reads it); '
                      'usr/lib/list', text)
        self.assertIn('usr/lib/plain\n  origin   hao (row row_a)\n  install  default: root:wheel', text)
        md = patches.catalog(root=self.d / 'patches')
        self.assertIn('Installed mode 0644, owner root:wheel. Made after every overlay file installed first, '
                      '`usr/lib/other`.', md)
        self.assertIn('Made after `System/Library/KernelCollections/BootKernelExtensions.kc` (hao.stamp reads it), '
                      '`usr/lib/list`.', md)
        self.assertIn('- `usr/lib/plain`: whole file from hao (row row_a).\n', md)

    def test_declared_file_rules(self):
        self.patch('both', files=[{'path': 'a', 'edits': 'edits/a.json', 'origin': {'kind': 'hao'}}])
        self.patch('abs', files=[{'path': '/abs', 'origin': {'kind': 'hao'}}])
        self.patch('norow', files=[{'path': 'a', 'origin': {'kind': 'hao', 'row': 'missing'}}])
        self.patch('kind', files=[{'path': 'a', 'origin': {'kind': 'mystery'}}])
        self.patch('otherpath', files=[{'path': 'usr/lib/other', 'edits': 'edits/x.json'}])
        self.edits('otherpath', 'x.json', self.SPEC)
        self.patch('badspec', files=[{'path': 'usr/lib/libx.dylib', 'edits': 'edits/x.json'}])
        self.edits('badspec', 'x.json', dict(self.SPEC, edits=[dict(self.SPEC['edits'][0], reason='')]))
        self.patch('stray')
        self.edits('stray', 'loose.json', self.SPEC)
        self.patch('layers', files=[{'path': 'a', 'layer': 'hardware', 'origin': {'kind': 'oclp'}},
                                    {'path': 'b', 'layer': 'elsewhere', 'origin': {'kind': 'oclp', 'note': 'n'}},
                                    {'path': 'c', 'layer': 'hardware', 'origin': {'kind': 'oclp', 'row': 'nowhere', 'note': 'n'}},
                                    {'path': 'd', 'layer': 'hardware', 'origin': {'kind': 'oclp', 'row': 'oclp_hardware', 'note': 'n'}}])
        got = '\n'.join(self.check())
        for want in ('both: files: each entry is', 'abs: files: path must be relative', 'norow: files: a: origin row missing',
                     'kind: files: a: origin is', 'otherpath: edits/x.json: names usr/lib/libx.dylib',
                     'badspec: edits/x.json: e: reason is required', 'stray: edits/loose.json is not declared',
                     'layers: files: a: "layer"', 'layers: files: b: "layer"', 'layers: files: c: origin row nowhere'):
            self.assertIn(want, got)
        self.assertNotIn('layers: files: d', got)

    def digest(self, name):
        return patches.recipe_digest(name, root=self.d / 'patches')

    def test_documents_tests_and_text_leave_the_digest(self):
        self.patch('r', inputs=['row_a'], files=[{'path': 'usr/lib/libx.dylib', 'edits': 'edits/x.json'},
                                                 {'path': 'usr/lib/new', 'origin': {'kind': 'hao', 'row': 'row_a',
                                                                                     'note': 'n', 'name': 'shown'}}])
        self.edits('r', 'x.json', self.SPEC)
        d = self.d / 'patches' / 'r'
        (d / 'src').mkdir(); (d / 'src' / 'kc-hook.sh').write_text('#!/bin/sh\ntrue\n')
        rows = self.d / 'release' / 'inputs' / 'common'; rows.mkdir(parents=True)
        (rows / 'row_a').write_text('# made by X\n%s store/a\n' % ('a' * 64))
        first = self.digest('r')
        self.assertRegex(first, '^[0-9a-f]{64}$')
        (d / 'README.md').write_text('# other words\n'); (d / 'NOTES.md').write_text('notes\n')
        (d / 'tests').mkdir(); (d / 'tests' / 't.py').write_text('# a test\n')
        (d / 'src' / '__pycache__').mkdir(); (d / 'src' / '__pycache__' / 'x.pyc').write_bytes(b'x')
        (rows / 'row_a').write_text('# made by Y, another comment\n%s store/a\n' % ('a' * 64))
        spec = dict(self.SPEC, edits=[dict(self.SPEC['edits'][0], reason='other words', evidence='seen')])
        self.edits('r', 'x.json', spec)
        pj = json.loads((d / 'patch.json').read_text())
        pj['files'][1]['origin'].update(note='other', name='shown otherwise')
        pj.update(status='experiment', proven_on=[{'model': 'M', 'os': '26B131', 'digest': first, 'evidence': 'x'}])
        (d / 'patch.json').write_text(json.dumps(pj))
        renamed = self.d / 'patches' / 'renamed'; d.rename(renamed)
        self.assertEqual(self.digest('renamed'), first)
        self.assertEqual(self.check(), [])
        for change in (lambda: (renamed / 'src' / 'kc-hook.sh').write_text('#!/bin/sh\nfalse\n'),
                       lambda: (rows / 'row_a').write_text('%s store/a\n' % ('b' * 64)),
                       lambda: (rows / 'row_a').write_text('# check: payload os_build=X\n%s store/a\n' % ('a' * 64)),
                       lambda: self.edits('renamed', 'x.json', dict(spec, edits=[dict(spec['edits'][0], replace='02')])),
                       lambda: (renamed / 'patch.json').write_text(json.dumps(dict(pj, stage='oclp-hook'))),
                       lambda: (renamed / 'patch.json').write_text(json.dumps(dict(pj, files=pj['files'][:1])))):
            snapshot = {p: p.read_bytes() for p in renamed.rglob('*') if p.is_file()} | {rows / 'row_a': (rows / 'row_a').read_bytes()}
            change()
            self.assertNotEqual(self.digest('renamed'), first)
            for p, b in snapshot.items():
                p.write_bytes(b)
            self.assertEqual(self.digest('renamed'), first)

    def test_row_producers_source_is_its_row(self):
        self.patch('p')
        d = self.d / 'patches' / 'p'
        (d / 'apply.sh').write_text('true\n'); (d / 'make.sh').write_text('cc src/a.c\n')
        (d / 'src').mkdir(); (d / 'src' / 'a.c').write_text('int a;\n')
        (d / 'src' / 'lib').mkdir(); (d / 'src' / 'lib' / 'make').write_text('#!/bin/sh\n')
        (d / 'src' / 'lib' / 'x.m').write_text('x\n'); (d / 'src' / 'lib' / 'use.py').write_text('1\n')
        (d / 'build').mkdir(); (d / 'build' / 'make').write_text('#!/bin/sh\n')
        first = self.digest('p')
        for f in ('build/make', 'src/lib/make', 'src/lib/x.m'):          # a producer's source: its output is a row
            (d / f).write_text('changed\n')
            self.assertEqual(self.digest('p'), first, f)
        for f in ('src/a.c', 'make.sh', 'src/lib/use.py', 'apply.sh'):     # built or run at build time: installed
            old = (d / f).read_text(); (d / f).write_text('changed\n')
            self.assertNotEqual(self.digest('p'), first, f)
            (d / f).write_text(old)

    def test_make_reads(self):
        top = self.d
        (top / 'tools' / 'x').mkdir(parents=True); (top / 'tools' / 'x' / 'a.py').write_text('1\n')
        (top / 'tools' / 'x' / 'README.md').write_text('doc\n')
        self.patch('m', make_reads=['tools/x'])
        d = self.d / 'patches' / 'm'
        (d / 'make.sh').write_text('cp "$TOP/tools/x/a.py" "$1"\n')
        self.assertEqual(self.check(), [])
        first = self.digest('m')
        (top / 'tools' / 'x' / 'README.md').write_text('other doc\n')
        self.assertEqual(self.digest('m'), first)
        (top / 'tools' / 'x' / 'a.py').write_text('2\n')
        self.assertNotEqual(self.digest('m'), first)
        (d / 'make.sh').write_text('cp "$TOP/tools/x/a.py" "$1"; cp "$TOP/tools/z/b" "$1"\n')
        self.assertIn('m: make.sh reads tools/z/b: list it', '\n'.join(self.check()))
        self.patch('gone', make_reads=['tools/none'])
        self.assertIn('gone: make_reads: tools/none is not in the repository', '\n'.join(self.check()))

    def test_make_reads_of_a_src_build_call(self):
        top = self.d
        (top / 'src' / 'recovery' / 'x').mkdir(parents=True); (top / 'src' / 'recovery' / 'x' / 'x.c').write_text('1\n')
        (top / 'release' / 'build').mkdir(parents=True)
        (top / 'release' / 'build' / 'build').write_text('driver\n'); (top / 'release' / 'build' / 'targets.json').write_text('{}\n')
        self.patch('r', make_reads=['release/build/build'])
        (self.d / 'patches' / 'r' / 'make.sh').write_text(
            'python3.14 -I "$TOP/release/build/build" x --into "$1"   # source src/recovery/x\n')
        self.assertIn('r: make.sh reads src/recovery/x: list it', '\n'.join(self.check()))
        (self.d / 'patches' / 'r' / 'patch.json').write_text(json.dumps(
            {'stage': 'post', 'applies': 'any', 'status': 'product', 'make_reads': ['src/recovery/x', 'release/build/build', 'release/build/targets.json']}))
        self.assertEqual(self.check(), [])
        first = self.digest('r')
        (top / 'src' / 'recovery' / 'x' / 'x.c').write_text('2\n')
        self.assertNotEqual(self.digest('r'), first)

    def test_proven_on_names_a_digest(self):
        self.patch('a', proven_on=[{'model': 'M', 'os': '26B131', 'revision': 3, 'evidence': 'x'}])
        self.patch('b', proven_on=[{'model': 'M', 'os': '26B131', 'digest': 'abc', 'evidence': 'x'}])
        got = '\n'.join(self.check())
        self.assertIn('a: proven_on[0] needs model, os, digest, evidence', got)
        self.assertIn('b: proven_on[0]: digest must be the recipe digest', got)
        self.patch('c'); good = self.digest('c')
        p = {'proven_on': [{'model': 'M', 'os': '26B131', 'digest': '0' * 64, 'evidence': 'old bytes'},
                           {'model': 'M', 'os': '26B131', 'digest': good, 'evidence': 'now'}]}
        self.assertEqual([e['evidence'] for e in patches.proven(p, good)], ['now'])
        self.assertEqual(patches.proof(p, good, 'M', '26B131', None), ('proven', good))
        self.assertEqual(patches.proof(p, '1' * 64, 'M', '26B131', None), ('stale', good))
        self.assertEqual(patches.proof(p, good, 'N', '26B131', None), ('unproven', None))

    def test_proof_carries_by_installed_output(self):
        """A proof of an older digest counts while the recorded installed output of the current digest is the one it
        proved; another output, or an output recorded for another digest, leaves it as history."""
        self.patch('c'); now = self.digest('c')
        p = {'proven_on': [{'model': 'M', 'os': '26B131', 'digest': '0' * 64, 'output': '5' * 64, 'evidence': 'boot'}]}
        self.assertEqual(patches.proven(p, now), [])
        self.assertEqual(len(patches.proven(p, now, output='5' * 64)), 1)
        self.assertEqual(patches.proof(p, now, 'M', '26B131', None, '5' * 64), ('proven', now))
        self.assertEqual(patches.proof(p, now, 'M', '26B131', None, '6' * 64), ('stale', '0' * 64))
        (self.d / 'release').mkdir()
        record = self.d / 'release' / 'proof-outputs.json'
        root = self.d / 'patches'
        record.write_text(json.dumps({'recipes': {'c': {'digest': now, 'output': '5' * 64}}}))
        patches._outputs.clear()
        self.assertEqual(patches.current_output('c', now, root), '5' * 64)
        self.assertIsNone(patches.current_output('c', '1' * 64, root))
        self.patch('d', proven_on=[{'model': 'M', 'os': '26B131', 'digest': '0' * 64, 'output': 'x', 'evidence': 'b'}])
        self.assertIn('d: proven_on[0]: output must be', '\n'.join(self.check()))
        patches._outputs.clear()

    def test_output_hash_is_what_is_installed_not_where_source_lives(self):
        """output_hash: the materialised entries and row content; a moved or deleted script of a pure-file recipe and
        a row's path leave it, a changed byte, mode or row sha256 change it; a target step's content counts."""
        top = self.d / 'repo'; d = top / 'patches' / 'r'; (d / 'src').mkdir(parents=True)
        lock = top / 'release' / 'inputs' / 'common'; lock.mkdir(parents=True)
        (lock / 'row1').write_text('# a comment\n' + 'a' * 64 + ' store/x/one\n')
        (d / 'patch.json').write_text(json.dumps({'stage': 'post', 'inputs': ['row1'], 'files': [
            {'path': 'usr/lib/x', 'origin': {'kind': 'hao', 'row': 'row1'}}]}))
        report = [{'path': 'usr/lib/x', 'outcome': 'made', 'recipe': 'r', 'writers': ['r'], 'paths': ['usr/lib/x']}]
        man = {'base': {'pack': 'base', 'files': {'usr/lib/x': {'sha256': 'b' * 64, 'mode': '0755', 'owner': 'root:wheel',
                                                               'flags': []}}}}
        h = lambda **k: patches.output_hash('r', report, man, top / 'patches', [str(lock)], top, **k)
        first = h()
        (d / 'apply.sh').write_text('cp x y\n')
        self.assertEqual(h(), first)                      # a pure-file recipe: no step content
        self.assertNotEqual(h(step=True), first)
        (lock / 'row1').write_text('a' * 64 + ' store/moved/one\n')
        self.assertEqual(h(), first)                      # the row's path is not its content
        man['base']['files']['usr/lib/x']['mode'] = '0644'
        self.assertNotEqual(h(), first)
        man['base']['files']['usr/lib/x']['mode'] = '0755'
        (lock / 'row1').write_text('c' * 64 + ' store/x/one\n')
        self.assertNotEqual(h(), first)

    def test_a_script_is_one_declared_target_step(self):
        """A recipe's stage script exists exactly when patch.json declares it as "target_step" (script, reads,
        writes, why); without one its declared files come from the overlays; a recovery recipe has none: its
        files are what the installer's Recovery installs."""
        step = lambda **k: dict({'script': 'apply.sh', 'reads': ['row:r'], 'writes': ['usr/lib/x'],
                                 'why': 'Links on the target.'}, **k)
        files = [{'path': 'usr/lib/x', 'origin': {'kind': 'hao', 'row': 'r'}}]
        self.patch('stray', inputs=['r'], files=files); (self.d / 'patches/stray/apply.sh').write_text('true\n')
        self.patch('declared', inputs=['r'], files=files, target_step=step())
        (self.d / 'patches/declared/apply.sh').write_text('true\n')
        self.patch('pure', inputs=['r'], files=files)
        self.patch('noscript', inputs=['r'], files=files, target_step=step())
        self.patch('wrong', inputs=['r'], files=files, target_step=step(script='src/kc-hook.sh', reads=['row:q'],
                                                                         writes=['usr/lib/y'], why=''))
        self.patch('twice', inputs=['r'], files=files, target_step=step(writes=['usr/lib/x', 'usr/lib/x']))
        (self.d / 'patches/twice/apply.sh').write_text('true\n')
        self.patch('pre', files=files, inputs=['r'], preconditions=[{'path': 'private/var/db/x', 'present': 'no', 'why': 'w'}])
        (self.d / 'patches/wrong/apply.sh').write_text('true\n')
        self.patch('rec', stage='recovery', files=files, inputs=['r'])
        got = '\n'.join(self.check())
        self.assertIn('stray: apply.sh exists but no "target_step" declares it', got)
        self.assertNotIn('declared:', got); self.assertNotIn('pure:', got)
        self.assertIn('noscript: target_step script apply.sh does not exist', got)
        for x in ('target_step script is apply.sh for stage post', 'target_step reads row:q, which is not one of the '
                  'patch inputs', 'target_step why'):
            self.assertIn('wrong: ' + x, got)
        # a row is a recovery file's origin too (a release asset); it still needs its install mode
        self.assertIn('rec: recovery files: usr/lib/x: an installed file needs "install"', got)
        self.assertIn('twice: target_step writes is a list of installed paths (relative), each once', got)
        self.assertIn('pre: preconditions: each is', got)
        self.patch('recstep', stage='recovery', target_step=step())
        (self.d / 'patches/recstep/apply.sh').write_text('true\n')
        self.assertIn('recstep: a recovery recipe has no target step', '\n'.join(self.check()))

    def test_a_waiver_carries_over_by_installed_output_too(self):
        self.patch('c'); now = self.digest('c')
        (self.d / 'release').mkdir()
        (self.d / 'release' / 'proof-outputs.json').write_text(json.dumps({'recipes': {'c': {'digest': now,
                                                                                               'output': '5' * 64}}}))
        patches._outputs.clear()
        root = self.d / 'patches'
        self.assertTrue(patches.waives({'recipe': 'c', 'digest': now}, now, root))
        self.assertTrue(patches.waives({'recipe': 'c', 'digest': '0' * 64, 'output': '5' * 64}, now, root))
        self.assertFalse(patches.waives({'recipe': 'c', 'digest': '0' * 64, 'output': '6' * 64}, now, root))
        self.assertFalse(patches.waives({'recipe': 'c', 'digest': '0' * 64}, now, root))
        patches._outputs.clear()

    def test_proofs_lists_current_carried_and_archived(self):
        self.patch('c'); now = self.digest('c')
        self.patch('e', proven_on=[{'model': 'M', 'os': '26B131', 'digest': '0' * 64, 'evidence': 'old'}])
        text = patches.proofs_text('e', self.d / 'patches')
        self.assertIn('archived', text); self.assertIn('old', text)

    def test_diff_names_only_recipes_whose_bytes_changed(self):
        import subprocess
        top = self.d / 'repo'
        def git(*a):
            return subprocess.run(['git', '-C', str(top), *a], capture_output=True, text=True, check=True).stdout.strip()
        def commit(m):
            git('add', '-A'); git('-c', 'user.name=F', '-c', 'user.email=f@example.org', 'commit', '-qm', m)
            return git('rev-parse', 'HEAD')
        for n in ('a', 'b'):
            (top / 'patches' / n).mkdir(parents=True)
            (top / 'patches' / n / 'patch.json').write_text(json.dumps({'stage': 'post', 'applies': 'any'}))
            (top / 'patches' / n / 'apply.sh').write_text('echo %s\n' % n)
            (top / 'patches' / n / 'README.md').write_text('# %s\n' % n)
        git('init', '-q')
        base = commit('base')
        (top / 'patches' / 'a' / 'README.md').write_text('# a, in other words\n')
        (top / 'docs.md').write_text('doc\n')
        docs = commit('documents only')
        self.assertEqual(patches.diff(base, docs, top=top), [])
        (top / 'patches' / 'b' / 'apply.sh').write_text('echo b!\n')
        (top / 'patches' / 'c').mkdir()
        (top / 'patches' / 'c' / 'patch.json').write_text(json.dumps({'stage': 'post', 'applies': 'any'}))
        hook = commit('hook')
        got = patches.diff(docs, hook, top=top)
        self.assertEqual([l.split()[:2] for l in got], [['changed', 'b'], ['added', 'c']])
        rel = self.d / 'release.json'
        rel.write_text(json.dumps({'recipes': patches.tree_digests(base, top)}))
        self.assertEqual([l.split()[:2] for l in patches.diff(str(rel), hook, top=top)], [['changed', 'b'], ['added', 'c']])
        rel.write_text(json.dumps({'recipes': {'a': 3}}))
        with self.assertRaises(ValueError):
            patches.diff(str(rel), hook, top=top)

    def test_repo_patches_follow_the_format(self):
        self.assertEqual(patches.check(), [])


class TargetPlatformData(unittest.TestCase):
    """A target may carry platform_data (docs/layout.md); an edit spec's when_target names one of its keys."""

    def test_target_problems(self):
        self.assertEqual(patches.target_problems({'model': 'M'}), [])
        self.assertEqual(patches.target_problems({'model': 'M', 'platform_data': {'model_gates': {'renamed': 'N'},
                                                                                'other_key': [1, 'x']}}), [])
        self.assertIn('platform_data must be an object {KEY: VALUE}',
                      patches.target_problems({'model': 'M', 'platform_data': ['model_gates']}))
        self.assertTrue(any('Model-Gates' in p for p in
                            patches.target_problems({'model': 'M', 'platform_data': {'Model-Gates': 1}})))
        self.assertIn('needs "model"', patches.target_problems({'platform_data': {}}))

    def test_shipped_targets_follow_it(self):
        for t in (TOP / 'release/targets').glob('*.json'):
            self.assertEqual(patches.target_problems(json.loads(t.read_text())), [], t.name)

    def test_every_shipped_schema3_patch_is_discovered(self):
        names = patches.patch_names(str(TOP / 'patches'))
        self.assertGreaterEqual(len(names), 66)
        self.assertIn('golden-gate-hd4000-planes', names)
        self.assertIn('opencore-base', names)


if __name__ == '__main__':
    unittest.main()
