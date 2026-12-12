package kcbuilder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/inputs/apple27"
	"github.com/lythka/hao/producers/inputs/dsc"
)

func put(t *testing.T, name, text string) string {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(text), 0o644)); err != nil {
		t.Fatal(err)
	}
	return name
}

func sumOf(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

const (
	cacheBytes = "a shared cache, for the test"
	signedCut  = "cut, signed"
	rowPath    = "store/rows/kc/libKernelCollectionBuilder.dylib"
)

func newConfig(t *testing.T, sum string) (Config, artifact.RowHandle) {
	t.Helper()
	top := t.TempDir()
	at := func(p string) string { return filepath.Join(top, p) }
	put(t, at("release/release-classes.json"), "{}")
	put(t, at("release/assemblies/a.json"), `{"golden_build": "27G", "donor_build": "26T"}`)
	put(t, at("release/inputs/golden/27G/none"), "- none\n")
	put(t, at("release/inputs/common/none"), "- none\n")
	put(t, at("release/inputs/26T/"+Row), sum+" "+rowPath+"\n")
	put(t, at(verified), `{"images": {"`+sumOf(signedCut)+`": {"verification": {"errors": [], "decoding_artifacts": [], "fixups": 3, "rip_operands": 9}}}}`)
	store, err := artifact.OpenPinStore(top, "a")
	if err != nil {
		t.Fatal(err)
	}
	row, _ := store.Find(Row)
	return Config{Top: top, Store: store, Cache: put(t, at("store/cache/dyld_shared_cache_x86_64h"), cacheBytes), CachePin: apple27.Pin{SHA256: sumOf(cacheBytes)},
		Commit: "c0",
		cut: func(_ context.Context, dir string) ([]byte, *dsc.Report, error) {
			if dir != at("store/cache") {
				return nil, nil, fmt.Errorf("asked for the cache in %s", dir)
			}
			s := &dsc.Stats{}
			return []byte("cut"), &dsc.Report{Image: library, InstallName: library, Stats: s, Cache: dsc.CacheInfo{Directory: dir, Arch: arch}}, nil
		},
		sign: func(_ context.Context, file string) error {
			if filepath.Base(file) != "libKernelCollectionBuilder.dylib" {
				return fmt.Errorf("signed as %s", file)
			}
			return os.WriteFile(file, []byte(signedCut), 0o755)
		},
		check: func(context.Context, string, *dsc.Report) (*dsc.Checked, error) {
			return nil, errors.New("a library that was not checked before")
		}}, row
}

func TestStagedAndRecorded(t *testing.T) {
	c, row := newConfig(t, sumOf(signedCut))
	out := t.TempDir()
	old := syscall.Umask(0o077)
	end, err := runStage(t, c, row, out, nil)
	syscall.Umask(old)
	if err != nil || end.State != work.Done {
		t.Fatalf("%v %v", end.State, errors.Unwrap(err))
	}
	for name, mode := range map[string]os.FileMode{"libKernelCollectionBuilder.dylib": 0o755, "extraction.json": 0o644, "build.json": 0o644} {
		if st, err := os.Stat(filepath.Join(out, name)); err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", name, st, err)
		}
	}
	var record struct {
		Commit       string
		Inputs       map[string]struct{ Path, SHA256 string }
		Files        map[string]string
		Verification map[string]int
	}
	b, err := os.ReadFile(filepath.Join(out, "build.json"))
	if err == nil {
		err = json.Unmarshal(b, &record)
	}
	extraction, _ := os.ReadFile(filepath.Join(out, "extraction.json"))
	if in := record.Inputs["tahoe_os_cache_x86_64h"]; err != nil || record.Commit != "c0" || in.Path != "store/cache/dyld_shared_cache_x86_64h" || in.SHA256 != sumOf(cacheBytes) ||
		record.Files["libKernelCollectionBuilder.dylib"] != sumOf(signedCut) || record.Files["extraction.json"] != sumOf(string(extraction)) || record.Verification["rip_operands"] != 9 {
		t.Errorf("the record: %v %s", err, b)
	}
	if !strings.Contains(string(extraction), `"directory": "store/cache"`) || strings.Contains(string(extraction), c.Top) {
		t.Errorf("the cut's record names this Mac's folders: %s", extraction)
	}
}

func TestWhatIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *Config)
		says   string
	}{
		"another cache": {func(_ *testing.T, c *Config) { c.CachePin.SHA256 = strings.Repeat("1", 64) }, "not the file this release names"},
		"no cache":      {func(_ *testing.T, c *Config) { c.Cache = "/nowhere" }, "could not be opened"},
		"a cache that cannot be read": {func(_ *testing.T, c *Config) {
			c.cut = func(context.Context, string) ([]byte, *dsc.Report, error) {
				return nil, nil, errors.New("slide info v3")
			}
		}, "slide info v3"},
		"a library the cut refuses": {func(_ *testing.T, c *Config) {
			c.cut = func(context.Context, string) ([]byte, *dsc.Report, error) {
				return nil, nil, &dsc.Unsupported{Problems: "load commands need 2104 bytes, the header has 2016"}
			}
		}, "not built the way hao knows"},
		"a signer that fails": {func(_ *testing.T, c *Config) {
			c.sign = func(context.Context, string) error { return errors.New("codesign: no") }
		}, "codesign: no"},
		"other bytes than the row's": {func(_ *testing.T, c *Config) {
			c.sign = func(context.Context, string) error { return nil }
		}, "a checksum is different"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, row := newConfig(t, sumOf(signedCut))
			tc.change(t, &cfg)
			end, err := runStage(t, cfg, row, t.TempDir(), nil)
			var s *work.Stop
			if end.State != work.Failed || !errors.As(err, &s) || !strings.Contains(s.Error()+fmt.Sprint(s.Err), tc.says) {
				t.Errorf("%v %v (%v)", end.State, err, errors.Unwrap(err))
			}
		})
	}
}

func TestBytesThatWereNeverChecked(t *testing.T) {
	c, row := newConfig(t, sumOf("cut"))
	c.sign = func(context.Context, string) error { return nil }
	if end, err := runStage(t, c, row, t.TempDir(), nil); end.State != work.Failed || !strings.Contains(fmt.Sprint(err), "not checked before") {
		t.Errorf("no check: %v %v", end.State, err)
	}
	c.check = func(context.Context, string, *dsc.Report) (*dsc.Checked, error) {
		return &dsc.Checked{Errors: []string{"instruction Ivy Bridge lacks: tzcnt"}}, nil
	}
	end, err := runStage(t, c, row, t.TempDir(), nil)
	var s *work.Stop
	if end.State != work.Failed || !errors.As(err, &s) || !strings.Contains(fmt.Sprint(s.Err), "Ivy Bridge") {
		t.Errorf("faults: %v %v", end.State, err)
	}
	c.check = func(context.Context, string, *dsc.Report) (*dsc.Checked, error) {
		return &dsc.Checked{RIPOperands: 5}, nil
	}
	if end, err := runStage(t, c, row, t.TempDir(), nil); err != nil || end.State != work.Done {
		t.Errorf("checked and right: %v %v", end.State, err)
	}
}

func TestStopped(t *testing.T) {
	for _, in := range []string{"the cut", "the signer"} {
		c, row := newConfig(t, sumOf(signedCut))
		if in == "the cut" {
			c.cut = func(ctx context.Context, _ string) ([]byte, *dsc.Report, error) {
				<-ctx.Done()
				return nil, nil, ctx.Err()
			}
		} else {
			c.sign = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
		}
		end, err := runStage(t, c, row, t.TempDir(), func(e work.Event, stop func()) {
			if p, ok := e.(work.Progress); ok && p.Phase == "cutting" {
				stop()
			}
		})
		if end.State != work.Stopped || !errors.Is(err, work.ErrStopped) {
			t.Errorf("stopped in %s: %v %v", in, end.State, err)
		}
	}
}
