"""Kernel identity selection must not silently fall back to a different ABI."""
import hashlib
import importlib.machinery
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

ROOT=Path(__file__).resolve().parents[1]
loader=importlib.machinery.SourceFileLoader('profile_kit',str(ROOT/'kernel-fixes'))
spec=importlib.util.spec_from_loader(loader.name,loader)
kit=importlib.util.module_from_spec(spec);loader.exec_module(kit)

class Profiles(unittest.TestCase):
    def test_identity_requires_both_fields_and_reports_pending_definitions(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);folder=root/'fixture';folder.mkdir()
            profile=dict(kernel=dict(sha256='a'*64,uuid='b'*32),definitions={},pending={'early-vm.json':'needs Boot KC'})
            (folder/'profile.json').write_text(json.dumps(profile))
            with patch.object(kit,'PROFILES',root):
                self.assertEqual(kit.select_profile(sha256='a'*64),folder)
                self.assertEqual(kit.select_profile(uuid='b'*32),folder)
                with self.assertRaises(ValueError):kit.select_profile(sha256='c'*64,uuid='b'*32)
                with self.assertRaisesRegex(ValueError,'needs Boot KC'):kit.select_profile(uuid='b'*32,needs=['early-vm.json'])

    def test_changed_definition_and_explicit_wrong_kernel_refuse(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);folder=root/'fixture';folder.mkdir()
            (folder/'entry.json').write_text('changed')
            (folder/'profile.json').write_text(json.dumps(dict(kernel=dict(sha256='a'*64,uuid='b'*32),definitions={'entry.json':{'sha256':'c'*64}})))
            with patch.object(kit,'PROFILES',root), self.assertRaises(ValueError):
                kit.select_profile(uuid='b'*32,needs=['entry.json'])
            kernel=root/'kernel';kernel.write_bytes(b'another kernel')
            with self.assertRaisesRegex(ValueError,'another kernel'):
                kit.commpage_arguments(['--profile='+str(folder),'--kernel='+str(kernel)])

    def test_pending_profile_is_valid_capture_but_not_an_installable_artifact(self):
        for folder in (ROOT/'profiles').iterdir():
            if not (folder/'profile.json').exists():continue
            profile=json.loads((folder/'profile.json').read_text())
            for name, metadata in profile['definitions'].items():
                self.assertEqual(metadata['sha256'],hashlib.sha256((folder/name).read_bytes()).hexdigest())
            if (folder/'kc-recipe.json').exists():
                recipe=json.loads((folder/'kc-recipe.json').read_text())
                self.assertEqual(recipe['kernel_sha256'],profile['kernel']['sha256'])
                self.assertIn('early_vm_template',recipe)

    def test_port_profile_amfi_new_caller_and_vm_flags_struct_shift(self):
        import sys
        sys.path.insert(0, str(ROOT))
        import port_profile as pp
        from types import SimpleNamespace

        # AMFI: new caller using an existing slot passes; new unknown slot or changed caller refuses.
        p = object.__new__(pp.Port)
        p.old, p.new, p.profile, p.evidence = SimpleNamespace(sha256='0'*64), SimpleNamespace(sha256='1'*64), {'userspace_build': '26B131'}, {}
        p.load = lambda name: {'kernel_sha256': '0'*64, 'evidence': 'orig'}
        with patch.object(pp, 'pointer_uses', side_effect=[{'_a': [('call', 456)]}, {'_a': [('call', 456)], '_b': [('call', 456)]}]):
            p.amfi()
        self.assertEqual(p.evidence['amfi-layout.json']['added_callers'], {'_b': ['call 0x1c8']})
        with patch.object(pp, 'pointer_uses', side_effect=[{'_a': [('call', 456)]}, {'_a': [('call', 456)], '_b': [('call', 464)]}]):
            with self.assertRaisesRegex(pp.Missing, 'AMFI interface slot uses differ'):
                p.amfi()
        with patch.object(pp, 'pointer_uses', side_effect=[{'_a': [('call', 456)]}, {'_a': [('call', 464)]}]):
            with self.assertRaisesRegex(pp.Missing, 'AMFI interface slot uses differ'):
                p.amfi()

        # VM flags tolerance: uniform +8 struct displacement shift passes; non-uniform shift or changed immediate refuses.
        p.profile = {'fixed_beyond_max': '0x200000', 'map_jit_flag': '0x800000'}
        tol = p.flags_tolerance()
        ins = lambda text: SimpleNamespace(text=text)
        self.assertTrue(tol(ins('mov ecx, dword ptr [r12 + 0x74]'), ins('mov ecx, dword ptr [r12 + 0x7c]')))
        self.assertTrue(tol(ins('add rdi, 0x8'), ins('add rdi, 0x10')))
        self.assertFalse(tol(ins('mov ecx, dword ptr [r12 + 0x74]'), ins('mov ecx, dword ptr [r12 + 0x84]')))
        self.assertFalse(tol(ins('mov dword ptr [r12 + 0x68], 0x6'), ins('mov dword ptr [r12 + 0x70], 0x7')))
