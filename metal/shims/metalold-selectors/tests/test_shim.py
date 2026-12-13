"""Host tests for metal/shims/metalold-selectors: build the shim, load it into an x86_64 process with stand-in legacy
classes (tests/fake_stack.m) and check every answer; check the Mach-O; check the kill switch. Needs Xcode's clang
and Rosetta (the shim and the stand-ins are x86_64 like the image's Metal clients); skips without them."""
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
UNIT = HERE.parent
TOP = UNIT.parents[2]
DRIVER = TOP / 'release' / 'build' / 'build'
SURVEY = UNIT / 'survey' / 'survey'


def rosetta():
    try:
        return subprocess.run(['arch', '-x86_64', '/usr/bin/true'], capture_output=True).returncode == 0
    except OSError:
        return False


@unittest.skipUnless(rosetta(), 'needs Rosetta to run the x86_64 shim')
class ShimTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        out = subprocess.run([sys.executable, '-I', str(DRIVER), 'metalold-selectors', '--out', cls.tmp.name],
                             capture_output=True, text=True)
        assert out.returncode == 0, out.stderr
        cls.artifact = pathlib.Path(cls.tmp.name) / 'metalold-selectors'
        cls.dylib = cls.artifact / 'libmetalold-selectors.dylib'
        cls.fake = pathlib.Path(cls.tmp.name) / 'fake_stack'
        # as in Metal.framework/Versions/A on the image: MetalOld.dylib (the command buffer stand-ins) and, beside it,
        # Metal (the wrapper, whose stubs come from its own image); another image implements waits of its own
        legacy = pathlib.Path(cls.tmp.name) / 'legacy'
        legacy.mkdir()
        metalold, cls.wrapper = legacy / 'MetalOld.dylib', legacy / 'Metal'
        cls.external = pathlib.Path(cls.tmp.name) / 'fake_external.dylib'
        cc = ['clang', '-arch', 'x86_64', '-fobjc-arc', '-framework', 'Foundation']
        for out, src in ((metalold, 'fake_metalold.m'), (cls.wrapper, 'fake_wrapper.m'), (cls.external, 'fake_external.m')):
            subprocess.run(cc + ['-dynamiclib', '-install_name', str(out), '-o', str(out), str(HERE / src)],
                           check=True, capture_output=True)
        subprocess.run(cc + ['-o', str(cls.fake), str(HERE / 'fake_stack.m'), str(metalold)], check=True, capture_output=True)
        for f in (cls.fake, metalold, cls.wrapper, cls.external):
            subprocess.run(['codesign', '-f', '-s', '-', str(f)], check=True, capture_output=True)

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_fake(self, env=None):
        full = dict(os.environ, **(env or {}))
        return subprocess.run([str(self.fake), str(self.dylib), str(self.wrapper), str(self.external)], capture_output=True,
                              text=True, env=full, timeout=120)

    # The host's own x86_64 Metal is in the test process (Foundation loads it) under the real class names, and its
    # classes cannot be initialized under Rosetta here, so the constructor stays off (METALOLD_SELECTORS=0, which is
    # also the kill switch under test) and the stand-ins are attached through the prefixed entry point. The
    # constructor path runs for real in `survey/survey` against a legacy runtime (test_survey_on_legacy_stack).
    def test_answers(self):
        p = self.run_fake({'METALOLD_SELECTORS': '0'})
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertIn('constructor attached: 0', p.stdout)
        self.assertIn('PASSED: 0 failures', p.stdout)
        self.assertNotIn('FAIL', p.stdout)
        self.assertGreater(p.stdout.count('\nok '), 30)

    # Swift's `await commandBuffer.completed()` / `.scheduled()` on the legacy stack: OCLP's wrapper answers both
    # selectors with empty stubs, which never call the block (Weather's precipitation map snapshot never finished).
    def test_async_waits(self):
        p = self.run_fake({'METALOLD_SELECTORS': '0'})
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        for line in ('fake wrapper: empty wait stubs installed from its own image',
                     "command buffer: the wrapper's empty completed-async stub is replaced",
                     'command buffer: completed-async does not call the block before completion',
                     'command buffer: completed-async calls the block with the buffer after completion',
                     'command buffer: completed-async on a completed buffer calls the block',
                     'command buffer: scheduled-async does not call the block before scheduling',
                     'command buffer: scheduled-async calls the block with the buffer after scheduling',
                     'command buffer: each wait calls its block once',
                     "command buffer: a class's own async waits are kept",
                     "command buffer: another image's async waits are kept",
                     'command buffer: 200 pending waits leave the global queues their workers',
                     'command buffer: no block of a pending wait runs before completion',
                     'command buffer: after delayed completion each of 200 waits calls its block once, with its buffer',
                     'attach is idempotent'):
            self.assertIn('\nok ' + line + '\n', '\n' + p.stdout)

    @unittest.skipUnless(os.environ.get('METALOLD_SELECTORS_LEGACY_RUNTIME') and os.environ.get('METALOLD_SELECTORS_TARGET_PROTOCOLS'),
                         'set METALOLD_SELECTORS_LEGACY_RUNTIME (a metal/shaders replay runtime) and METALOLD_SELECTORS_TARGET_PROTOCOLS')
    def test_survey_on_legacy_stack(self):
        import json
        with tempfile.TemporaryDirectory() as tmp:
            out = subprocess.run([sys.executable, '-I', str(SURVEY), str(self.dylib), os.environ['METALOLD_SELECTORS_LEGACY_RUNTIME'],
                                  os.environ['METALOLD_SELECTORS_TARGET_PROTOCOLS'], tmp], capture_output=True, text=True)
            self.assertEqual(out.returncode, 0, out.stderr)
            artifact = pathlib.Path(tmp)
            after = json.loads((artifact / 'survey-after.json').read_text())
        device = after['classes']['MTLIGAccelDevice']
        still = {m['selector'] for m in device['missing']}
        for sel in ('-supportsDynamicAttributeStride', '-newResidencySetWithDescriptor:error:', '-newIOFileHandleWithURL:error:',
                    '-sparseTileSizeWithTextureType:pixelFormat:sampleCount:sparsePageSize:', '-maximumConcurrentCompilationTaskCount'):
            self.assertNotIn(sel, still)

    def test_macho(self):
        info = subprocess.run(['otool', '-hv', '-L', str(self.dylib)], capture_output=True, text=True).stdout
        self.assertIn('X86_64', info)
        self.assertIn('DYLIB', info)
        self.assertIn('/usr/lib/libmetalold-selectors.dylib', info)
        self.assertNotIn('Metal.framework', info, 'the shim must not link Metal: it loads inside Metal')
        sign = subprocess.run(['codesign', '-dv', str(self.dylib)], capture_output=True, text=True).stderr
        self.assertIn('Signature=adhoc', sign)

    def test_build_record(self):
        import json
        record = json.loads((self.artifact / 'build.json').read_text())
        self.assertEqual(record['target'], 'metalold-selectors')
        self.assertIn('metal/shims/metalold-selectors/metalold_selectors.m', record['sources'])
        self.assertIn('libmetalold-selectors.dylib', record['outputs'])


class SurveyToolsTest(unittest.TestCase):
    def test_parse_protocols(self):
        sample = '''@protocol MTLDevice <NSObject>
@required
-[MTLDevice name];
@optional
-[MTLDevice newResidencySetWithDescriptor:error:];
@end
@interface MTLBufferDescriptor : NSObject <NSCopying> {
}
-[MTLBufferDescriptor length];
@end
'''
        with tempfile.TemporaryDirectory() as tmp:
            src = pathlib.Path(tmp) / 'objc.txt'
            src.write_text(sample)
            out = pathlib.Path(tmp) / 'p.json'
            subprocess.run([sys.executable, '-I', str(UNIT / 'survey' / 'parse_protocols.py'), str(src), str(out)], check=True, capture_output=True)
            import json
            data = json.loads(out.read_text())
        self.assertEqual(data['protocols']['MTLDevice']['parents'], ['NSObject'])
        self.assertEqual(data['protocols']['MTLDevice']['methods'], [['-', 'name', True], ['-', 'newResidencySetWithDescriptor:error:', False]])
        self.assertEqual(data['classes']['MTLBufferDescriptor'], {'super': 'NSObject', 'methods': [['-', 'length']]})


if __name__ == '__main__':
    unittest.main()
