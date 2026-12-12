package cacherebuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/core/worker/workertest"
)

func TestNativePhasesAndStops(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range NativePhases {
		first := []rune(p.Doing)[0]
		if !unicode.IsLower(first) || strings.HasSuffix(p.Doing, ".") || len(p.Doing) > 48 || seen[p.Doing] || !strings.Contains(strings.Fields(p.Doing)[0], "ing") {
			t.Errorf("%s: %q", p.ID, p.Doing)
		}
		seen[p.Doing] = true
		for _, term := range []string{"emit", "bootstrap", "patch", "serializ", "sidecar", "producer", "toolchain", "metadata", "finaliz", "conformance",
			"audit", "views", "loader", "family", "Apple", "macOS", "dyld", "objc"} {
			if strings.Contains(strings.ToLower(p.Doing), strings.ToLower(term)) {
				t.Errorf("%s: %q has the term %q", p.ID, p.Doing, term)
			}
		}
	}
	// Verify NativePhases matches the phase table declared in src/workers/cache-rebuild/rebuild/rebuild.cpp.
	if top, err := workertest.Top(); err == nil {
		src, err := os.ReadFile(filepath.Join(top, "cryptex/rebuild/native/rebuild/rebuild.cpp"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		for _, p := range NativePhases {
			want := `{"` + p.ID + `", "` + p.Unit + `",`
			if !strings.Contains(text, want) {
				t.Errorf("rebuild.cpp missing phase declaration %s", want)
			}
		}
	}
	for code, facts := range map[string]map[string]string{
		"input-differs":    {"reason": "swift-catalog-differs", "detail": "/inputs/swift-catalog.bin"},
		"generator-failed": {"detail": "/scratch/batch-0.log"},
		"worker-failed":    {"worker": "cache-rebuild"},
		"result-differs":   {"file": "dyld_shared_cache_x86_64.07"},
	} {
		s := NativeStops[code](facts)
		if s.What == "" || s.Why == "" || s.Left == "" || len(s.Do) == 0 || strings.HasSuffix(s.Why, ": ") {
			t.Errorf("%s: %+v", code, s)
		}
	}
}

func TestNativeWorkerRunsAndVerifiesPins(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-cache-rebuild")
	body := []byte("fake cache bytes\n")
	bodySum := work.SHA256(body)
	script := `#!/bin/sh
set -eu
read -r req
out=$(printf '%s' "$req" | sed -n 's/.*"out":"\([^"]*\)".*/\1/p')
printf '{"hao":1,"worker":"cache-rebuild","build":"test"}\n' >&3
printf '{"plan":[{"id":"read-cache","unit":"bytes","weight":1},{"id":"verify","unit":"bytes","weight":1}]}\n' >&3
printf '{"at":"read-cache","done":0,"total":17}\n' >&3
printf 'fake cache bytes\n' > "$out/dyld_shared_cache_x86_64"
printf '{"at":"read-cache","done":17}\n' >&3
printf '{"at":"verify","done":17,"total":17}\n' >&3
printf '{"result":{"files":[{"path":"dyld_shared_cache_x86_64","size":17,"sha256":"` + bodySum + `"}],"counts":{}}}\n' >&3
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w := Native(fake, workertest.SHA256(fake), map[string]string{"dyld_shared_cache_x86_64": bodySum})
	out := filepath.Join(dir, "family")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	req := NativeRequest{
		Operation:              "rebuild",
		OS:                     "/views/os",
		System:                 "/views/system",
		Selection:              "/selection.json",
		Build:                  "26B131",
		Generator:              "/bin/gen",
		GeneratorSHA256:        strings.Repeat("a", 64),
		ObjCWriter:             "/bin/objc",
		SwiftConformanceWriter: "/bin/conf",
		Threads:                2,
	}
	var res *worker.Result
	ran, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) (err error) {
		res, err = w.Run(ctx, rep, req, out)
		return err
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(ran.Log, "\n"))
	}
	if len(res.Files) != 1 || res.Files[0].SHA256 != bodySum {
		t.Fatalf("unexpected result files: %+v", res.Files)
	}
	// Wrong release pin must stop with result-differs.
	bad := Native(fake, workertest.SHA256(fake), map[string]string{"dyld_shared_cache_x86_64": strings.Repeat("0", 64)})
	out2 := filepath.Join(dir, "family2")
	if err := os.Mkdir(out2, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
		_, err := bad.Run(ctx, rep, req, out2)
		return err
	})
	var stop *work.Stop
	if !errors.As(err, &stop) || stop.What != "the rebuilt library cache is not the one this release expects" {
		t.Fatalf("expected result-differs stop, got %#v", err)
	}
}
