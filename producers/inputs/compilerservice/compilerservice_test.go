package compilerservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker/workertest"
	"github.com/lythka/hao/producers/edit/codesig"
)

func fixture(t *testing.T, services int, change func(map[string]string)) (rowDir, oclp string) {
	t.Helper()
	top, oclp := t.TempDir(), t.TempDir()
	fat, err := os.ReadFile("../../edit/codesig/testdata/corpus/macho/fat-x86_64-arm64e")
	if err != nil {
		t.Fatal(err)
	}
	record := map[string]map[string]string{"inputs": {}, "files": {service: strings.Repeat("0", 64)}}
	for _, in := range inputs {
		b := []byte(in[1])
		if in[1] == "MacOS/MTLCompilerService" {
			b = codesig.Slices(fat)[0].Data
		}
		for i := range services {
			file := filepath.Join(oclp, "payload", fmt.Sprint(i), path.Dir(path.Dir(service)), in[1])
			if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, b, 0o644)); err != nil {
				t.Fatal(err)
			}
		}
		record["inputs"][in[0]] = work.SHA256(b)
	}
	if change != nil {
		change(record["inputs"])
	}
	b, _ := json.Marshal(record)
	rowDir = filepath.Join(top, "row")
	if err := errors.Join(os.MkdirAll(rowDir, 0o755), os.WriteFile(filepath.Join(rowDir, "build.json"), b, 0o644)); err != nil {
		t.Fatal(err)
	}
	return rowDir, oclp
}

func TestRefused(t *testing.T) {
	type tc struct {
		services int
		change   func(map[string]string)
	}
	for want, c := range map[string]tc{
		"0 copies of the service":                 {0, nil},
		"2 copies of the service":                 {2, nil},
		"Info.plist is not the file this release": {1, func(f map[string]string) { f["service/Info.plist"] = "x" }},
		"no room for a 136-byte command":          {1, nil},
	} {
		rowDir, oclp := fixture(t, c.services, c.change)
		stage := t.TempDir()
		_, err := workertest.Step(context.Background(), func(ctx context.Context, rep *work.Report) error {
			_, err := Stage(ctx, rep, rowDir, oclp, stage)
			return err
		})
		var s *work.Stop
		if !errors.As(err, &s) || !strings.Contains(s.Error()+": "+fmt.Sprint(s.Err), want) {
			t.Errorf("want %q, got %v", want, err)
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Errorf("%s: staged partial output: %v", want, entries)
		}
	}
}
