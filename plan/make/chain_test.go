package make

import (
	"context"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/patch"
)

func entry(recipe, path, in, out, kind string) patch.Entry {
	return patch.Entry{Recipe: recipe, Path: path, Input: in, Kind: kind, Output: patch.Output{SHA256: out}}
}

func TestChains(t *testing.T) {
	a, b, c, d := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	index := patch.Index{Patches: []patch.Entry{
		entry("first", "usr/lib/driver", a, b, patch.KindBytes),
		entry("second", "usr/lib/driver", b, c, patch.KindBytes),
		entry("second", "usr/lib/driver", a, d, patch.KindBytes), // the variant for a profile without "first"
		entry("third", "usr/lib/driver", c, d, patch.KindBytes),
		entry("kernel", "kc", "", "", patch.KindLate),
		entry("opencore", "config", "", "", patch.KindLate),
		entry("edits", "cache", a, b, patch.KindBytes),
		entry("edits", "cache", b, "", patch.KindLate), // one recipe: its edits, then its step during the build
	}}
	base := map[string]string{"usr/lib/driver": a, "cache": a}
	full := Chain(index, []string{"first", "second", "third", "kernel", "opencore", "edits"}, base)
	if len(full.Problems) != 0 || len(full.Used) != 7 || full.Final["usr/lib/driver"] != d || full.Final["kc"] != "" {
		t.Fatalf("the full order: %+v", full)
	}
	without := Chain(index, []string{"second", "kernel"}, base)
	if len(without.Problems) != 0 || without.Final["usr/lib/driver"] != d {
		t.Errorf("an order without the first recipe uses the variant: %+v", without)
	}
	if got := Unused(index, full, without); len(got) != 0 {
		t.Errorf("unused %v", got)
	}
	if got := Unused(index, full); len(got) != 1 || got[0] != 2 {
		t.Errorf("the variant is not needed by the full order alone: %v", got)
	}
	gap := Chain(index, []string{"first", "third"}, base)
	if len(gap.Problems) != 1 || !strings.Contains(gap.Problems[0], "third has no patch for the file bbbbbbbbbbbb") {
		t.Errorf("a gap: %v", gap.Problems)
	}
	other := Chain(index, []string{"first"}, map[string]string{"usr/lib/driver": c})
	if len(other.Problems) != 1 {
		t.Errorf("another base file: %v", other.Problems)
	}
	after := patch.Index{Patches: []patch.Entry{entry("kernel", "kc", "", "", patch.KindLate), entry("z-edit", "kc", a, b, patch.KindBytes)}}
	if w := Chain(after, []string{"kernel", "z-edit"}, nil); len(w.Problems) != 1 || !strings.Contains(w.Problems[0], "made during the build") {
		t.Errorf("an edit of a file made during the build: %v", w.Problems)
	}
}

func TestFromChainLinksEachRecipeToTheOneBefore(t *testing.T) {
	in := fixture()
	one := spec(t, `{"id":"flag","kind":"literal","base":"_one","limit":16,"find":"B0 01 5D","replace":"B0 00 5D","reason":"the flag is off"}`, "")
	two := spec(t, `{"id":"lib","kind":"op","op":"macho.add-dylib","args":{"path":"/usr/lib/hao/a.dylib"},"reason":"the fix is loaded"}`, "")
	results, err := FromChain(context.Background(), in, []Link{{Recipe: "first", Spec: one, Attr: Attributes{Mode: "0755", Owner: "root:wheel"}},
		{Recipe: "second", Spec: two, Attr: Attributes{Mode: "0755", Owner: "root:wheel"}}})
	if err != nil || len(results) != 2 {
		t.Fatal(err)
	}
	b, _ := NewBuilder(patch.ScopeRelease)
	for _, r := range results {
		if _, err := b.Add(context.Background(), r.Patch); err != nil {
			t.Fatal(err)
		}
	}
	index := b.Index()
	w := Chain(index, []string{"first", "second"}, map[string]string{one.Path: work.SHA256(in)})
	if len(w.Problems) != 0 || len(w.Used) != 2 || w.Final[one.Path] != work.SHA256(results[1].Output) {
		t.Errorf("the links do not join: %+v", w)
	}
	// The second recipe alone has no patch for the file as it comes: a set without the first needs its own variant.
	if w := Chain(index, []string{"second"}, map[string]string{one.Path: work.SHA256(in)}); len(w.Problems) != 1 {
		t.Errorf("a set without the first recipe: %v", w.Problems)
	}
	if _, err := FromChain(context.Background(), in, []Link{{Recipe: "second", Spec: two}, {Recipe: "again", Spec: two}}); err == nil {
		t.Error("the same library added twice in a chain was accepted")
	}
}
