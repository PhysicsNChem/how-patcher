package ci_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	coreplist "github.com/lythka/hao/core/plist"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/plan/assemble"
)

func buildGoHelper(t *testing.T, pkgRel, outBin string) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", outBin, pkgRel)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-mod=readonly")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper %s: %v\n%s", pkgRel, err, out)
	}
	return outBin
}

type fixtureTarFile struct {
	name string
	dir  bool
	mode int64
	uid  int
	gid  int
	data []byte
}

func writeFixtureTar(t *testing.T, dst string, entries []fixtureTarFile) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	ts := time.Date(2026, 11, 11, 16, 0, 0, 0, time.UTC)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.dir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: tar.TypeReg,
			Mode:     mode,
			Uid:      e.uid,
			Gid:      e.gid,
			Size:     int64(len(e.data)),
			ModTime:  ts,
			Format:   tar.FormatPAX,
		}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !e.dir && len(e.data) > 0 {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

func readTarEntries(t *testing.T, src string) map[string][]byte {
	t.Helper()
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string][]byte{}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			out[hdr.Name] = b
		}
	}
	return out
}

func makeMetalOldPair(hdrByte byte, keys [][32]byte, payloads [][]byte) (listBytes, dataBytes []byte) {
	var hdr [32]byte
	for i := range hdr {
		hdr[i] = hdrByte
	}
	var blob bytes.Buffer
	type rec struct {
		size uint64
		off  uint64
		key  [32]byte
	}
	var recs []rec
	for i, p := range payloads {
		cur := blob.Len()
		aligned := (cur + 63) &^ 63
		if aligned > cur {
			blob.Write(make([]byte, aligned-cur))
		}
		off := uint64(blob.Len())
		sum := sha256.Sum256(p)
		blob.Write(sum[:])
		blob.Write(p)
		recs = append(recs, rec{size: uint64(32 + len(p)), off: off, key: keys[i]})
	}
	if rem := blob.Len() % 4096; rem != 0 {
		blob.Write(make([]byte, 4096-rem))
	}
	list := make([]byte, 44+len(recs)*56)
	binary.LittleEndian.PutUint32(list[0:4], 0x18273645)
	copy(list[4:36], hdr[:])
	binary.LittleEndian.PutUint64(list[36:44], uint64(len(recs)))
	for i, r := range recs {
		o := 44 + i*56
		binary.LittleEndian.PutUint64(list[o:o+8], r.size)
		binary.LittleEndian.PutUint64(list[o+8:o+16], r.off)
		copy(list[o+16:o+48], r.key[:])
		binary.LittleEndian.PutUint64(list[o+48:o+56], 0)
	}
	return list, blob.Bytes()
}

// TestHelperConformance_ShaderCacheWorker builds the real Go shader-cache-worker
// helper, verifies every contract case via conformance.Check, runs both harvest
// and merge (with cross-account sharing) behind B2 OpHelperShaderCache, and
// verifies real macOS MetalOld 0x18273645 binary outputs + poisoned invariance.
func TestHelperConformance_ShaderCacheWorker(t *testing.T) {
	tmp := t.TempDir()
	workerBin := buildGoHelper(t, "./producers/helpers/shader-cache-worker", filepath.Join(tmp, "shader-cache-worker"))
	workerSHA := workertest.SHA256(workerBin)

	kSys := sha256.Sum256([]byte("sys-func-key"))
	kUsr := sha256.Sum256([]byte("usr-func-key"))
	sysList, sysData := makeMetalOldPair(0x1a, [][32]byte{kSys}, [][]byte{[]byte("\x01\x00\x00\x00\x02\x00\x00\x00gen7-sys-frag")})
	usrList, usrData := makeMetalOldPair(0x1a, [][32]byte{kUsr}, [][]byte{[]byte("\x01\x00\x00\x00\x00\x00\x00\x00gen7-usr-vert")})

	sysCache := "private/var/folders/zz/sys000/C"
	usrCache := "private/var/folders/ab/usr501/C"
	harvestTar := filepath.Join(tmp, "harvest.tar")
	writeFixtureTar(t, harvestTar, []fixtureTarFile{
		{name: "diag/cache-dirs.tsv", data: []byte("248\t" + sysCache + "\n501\t" + usrCache + "\n")},
		{name: "diag/folders.txt", data: []byte(
			"755 0 0 - private/var/folders/zz\n" +
				"755 248 248 - private/var/folders/zz/sys000\n" +
				"700 248 248 - " + sysCache + "\n" +
				"700 248 248 - " + sysCache + "/com.apple.iconservicesagent\n",
		)},
		{name: "diag/system.txt", data: []byte("ProductVersion:\t27.0\nBuildVersion:\t26B131\n")},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metal", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metal/0_0", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metal/0_0/functions.list", uid: 248, gid: 248, data: sysList},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metal/0_0/functions.data", uid: 248, gid: 248, data: sysData},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metalfe", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metalfe/ABCD", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.iconservicesagent/com.apple.metalfe/ABCD/mod.pcm", uid: 248, gid: 248,
			data: []byte("PCH:/var/folders/zz/sys000/C/com.apple.iconservicesagent/com.apple.metalfe/ABCD")},
		{name: usrCache + "/com.apple.iconservicesagent/com.apple.metal/0_0/functions.list", uid: 501, gid: 20, data: usrList},
		{name: usrCache + "/com.apple.iconservicesagent/com.apple.metal/0_0/functions.data", uid: 501, gid: 20, data: usrData},
		{name: usrCache + "/com.apple.iconservicesagent/com.apple.metalfe/ABCD/skip.pcm", uid: 501, gid: 20, data: []byte("user-pcm-must-be-skipped")},
	})

	// 1. Full conformance check on real shader-cache-worker.
	subj := conformanceSubject{
		Path:    workerBin,
		Request: map[string]any{"operation": "harvest", "harvest": harvestTar},
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}
	if findings := checkWorkerConformance(context.Background(), subj, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("shader-cache-worker conformance finding: %s", f)
		}
	}

	// 2. Run harvest via production B2 dispatch under normal & poisoned env.
	var harvestOut string
	var baselineSHA string
	for _, poison := range []bool{false, true} {
		if poison {
			setPoisonEnv(t)
			setAllMtimes(t, tmp, poisonTime)
		}
		outDir := t.TempDir()
		var prodRes producer.Result
		_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			var rerr error
			_, prodRes, rerr = assemble.DispatchShaderCacheHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
				producer.ShaderCacheHelperRequest{Operation: "harvest", Harvest: harvestTar}, outDir)
			return rerr
		})
		if err != nil {
			t.Fatalf("OpHelperShaderCache harvest (poison=%v): %v", poison, err)
		}
		if len(prodRes.Artifacts) != 1 || prodRes.Artifacts[0].Identity.Producer != producer.OpHelperShaderCache ||
			prodRes.Artifacts[0].Identity.ProducerHash != artifact.Digest(workerSHA) {
			t.Fatalf("unexpected OpHelperShaderCache artifacts: %+v", prodRes.Artifacts)
		}
		if !poison {
			baselineSHA = string(prodRes.Artifacts[0].Digest)
			harvestOut = filepath.Join(outDir, "data.tar")
		} else if string(prodRes.Artifacts[0].Digest) != baselineSHA {
			t.Fatalf("shader-cache-worker output drifted under poisoned env")
		}
	}

	// Verify real MetalOld entries inside data.tar and user metalfe excluded.
	files := readTarEntries(t, harvestOut)
	if _, ok := files["Library/Application Support/PerUserSeed/metal/com.apple.iconservicesagent/com.apple.metal/0_0/functions.list"]; !ok {
		t.Fatalf("missing PerUserSeed MetalOld functions.list in data.tar")
	}
	for name := range files {
		if strings.Contains(name, "PerUserSeed") && strings.Contains(name, "metalfe") {
			t.Fatalf("user com.apple.metalfe leaked into data.tar: %s", name)
		}
	}
	gotList := files["Library/Application Support/PerUserSeed/metal/com.apple.iconservicesagent/com.apple.metal/0_0/functions.list"]
	if len(gotList) < 44 || binary.LittleEndian.Uint32(gotList[:4]) != 0x18273645 {
		t.Fatalf("invalid MetalOld magic in functions.list")
	}

	// 3. Run merge + share_accounts and verify both accounts share both keys.
	mergeOut := t.TempDir()
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchShaderCacheHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
			producer.ShaderCacheHelperRequest{Operation: "merge", Base: harvestOut, ShareAccounts: true}, mergeOut)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperShaderCache merge failed: %v", err)
	}
	mergedFiles := readTarEntries(t, filepath.Join(mergeOut, "data.tar"))
	sharedSysList := mergedFiles[sysCache+"/com.apple.iconservicesagent/com.apple.metal/0_0/functions.list"]
	if binary.LittleEndian.Uint64(sharedSysList[36:44]) != 2 {
		t.Fatalf("expected 2 shared records in system functions.list, got %d", binary.LittleEndian.Uint64(sharedSysList[36:44]))
	}

	// 4. Negative control: tampered worker SHA-256 must be rejected.
	if _, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchShaderCacheHelper(ctx, producer.Default(), rep, workerBin, strings.Repeat("0", 64),
			producer.ShaderCacheHelperRequest{Operation: "harvest", Harvest: harvestTar}, t.TempDir())
		return rerr
	}); err == nil {
		t.Fatal("accepted tampered shader-cache-worker SHA-256")
	}
}

// TestHelperConformance_IconCacheWorker builds the real Go icon-cache-worker
// helper, verifies conformance on both patch (synthesizing a real macOS 27
// 172-byte v11 store.index) and harvest modes, and runs behind B2 OpHelperIconCache.
func TestHelperConformance_IconCacheWorker(t *testing.T) {
	tmp := t.TempDir()
	workerBin := buildGoHelper(t, "./producers/helpers/icon-cache-worker", filepath.Join(tmp, "icon-cache-worker"))
	workerSHA := workertest.SHA256(workerBin)

	// 1. Patch mode: create a real macOS 27 172-byte v11 store.index and check conformance.
	patchReq := map[string]any{
		"operation":      "patch",
		"buckets":        64,
		"record_size":    172,
		"rehash_buckets": 128,
		"records": []map[string]any{
			{
				"icon_digest": "4265edfa-2040-0449-2a91-7d55e2571ba5",
				"min":         0.0,
				"w":           16.0,
				"h":           16.0,
				"scale":       1,
				"desc_digest": "d2eb4b7a-1417-3a4a-a4e0-a68c5ee018ec",
				"unit":        "6359f5a2-1a45-3702-9c89-26b783f34479",
			},
			{
				"icon_digest": "9f5f2b84-9b54-067d-2ea8-e6ef07def884",
				"min":         0.0,
				"w":           32.0,
				"h":           32.0,
				"scale":       2,
				"desc_digest": "d2eb4b7a-1417-3a4a-a4e0-a68c5ee018ec",
				"unit":        "43d8e63c-0cc7-3e37-8a01-129f8746bafe",
			},
		},
	}
	if findings := checkWorkerConformance(context.Background(), conformanceSubject{
		Path: workerBin, Request: patchReq, Grace: 2 * time.Second, Limit: 30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("icon-cache-worker (patch) conformance finding: %s", f)
		}
	}

	patchOut := t.TempDir()
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchIconCacheHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
			producer.IconCacheHelperRequest{
				Operation:     "patch",
				Buckets:       64,
				RecordSize:    172,
				RehashBuckets: 128,
				Records: []producer.IconIndexRecordSpec{
					{
						IconDigest: "4265edfa-2040-0449-2a91-7d55e2571ba5",
						W: 16, H: 16, Scale: 1,
						DescDigest: "d2eb4b7a-1417-3a4a-a4e0-a68c5ee018ec",
						Unit:       "6359f5a2-1a45-3702-9c89-26b783f34479",
					},
				},
			}, patchOut)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperIconCache patch failed: %v", err)
	}
	idxBytes, err := os.ReadFile(filepath.Join(patchOut, "store.index"))
	if err != nil {
		t.Fatal(err)
	}
	ver := binary.LittleEndian.Uint32(idxBytes[0:4])
	one := binary.LittleEndian.Uint32(idxBytes[4:8])
	cnt := binary.LittleEndian.Uint32(idxBytes[8:12])
	bkt := binary.LittleEndian.Uint32(idxBytes[12:16])
	heap := binary.LittleEndian.Uint32(idxBytes[16:20])
	if ver != 11 || one != 1 || cnt != 1 || bkt != 128 || heap != 172 {
		t.Fatalf("unexpected v11 store.index header: ver=%d one=%d cnt=%d bkt=%d heap=%d", ver, one, cnt, bkt, heap)
	}

	// 2. Harvest mode using the real v11 store.index we just generated.
	cacheInfo, err := coreplist.WritePlist(&coreplist.PlistDict{
		Keys:   []string{"ProductBuildVersion"},
		Values: []any{"26B131"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	sysCache := "private/var/folders/zz/sys000/C"
	usrCache := "private/var/folders/ab/usr501/C"
	harvestTar := filepath.Join(tmp, "icon-harvest.tar")
	writeFixtureTar(t, harvestTar, []fixtureTarFile{
		{name: "diag/cache-dirs.tsv", data: []byte("248\t" + sysCache + "\n501\t" + usrCache + "\n")},
		{name: "diag/folders.txt", data: []byte(
			"755 0 0 - private/var/folders/zz\n" +
				"755 248 248 - private/var/folders/zz/sys000\n" +
				"700 248 248 - " + sysCache + "\n",
		)},
		{name: "diag/system.txt", data: []byte("ProductVersion:\t27.0\nBuildVersion:\t26B131\n")},
		{name: "Library/Caches/com.apple.iconservices.store", dir: true},
		{name: "Library/Caches/com.apple.iconservices.store/6359F5A2-1A45-3702-9C89-26B783F34479.isdata", data: []byte("\x09\x00\x00\x00unitdata")},
		{name: sysCache + "/com.apple.iconservices", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.iconservices/store.index", uid: 248, gid: 248, data: idxBytes},
		{name: sysCache + "/com.apple.iconservices/__cache_info__", uid: 248, gid: 248, data: cacheInfo},
		{name: usrCache + "/com.apple.iconservices/store.index", uid: 501, gid: 20, data: idxBytes},
		{name: usrCache + "/com.apple.iconservices/__cache_info__", uid: 501, gid: 20, data: cacheInfo},
	})

	if findings := checkWorkerConformance(context.Background(), conformanceSubject{
		Path:    workerBin,
		Request: map[string]any{"operation": "harvest", "harvest": harvestTar},
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("icon-cache-worker (harvest) conformance finding: %s", f)
		}
	}

	var baselineSHA string
	for _, poison := range []bool{false, true} {
		if poison {
			setPoisonEnv(t)
			setAllMtimes(t, tmp, poisonTime)
		}
		outDir := t.TempDir()
		var prodRes producer.Result
		_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			var rerr error
			_, prodRes, rerr = assemble.DispatchIconCacheHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
				producer.IconCacheHelperRequest{Operation: "harvest", Harvest: harvestTar}, outDir)
			return rerr
		})
		if err != nil {
			t.Fatalf("OpHelperIconCache harvest (poison=%v): %v", poison, err)
		}
		if len(prodRes.Artifacts) != 3 {
			t.Fatalf("expected 3 icon cache artifacts, got %d", len(prodRes.Artifacts))
		}
		sum := canonicalDirDigest(t, outDir)
		if !poison {
			baselineSHA = sum
		} else if sum != baselineSHA {
			t.Fatalf("icon-cache-worker output drifted under poisoned env")
		}
	}

	// Negative control: tampered worker SHA-256 MUST be rejected before execution.
	if _, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchIconCacheHelper(ctx, producer.Default(), rep, workerBin, strings.Repeat("0", 64),
			producer.IconCacheHelperRequest{Operation: "harvest", Harvest: harvestTar}, t.TempDir())
		return rerr
	}); err == nil {
		t.Fatal("negative control FAILED: icon-cache-worker accepted tampered SHA-256")
	}
}

// TestHelperConformance_SeedsWorker builds the real Go seeds-worker helper and
// verifies conformance + B2 OpHelperSeeds dispatch for both real macOS
// font-registry (SQLite WAL fold + dir_table neutralization) and user-template
// (ditto cpio + container metadata plist + chrono.sql pruning + normalization).
func TestHelperConformance_SeedsWorker(t *testing.T) {
	if _, err := exec.LookPath("/usr/bin/sqlite3"); err != nil {
		t.Skip("/usr/bin/sqlite3 not available")
	}
	if _, err := exec.LookPath("/usr/bin/ditto"); err != nil {
		t.Skip("/usr/bin/ditto not available")
	}
	tmp := t.TempDir()
	workerBin := buildGoHelper(t, "./producers/helpers/seeds-worker", filepath.Join(tmp, "seeds-worker"))
	workerSHA := workertest.SHA256(workerBin)

	// 1. Build a real SQLite fontregistry.user fixture in WAL mode.
	makeFontDB := func(name, userFontPath string) []byte {
		dbPath := filepath.Join(tmp, name)
		sql := `
PRAGMA journal_mode=WAL;
CREATE TABLE version_table (major INT, minor INT);
INSERT INTO version_table VALUES (1, 0);
CREATE TABLE font_table (id INT);
INSERT INTO font_table VALUES (1);
CREATE TABLE dir_table (path_column TEXT, domain_column INT, bookmark_ref_column BLOB, flags_column INT);
INSERT INTO dir_table VALUES ('/System/Library/Fonts', 0, NULL, 1);
INSERT INTO dir_table VALUES ('` + userFontPath + `', 1, X'AABB', 7);
`
		if out, err := exec.Command("/usr/bin/sqlite3", dbPath, sql).CombinedOutput(); err != nil {
			t.Fatalf("sqlite3 makeFontDB: %v\n%s", err, out)
		}
		// Checkpoint once so the fixture DB file is self-contained.
		if out, err := exec.Command("/usr/bin/sqlite3", dbPath, "PRAGMA wal_checkpoint(TRUNCATE);").CombinedOutput(); err != nil {
			t.Fatalf("sqlite3 checkpoint: %v\n%s", err, out)
		}
		b, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	setupDB := makeFontDB("setup.db", "/var/empty/Library/Fonts")
	userDB := makeFontDB("user.db", "/home/harvestacct/Library/Fonts")

	sysCache := "private/var/folders/zz/sys248/C"
	usrCache := "private/var/folders/ab/usr501/C"
	fontHarvest := filepath.Join(tmp, "font-harvest.tar")
	writeFixtureTar(t, fontHarvest, []fixtureTarFile{
		{name: "diag/cache-dirs.tsv", data: []byte("248\t" + sysCache + "\n501\t" + usrCache + "\n")},
		{name: "diag/folders.txt", data: []byte(
			"755 0 0 - private/var/folders/zz\n" +
				"755 248 248 - private/var/folders/zz/sys248\n" +
				"700 248 248 - " + sysCache + "\n",
		)},
		{name: "diag/system.txt", data: []byte("ProductVersion:\t27.0\nBuildVersion:\t26B131\n")},
		{name: sysCache + "/com.apple.FontRegistry", dir: true, uid: 248, gid: 248},
		{name: sysCache + "/com.apple.FontRegistry/fontregistry.user", uid: 248, gid: 248, data: setupDB},
		{name: usrCache + "/com.apple.FontRegistry/fontregistry.user", uid: 501, gid: 20, data: userDB},
	})

	if findings := checkWorkerConformance(context.Background(), conformanceSubject{
		Path:    workerBin,
		Request: map[string]any{"operation": "font-registry", "harvest": fontHarvest},
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("seeds-worker (font-registry) conformance finding: %s", f)
		}
	}

	fontOut := t.TempDir()
	_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
			producer.SeedsHelperRequest{Operation: "font-registry", Harvest: fontHarvest}, fontOut)
		return rerr
	})
	if err != nil {
		t.Fatalf("OpHelperSeeds font-registry failed: %v", err)
	}
	userSeedBytes, err := os.ReadFile(filepath.Join(fontOut, "user", "fontregistry.user"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(userSeedBytes, []byte("harvestacct")) {
		t.Fatal("user/fontregistry.user still contains harvest home path")
	}
	qOut, err := exec.Command("/usr/bin/sqlite3", filepath.Join(fontOut, "user", "fontregistry.user"),
		"SELECT path_column FROM dir_table WHERE domain_column = 1;").CombinedOutput()
	if err != nil || strings.TrimSpace(string(qOut)) != "/var/empty/Library/Fonts" {
		t.Fatalf("unexpected neutralized user font path: %q (%v)", string(qOut), err)
	}

	// 2. Build a real ditto -c User Template harvest cpio fixture.
	tplSrc := filepath.Join(tmp, "tpl-src")
	nlLib := filepath.Join(tplSrc, "Library/User Template/Non_localized/Library")
	cDir := filepath.Join(nlLib, "Containers/com.apple.chronod")
	gDir := filepath.Join(nlLib, "Group Containers/group.com.apple.chronod/chronod")
	pDir := filepath.Join(nlLib, "Preferences")
	for _, d := range []string{filepath.Join(tplSrc, "diag"), cDir, gDir, pDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tplSrc, "diag/account.txt"), []byte("user\tharvestacct\nhome\t/home/harvestacct\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplSrc, "diag/system.txt"), []byte("BuildVersion:\t26B131\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	metaBytes, err := coreplist.WritePlist(&coreplist.PlistDict{
		Keys: []string{"MCMMetadataSchemaVersion", "MCMMetadataInfo"},
		Values: []any{
			int64(2),
			&coreplist.PlistDict{
				Keys:   []string{"SandboxProfileData", "SandboxProfileDataValidationInfo"},
				Values: []any{[]byte("/home/harvestacct/sandbox"), []byte("val")},
			},
		},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cDir, ".com.apple.containermanagerd.metadata.plist"), metaBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/home/harvestacct/Documents", filepath.Join(cDir, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	chronoPath := filepath.Join(gDir, "chrono.sql")
	chronoSQL := `
CREATE TABLE ExtensionMetadata (bundleIdentifier TEXT, ingestedByVersion TEXT);
INSERT INTO ExtensionMetadata VALUES ('x::com.apple.Weather', '26B131');
INSERT INTO ExtensionMetadata VALUES ('x::com.apple.PeopleViewService.widget', '26B131');
CREATE TABLE Descriptors (bundleIdentifier TEXT);
INSERT INTO Descriptors VALUES ('x::com.apple.Weather');
CREATE TABLE SessionCache (k TEXT);
INSERT INTO SessionCache VALUES ('drop-me');
`
	if out, err := exec.Command("/usr/bin/sqlite3", chronoPath, chronoSQL).CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 chrono: %v\n%s", err, out)
	}
	chronodBytes, err := coreplist.WritePlist(&coreplist.PlistDict{
		Keys:   []string{"migrationState", "lastKnownTimes"},
		Values: []any{int64(1), "drop"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "com.apple.chronod.plist"), chronodBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tplHarvest := filepath.Join(tmp, "template-harvest.cpio")
	if out, err := exec.Command("/usr/bin/ditto", "-c", tplSrc, tplHarvest).CombinedOutput(); err != nil {
		t.Fatalf("ditto -c fixture: %v\n%s", err, out)
	}

	if findings := checkWorkerConformance(context.Background(), conformanceSubject{
		Path:    workerBin,
		Request: map[string]any{"operation": "user-template", "harvest": tplHarvest},
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("seeds-worker (user-template) conformance finding: %s", f)
		}
	}

	var tplSHA string
	for _, poison := range []bool{false, true} {
		if poison {
			setPoisonEnv(t)
			_ = os.Chtimes(tplHarvest, poisonTime, poisonTime)
		}
		tplOut := t.TempDir()
		_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			_, _, rerr := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
				producer.SeedsHelperRequest{Operation: "user-template", Harvest: tplHarvest}, tplOut)
			return rerr
		})
		if err != nil {
			t.Fatalf("OpHelperSeeds user-template (poison=%v): %v", poison, err)
		}
		cpioRaw, err := os.ReadFile(filepath.Join(tplOut, "user-template.cpio"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(cpioRaw, []byte("070707")) {
			t.Fatal("user-template.cpio is not an odc 070707 cpio archive")
		}
		if bytes.Contains(cpioRaw, []byte("harvestacct")) || bytes.Contains(cpioRaw, []byte("PeopleViewService")) {
			t.Fatal("user-template.cpio still contains harvest account or PeopleViewService data")
		}
		sum := sha256.Sum256(cpioRaw)
		got := hex.EncodeToString(sum[:])
		if !poison {
			tplSHA = got
		} else if got != tplSHA {
			t.Fatalf("seeds-worker user-template drifted under poisoned env")
		}
	}

	// 3. LaunchServices mode: build a synthetic harvest with clean user + SystemDataOnly csstores,
	// verify conformance + B2 OpHelperSeeds dispatch + contamination rejection.
	lsTar := filepath.Join(tmp, "ls-harvest.tar")
	userStoreBytes := []byte("LSCSSTORE-CLEAN-USER-PAYLOAD")
	sysStoreBytes := []byte("LSCSSTORE-CLEAN-SYSTEMDATAONLY-PAYLOAD")
	lsUserCache := "private/var/folders/ab/usr501/C"
	lsUserDir0 := "private/var/folders/ab/usr501/0/com.apple.LaunchServices.dv"
	writeFixtureTar(t, lsTar, []fixtureTarFile{
		{name: "diag/cache-dirs.tsv", data: []byte("248\t" + sysCache + "\n501\t" + lsUserCache + "\n")},
		{name: "diag/folders.txt", data: []byte("755 0 0 - private/var/folders/ab\n700 501 20 - " + lsUserCache + "\n")},
		{name: "diag/system.txt", data: []byte("ProductVersion:\t27.0\nBuildVersion:\t26B131\n")},
		{name: "diag/accounts.txt", data: []byte("harvestacct\n")},
		{name: lsUserDir0 + "/com.apple.LaunchServices-448-v2.csstore", data: userStoreBytes, mode: 0o644, uid: 501},
		{name: lsUserDir0 + "/SystemDataOnly-com.apple.LaunchServices-448-v2.csstore", data: sysStoreBytes, mode: 0o644, uid: 501},
	})
	if findings := checkWorkerConformance(context.Background(), conformanceSubject{
		Path:    workerBin,
		Request: map[string]any{"operation": "launchservices", "harvest": lsTar, "uid": 501},
		Grace:   2 * time.Second,
		Limit:   30 * time.Second,
	}, t.TempDir()); len(findings) > 0 {
		for _, f := range findings {
			t.Errorf("seeds-worker (launchservices) conformance finding: %s", f)
		}
	}
	lsOut := t.TempDir()
	if _, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
			producer.SeedsHelperRequest{Operation: "launchservices", Harvest: lsTar, UID: 501}, lsOut)
		return rerr
	}); err != nil {
		t.Fatalf("OpHelperSeeds launchservices: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(lsOut, "ls", "com.apple.LaunchServices-448-v2.csstore")); err != nil || !bytes.Equal(got, userStoreBytes) {
		t.Fatalf("launchservices user csstore mismatch: %q %v", got, err)
	}
	// Negative control: contaminated LaunchServices store carrying forbidden needle MUST be rejected.
	lsBadTar := filepath.Join(tmp, "ls-bad-harvest.tar")
	writeFixtureTar(t, lsBadTar, []fixtureTarFile{
		{name: "diag/cache-dirs.tsv", data: []byte("501\t" + lsUserCache + "\n")},
		{name: "diag/folders.txt", data: []byte("755 0 0 - private/var/folders/ab\n700 501 20 - " + lsUserCache + "\n")},
		{name: "diag/system.txt", data: []byte("ProductVersion:\t27.0\nBuildVersion:\t26B131\n")},
		{name: lsUserDir0 + "/com.apple.LaunchServices-448-v2.csstore", data: []byte("BAD-/Users/harvestacct-LEAK"), mode: 0o644, uid: 501},
	})
	if _, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, workerBin, workerSHA,
			producer.SeedsHelperRequest{Operation: "launchservices", Harvest: lsBadTar, UID: 501, Forbid: []string{"harvestacct"}}, t.TempDir())
		return rerr
	}); err == nil {
		t.Fatal("negative control FAILED: seeds-worker accepted contaminated LaunchServices store")
	}

	// Negative control: tampered worker SHA-256 MUST be rejected before execution.
	if _, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, _, rerr := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, workerBin, strings.Repeat("0", 64),
			producer.SeedsHelperRequest{Operation: "user-template", Harvest: tplHarvest}, t.TempDir())
		return rerr
	}); err == nil {
		t.Fatal("negative control FAILED: seeds-worker accepted tampered SHA-256")
	}
}
