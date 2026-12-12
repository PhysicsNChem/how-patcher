package opencore

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestRealStep runs the whole step on a tree made from a finished build. HAO_OPENCORE_TREE has sys, esp, out and tmp;
// HAO_OPENCORE_RECIPE is the staged recipe. What it writes is compared, outside this test, with what the recipe's
// apply.sh wrote on the same files.
func TestRealStep(t *testing.T) {
	tree, recipe := os.Getenv("HAO_OPENCORE_TREE"), os.Getenv("HAO_OPENCORE_RECIPE")
	if tree == "" || recipe == "" {
		t.Skip("set HAO_OPENCORE_TREE and HAO_OPENCORE_RECIPE")
	}
	open := func(p string) *os.Root {
		r, err := os.OpenRoot(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	var target []byte
	if p := os.Getenv("HAO_TARGET_DATA"); p != "" {
		var err error
		if target, err = os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
	}
	run := func(ctx context.Context, argv ...string) error {
		cmd := exec.CommandContext(ctx, "/usr/bin/"+argv[0], argv[1:]...)
		out, err := cmd.CombinedOutput()
		t.Logf("%v\n%s", argv, out)
		return err
	}
	s := Step{System: open(filepath.Join(tree, "sys")), ESP: open(filepath.Join(tree, "esp")),
		SystemPath: filepath.Join(tree, "sys"), ESPPath: filepath.Join(tree, "esp"), RecipePath: recipe,
		Output: filepath.Join(tree, "out"), Scratch: filepath.Join(tree, "tmp"), Target: target,
		Run: run, Say: func(s string) { t.Log(s) },
		Now: func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }}
	stageOut, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer stageOut.Close()
	if _, err := s.stageTo(context.Background(), stageOut); err != nil {
		t.Fatal(err)
	}
	fmt.Println("step done")
}
