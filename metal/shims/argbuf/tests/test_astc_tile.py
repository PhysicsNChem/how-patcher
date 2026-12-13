"""Host test for libargbuf's ASTC tiles as WeatherMaps uploads them (diag#0055, 2026-11-17): WeatherMaps writes a KTX
ASTC 8x8 tile into its pool texture only when the texture's pixelFormat equals the KTX format. libargbuf's stand-in is
RGBA8, so -pixelFormat must answer the ASTC format to the app (and RGBA8 to the Metal stack). Builds src/device like
make does, links tests/astc_tile_probe.m against it, runs it under Rosetta with and without AGB_ASTC_REPORT_RGBA8.
Also: the device class the hooks are installed on answers isASTCPixelFormatsSupported YES (tests/astc_claim_probe.m;
VFX refuses ASTC images when it is NO, so Weather's sky had no clouds), and every way to an ASTC texture's contents gives
what a GPU with ASTC gives or is refused without touching the caller's memory (tests/astc_access_probe.m).
Run: python3.14 -I -B -m unittest discover -s metal/shims/argbuf/tests
"""
import os
import platform
import subprocess
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SRC = HERE.parent / 'src' / 'device'
X86 = ['-arch', 'x86_64', '-mmacosx-version-min=11.7']
ALL = 512 * 512


@unittest.skipUnless(platform.system() == 'Darwin', 'needs macOS (x86_64 build, Rosetta)')
class AstcTile(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        t = Path(cls.tmp.name)
        lib, cls.probe, cls.claim, cls.access = t / 'libargbuf.dylib', t / 'astc_tile_probe', t / 'astc_claim_probe', t / 'astc_access_probe'
        subprocess.run(['xcrun', 'clang', *X86, '-fobjc-arc', '-O1', '-Wall', '-Wextra', '-Wno-unused-parameter',
                        '-Wno-protocol', '-Wno-mismatched-parameter-types', '-Wl,-no_warn_inits', '-dynamiclib',
                        str(SRC / 'argbuf.m'), str(SRC / 'astc.m'), str(SRC / 'heap.m'), str(SRC / 'trace.m'), str(SRC / 'argbuf_tramp.s'),
                        '-framework', 'Foundation', '-framework', 'Metal', '-late', '-o', str(lib)], check=True)
        subprocess.run(['xcrun', 'clang', *X86, '-fobjc-arc', str(HERE / 'astc_tile_probe.m'), str(lib),
                        '-framework', 'Foundation', '-framework', 'Metal', '-o', str(cls.probe)], check=True)
        subprocess.run(['xcrun', 'clang', *X86, '-fobjc-arc', str(HERE / 'astc_claim_probe.m'), str(lib),
                        '-framework', 'Foundation', '-o', str(cls.claim)], check=True)
        subprocess.run(['xcrun', 'clang', *X86, '-fobjc-arc', str(HERE / 'astc_access_probe.m'), str(lib),
                        '-framework', 'Foundation', '-framework', 'Metal', '-late', '-o', str(cls.access)], check=True)
        for f in (lib, cls.probe, cls.claim, cls.access):
            subprocess.run(['codesign', '-f', '-s', '-', str(f)], check=True, capture_output=True)

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_probe(self, **env):
        r = subprocess.run([str(self.probe)], capture_output=True, text=True,
                           env={'PATH': os.environ.get('PATH', '/usr/bin:/bin'), **env})
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        return {line.split(None, 1)[0]: line.split(None, 1)[1] for line in r.stdout.splitlines() if not line.startswith('device ')}

    def test_weather_tile_uploads(self):
        got = self.run_probe()
        self.assertEqual(got['R'], f'reported 212 uploaded yes texels {ALL}/{ALL}')
        self.assertEqual(got['B'], f'reported 212 uploaded yes texels {ALL}/{ALL}')
        self.assertEqual(got['P'], 'reported 70')

    def test_second_texture_class_decodes_once(self):
        # a texture class that inherits the hooked upload method is not hooked again: before, the upload hook kept one
        # original in a global, the second install pointed it at the hook itself, and the next upload recursed until
        # the stack ran out (Weather on laptop1, 2026-12-13)
        got = self.run_probe()
        self.assertEqual(got['S'], f'reported 212 uploaded yes texels {ALL}/{ALL}')
        self.assertEqual(got['R2'], f'reported 212 uploaded yes texels {ALL}/{ALL}')

    def test_rgba8_report_drops_tiles(self):
        # the image's behaviour before the fix: the tile reports RGBA8 and WeatherMaps' guard drops it
        got = self.run_probe(AGB_ASTC_REPORT_RGBA8='1')
        self.assertEqual(got['R'], f'reported 70 uploaded no texels 0/{ALL}')
        self.assertEqual(got['B'], f'reported 70 uploaded no texels 0/{ALL}')

    def test_access_paths(self):
        # uploads (replaceRegion, blit), readback (getBytes short and long form, blit into a buffer) as ASTC blocks laid
        # out as the caller asked, views of the same block size (LDR, sRGB), nil for another block size, and 6x6
        # readback refused without writing: before, getBytes wrote RGBA8 rows into memory sized for blocks (4x4: four
        # times the blocks' size, past the end of the caller's buffer)
        r = subprocess.run([str(self.access)], capture_output=True, text=True, timeout=300,
                           env={'PATH': os.environ.get('PATH', '/usr/bin:/bin')})
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        lines = [l for l in r.stdout.splitlines() if ': ' in l and not l.startswith('device ')]
        cases = {l.split(': ', 1)[0] for l in lines}
        for fmt in ('4x4', '8x8'):
            for case in ('upload, replaceRegion', 'upload, blit', 'getBytes', 'getBytes, padded rows', 'blit readback',
                         'view, same format', 'view, sRGB', 'view, another block size'):
                self.assertIn(f'{fmt} {case}', cases)
        for case in ('6x6 upload, replaceRegion', '6x6 getBytes refused, memory untouched', '6x6 blit readback refused, buffer untouched'):
            self.assertIn(case, cases)
        self.assertEqual([l for l in lines if ': CORRECT' not in l], [])
        self.assertTrue(r.stdout.rstrip().endswith('ALL CORRECT'), r.stdout)

    def run_claim(self, **env):
        r = subprocess.run([str(self.claim)], capture_output=True, text=True,
                           env={'PATH': os.environ.get('PATH', '/usr/bin:/bin'), **env})
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        return r.stdout.strip()

    def test_driver_device_claims_astc(self):
        # only the class the hooks are on answers YES; the base class (every other device) keeps its NO
        self.assertEqual(self.run_claim(), 'base 0 driver 1')

    def test_claim_switches(self):
        self.assertEqual(self.run_claim(AGB_ASTC_KEEP_UNSUPPORTED='1'), 'base 0 driver 0')
        self.assertEqual(self.run_claim(AGB_ASTC_DISABLE='1'), 'base 0 driver 0')


if __name__ == '__main__':
    unittest.main()
