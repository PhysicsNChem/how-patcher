"""Host tests for the IGIL rewrite (src/compiler/igil_rewrite.c) on IGIL captured from the HD 4000 compiler.

Fixtures are the IGIL text the IGIL target (libIGIL-Metal) produced for this tool's own kernels (kernels/*.metal),
captured with harness/dbg.py. Run: python3.14 -I -B -m unittest discover -s src/shims/argbuf/tests
"""
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SRC = HERE.parent / 'src'
FIX = HERE / 'fixtures'


def config():
    text = (SRC / 'argbuf_config.h').read_text()
    return {k: int(v) for k, v in re.findall(r'#define AGB_(\w+)\s+(\d+)', text)}


class Rewrite(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.tool = Path(cls.tmp.name) / 'igil_tool'
        subprocess.run(['clang', '-O1', '-Wall', '-Wextra', '-Werror', str(SRC / 'compiler/igil_rewrite.c'),
                        str(SRC / 'compiler/igil_tool.c'), '-o', str(cls.tool)], check=True)
        cls.cfg = config()

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def rewrite(self, text):
        src = Path(self.tmp.name) / 'in.igil'
        dst = Path(self.tmp.name) / 'out.igil'
        src.write_text(text)
        r = subprocess.run([str(self.tool), str(src), str(dst)], capture_output=True, text=True)
        self.assertIn(r.returncode, (0, 1), r.stderr)
        return r.returncode == 0, dst.read_text(), r.stdout

    def fixture(self, name):
        return self.rewrite((FIX / name).read_text())

    def locations(self, text, kind):
        return [int(m) for m in re.findall(kind + r' \w+.*?=\s*\{[^}]*?LOCATION_INDEX, (\d+), 0', text, re.S)]

    def test_texture_and_pointer(self):
        # t1: texture member read + device pointer member (probe4 t1)
        changed, out, _ = self.fixture('t1.igil')
        self.assertTrue(changed)
        self.assertNotIn('LD_UAV_TYPED', out)
        self.assertRegex(out, r'LOAD r\d+, r\d+, t\[r\d+\.x\], 2D;')
        c = self.cfg
        self.assertEqual(self.locations(out, 'DCL_RESOURCE'), list(range(c['TEX_SLOT'], c['TEX_SLOT'] + c['TEX_COUNT'])))
        self.assertEqual(self.locations(out, 'DCL_UAVRAW')[-c['BUF_COUNT']:],
                         list(range(c['BUF_SLOT'], c['BUF_SLOT'] + c['BUF_COUNT'])))

    def test_fixed_binding_table_index(self):
        # binding table = constant buffers, textures, UAVs by register: the first added UAV must sit at BUF_BTI
        for name in ('t1.igil', 't5.igil', 'kab.igil'):
            changed, out, _ = self.fixture(name)
            self.assertTrue(changed, name)
            ncb = out.count('DCL_CONSTANTBUFFER C')
            ntex = out.count('DCL_RESOURCE t')
            first = int(re.search(r'DCL_UAVRAW u(\d+), TRUE =\s*\{\s*KERNEL_ARGUMENT, \d+,\s*LOCATION_INDEX, '
                                  + str(self.cfg['BUF_SLOT']) + ', 0', out).group(1))
            self.assertEqual(ncb + ntex + first, self.cfg['BUF_BTI'], name)

    def test_constant_pointer_retargeted(self):
        # kab: `constant` pointers loaded from the argument buffer are dereferenced through C0, which ignores the
        # pointer's high word; the rewrite moves every such access to the fixed UAV range
        changed, out, _ = self.fixture('kab.igil')
        self.assertTrue(changed)
        src = (FIX / 'kab.igil').read_text()
        # first-level loads from the argument buffer itself stay on C0
        self.assertIn('LD_RAW_PTR r26, r25, C0;', out)
        # loads through a pointer that came from the argument buffer move off C0
        for before, after in (('LD_RAW_PTR r27, r26, C0;', 'LD_RAW_PTR r27, r26, u'),
                              ('LD_RAW_PTR r67, r66, C0;', 'LD_RAW_PTR r67, r66, u')):
            self.assertIn(before, src)
            self.assertNotIn(before, out)
            self.assertIn(after, out)

    def samplers(self, text):
        return [(int(a), int(b)) for a, b in re.findall(r'DCL_SAMPLER s(\d+) =\s*\{\s*KERNEL_ARGUMENT, \d+,\s*LOCATION_INDEX, (\d+), 0', text)]

    def test_sampler_range(self):
        # ks: texture + sampler members; both handles are offset into declared ranges
        changed, out, _ = self.fixture('ks.igil')
        self.assertTrue(changed)
        c = self.cfg
        self.assertEqual(self.samplers(out), [(k, c['SAMP_SLOT'] + k) for k in range(c['SAMP_COUNT'])])
        self.assertEqual(len(re.findall(r'SAMPLE_L .*t\[r\d+\.x\], s0\[r\d+\.x\]', out)), 2)

    def test_sampler_range_after_own_sampler(self):
        # c7 compiled with the IGILTextureTypeEncode wrapper: the function's own sampler is s0, so the argument-buffer
        # range starts at s1 and the handle is offset by 1
        src = (FIX / 'k13-c7-kept.igil').read_text()
        self.assertRegex(src, r'SAMPLE_L .*s0\[r\d+\.x\]')
        changed, out, _ = self.fixture('k13-c7-kept.igil')
        self.assertTrue(changed)
        c = self.cfg
        self.assertEqual(self.samplers(out)[1:], [(1 + k, c['SAMP_SLOT'] + k) for k in range(c['SAMP_COUNT'])])
        self.assertRegex(out, r'IADD r(\d+)\.x, r\d+\.x, 1;\n\tSAMPLE_L .*s0\[r\1\.x\]')
        self.assertRegex(out, r'SAMPLE_L .*t0, s0, ')   # the function's own sample is untouched

    def sampler_nums(self, text):
        return [m for m in re.findall(r'DCL_RESOURCE t\d+, 2D, FLOAT =\s*\{[^}]*?SAMPLER_NUM, \[([^\]]*)\]', text, re.S)]

    def test_graphics_sampler_num(self):
        # probe19's render functions, captured on the HD 4000 (fragment implicit LOD and level(0), vertex level(0), two
        # argument buffers): vertex and pixel programs get a sampler only when a declared texture names it in
        # SAMPLER_NUM; with none named every argument-buffer sample returned 0. The texture range names every sampler
        # of the program; the sample itself keeps its dynamic index into the declared sampler range.
        c = self.cfg
        names = ', '.join(str(k) for k in range(c['SAMP_COUNT']))
        for name, samples in (('p19-implicit.igil', 1), ('p19-level0.igil', 1), ('p19-vsample.igil', 1), ('p19-two.igil', 2)):
            changed, out, _ = self.fixture(name)
            self.assertTrue(changed, name)
            self.assertEqual(self.samplers(out), [(k, c['SAMP_SLOT'] + k) for k in range(c['SAMP_COUNT'])], name)
            self.assertEqual(self.sampler_nums(out), [names] * c['TEX_COUNT'], name)
            self.assertEqual(len(re.findall(r'SAMPLE\w* [^;]*, t\[r\d+\.x\], s0\[r\d+\.x\]', out)), samples, name)

    def own_sampler_num(self, text, reg='t0'):
        m = re.search(r'DCL_RESOURCE %s, 2D, FLOAT =\s*\{[^}]*?SAMPLER_NUM, \[([^\]]*)\]' % reg, text, re.S)
        return m and m.group(1)

    def test_graphics_own_texture_argument_buffer_sampler(self):
        # a function's own texture sampled with an argument-buffer sampler (probe19's owntex, vowntex, ownboth; IGIL
        # from the host harness, replay runtime r38 + ICBE_WRAP_DUMP_DIR): the IGIL target names the base of the dynamic
        # sampler index on the texture (s0[rH] -> SAMPLER_NUM [0]) and the rewrite moves the index to sbase + handle,
        # so the texture must name the whole argument-buffer range; with only [0] the driver set up s0 alone (every
        # handle but 0, and every handle when the function has a sampler of its own, sampled nothing)
        c = self.cfg
        for name, sbase in (('p19-owntex.igil', 0), ('p19-vowntex.igil', 0), ('p19-ownboth.igil', 1)):
            src = (FIX / name).read_text()
            self.assertEqual(self.own_sampler_num(src), '0', name)
            self.assertRegex(src, r'SAMPLE\w* [^;]*, t0, s0\[r\d+\.x\]', name)
            changed, out, _ = self.fixture(name)
            self.assertTrue(changed, name)
            self.assertEqual(self.samplers(out)[sbase:], [(sbase + k, c['SAMP_SLOT'] + k) for k in range(c['SAMP_COUNT'])], name)
            self.assertEqual(self.own_sampler_num(out), ', '.join(str(k) for k in range(sbase + c['SAMP_COUNT'])), name)
            self.assertRegex(out, r'IADD (r\d+)\.x, r\d+\.x, %d;\n\tSAMPLE\w* [^;]*, t0, s0\[\1\.x\]' % sbase, name)
            self.assertEqual(self.sampler_nums(out).count('4294967295'), 0, name)   # no texture range: no buffers or textures
        _, out, _ = self.fixture('p19-ownboth.igil')
        self.assertRegex(out, r'SAMPLE r\d+, r\d+\(0, 0, 0\), t0, s0, 2D;')   # the function's own sample is untouched

    def test_kernel_own_texture_sampler_num_unchanged(self):
        # kernels: the function's own texture keeps the IGIL target's SAMPLER_NUM (k13-c7-kept: own t0 + s0, and an
        # argument-buffer texture with an argument-buffer sampler)
        changed, out, _ = self.fixture('k13-c7-kept.igil')
        self.assertTrue(changed)
        self.assertEqual(self.own_sampler_num(out), '0')

    def test_kernel_sampler_num_unchanged(self):
        # kernels sample through the declared range without it (probe12): their texture range names no sampler
        changed, out, _ = self.fixture('ks.igil')
        self.assertTrue(changed)
        self.assertEqual(set(self.sampler_nums(out)), {'4294967295'})

    def test_dropped_sample_documented(self):
        # c6/c3 compiled WITHOUT the wrapper: IGILTextureTypeEncode drops the argument-buffer sample
        for name in ('k13-c6.igil', 'k13-c3.igil'):
            self.assertNotRegex((FIX / name).read_text(), r'SAMPLE_L .*s0\[', name)
        self.assertRegex((FIX / 'k13-c8.igil').read_text(), r'SAMPLE_L .*s0\[')

    def test_constant_pointer_raw_load(self):
        # diag#0016 (2026-11-14): constant pointers read with `LD_RAW rD, rA.x, C-1` (scalars, byte/short/half after an
        # `AND rA, rB, -4`, dynamic scalar indexing, vertex programs) were left on C-1 and the backend refused the
        # program (CompilerError 2). wgsl-uniform-c1: WebKit's MSL for a WGSL uniform {vec4f, f32} read as a vec4
        # (`C-1[..]`) and a float at byte 16 (`LD_RAW .., C-1`), captured in Safari's GPU process (bench 0540);
        # c1-*: the 3802 front end's IGIL for this tool's survey shaders (MSL in the commit message's list).
        for name, loads in (('wgsl-uniform-c1.igil', ['r14']), ('c1-byte.igil', ['r9', 'r18']),
                            ('c1-dynfloat.igil', ['r6', 'r14'])):
            src = (FIX / name).read_text()
            self.assertRegex(src, r'LD_RAW r\d+, r\d+\.x, C-1;', name)
            changed, out, info = self.fixture(name)
            self.assertTrue(changed, name)
            self.assertNotIn('C-1', out, name)
            self.assertIn('unresolved 0', info, name)
            for r in loads:   # pixel programs: the handle in .y of the argument-buffer load selects the UAV
                self.assertRegex(out, r'IADD (r\d+)\.x, r\d+\.y, %d;\n\tLD_RAW %s, r\d+\.x, u\[\1\.x\];'
                                 % (-self.cfg['BUF_BTI'], r), name)
        # with a value loaded through the pointer in the address arithmetic, the argument-buffer pointer (r4) wins
        _, out, _ = self.fixture('c1-dynfloat.igil')
        self.assertEqual(set(re.findall(r'IADD r\d+\.x, (r\d+)\.y, -?\d+;', out)), {'r4'})

    def test_constant_pointer_through_inline_buffer(self):
        # diag#0019 (RealityKit lit materials black): in a program with program-scope constants the 3802 front end
        # reads a `constant` pointer loaded from a plain buffer through its inline constant buffer (C0) instead of
        # C-1, so fsRealityPbr read its instance and material tables from its own literals. c0-inline-ptr: the IGIL
        # of fixtures/c0-inline-ptr.metal (same shape: pointers at bytes 0 and 40 of buffer 21).
        src = (FIX / 'c0-inline-ptr.igil').read_text()
        for form in ('LD_RAW r15, r14.x, C0;', 'MOV r23, C0[r22.x];', 'MOV r31, C0[r30.x];'):
            self.assertIn(form, src)
        changed, out, info = self.fixture('c0-inline-ptr.igil')
        self.assertTrue(changed)
        self.assertIn('unresolved 0', info)
        bti = -self.cfg['BUF_BTI']
        self.assertRegex(out, r'IADD (r\d+)\.x, r10\.y, %d;\n\tLD_RAW r15, r14\.x, u\[\1\.x\];' % bti)
        for addr, dst in (('r21', 'r23'), ('r29', 'r31')):   # 16-byte reads: aligned quad from the pointer's UAV
            self.assertRegex(out, r'AND (r\d+)\.x, %s\.x, -16;\n\tIADD (r\d+)\.x, r16\.y, %d;\n'
                                  r'\tLD_RAW (r\d+), \1\.x, u\[\2\.x\];\n\tMOV %s, \3;' % (addr, bti, dst))
        # reads of the program's own constants (global base r0), also with an index loaded from a buffer, stay on C0
        self.assertIn('LD_RAW r27, r26.x, C0;', out)
        self.assertIn('LD_RAW r40, r39.x, C0;', out)
        self.assertEqual(len(re.findall(r', C0[;\[]', out)), 2)

    def test_constant_pointer_raw_load_vertex(self):
        # vertex programs ignore a dynamic surface index: one compare per buffer slot
        changed, out, info = self.fixture('c1-vertex.igil')
        self.assertTrue(changed)
        self.assertNotIn('C-1', out)
        self.assertIn('unresolved 0', info)
        self.assertEqual(len(re.findall(r'IF_ICMP\.eq r\d+\.x, \d+;\n\tLD_RAW r39, r38\.x, u\d+;', out)), self.cfg['BUF_COUNT'])

    def test_plain_program_unchanged(self):
        plain = ('\tPROGRAM\n\tSHADER k\n\n\tVERSION_3_0\n\n\tDCL_UAVRAW u0, TRUE =\n\t{\n\t  KERNEL_ARGUMENT, 0,\n'
                 '\t  LOCATION_INDEX, 0, 0,\n\t  EMULATION_ARGUMENT, FALSE,\n\t  STRIDE, 16, 16\n\t};\n\n'
                 '\tDCL_TEMPS r0..r3;\n\tADDRESS_OF r0, u0;\n\tLD_RAW_PTR r1, r0, u0;\n\tSTORE_RAW_PTR u0, r0, r1;\n\tRET;\n\n\tEND\n')
        changed, out, _ = self.rewrite(plain)
        self.assertFalse(changed)
        self.assertEqual(out, plain)


if __name__ == '__main__':
    unittest.main()
