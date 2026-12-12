package metal27

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/producers/inputs/dsc"
)

const report_ = report

func fixture(t *testing.T, uuid string, change func(cut, report *string)) (top string, cutFn func(context.Context, string, string) (string, []byte, *dsc.Report, error)) {
	t.Helper()
	top = t.TempDir()
	fat, err := os.ReadFile("../../edit/codesig/testdata/corpus/macho/fat-x86_64-arm64e")
	if err != nil {
		t.Fatal(err)
	}
	data, r := codesig.Slices(fat)[0].Data, &dsc.Report{Image: "/Metal", Cache: dsc.CacheInfo{Directory: "/Volumes/x", UUID: uuid}}
	text, _ := (&dsc.Report{Image: "/Metal", Cache: dsc.CacheInfo{Directory: "cache", UUID: uuid}}).JSON(2)
	cutSum, reportSum := work.SHA256(data), work.SHA256(text)
	if change != nil {
		change(&cutSum, &reportSum)
	}
	b, _ := json.Marshal(map[string]any{"x86_64_cache": map[string]string{"uuid": "aa"},
		"metal27": map[string]any{"image": "/Metal", "cut_sha256": cutSum, "installed": map[string]string{report_: reportSum, metal: "0"}}})
	pinPath := filepath.Join(top, pins)
	if err := errors.Join(os.MkdirAll(filepath.Dir(pinPath), 0o755), os.WriteFile(pinPath, b, 0o644)); err != nil {
		t.Fatal(err)
	}
	return top, func(context.Context, string, string) (string, []byte, *dsc.Report, error) {
		if uuid != "aa" {
			return uuid, nil, nil, errors.New("Metal is not in this cache")
		}
		return uuid, data, r, nil
	}
}

func TestRefused(t *testing.T) {
	type c = struct {
		uuid   string
		change func(cut, report *string)
	}
	for want, x := range map[string]c{
		"its shared cache is not the one":          {"bb", nil},
		"the checksum of the cut is different":     {"aa", func(cut, _ *string) { *cut = "x" }},
		"the checksum of Metal27.report.json":      {"aa", func(_, report *string) { *report = "x" }},
		"no room for a 56-byte command: the comma": {"aa", nil},
	} {
		top, cutFn := fixture(t, x.uuid, x.change)
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		_, err = workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			return stageFromRosettaWith(ctx, rep, top, root, cutFn, stage)
		})
		root.Close()
		var s *work.Stop
		if !errors.As(err, &s) || !strings.Contains(s.Error()+": "+fmt.Sprint(s.Err), want) {
			t.Errorf("want %q, got %v", want, err)
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Errorf("%s: staged partial output: %v", want, entries)
		}
	}
}
