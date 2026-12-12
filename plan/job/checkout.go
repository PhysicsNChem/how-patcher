package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/kit"
	"github.com/lythka/hao/plan/place"
	"github.com/lythka/hao/plan/schema3"
	"github.com/lythka/hao/disk/priv"
	"github.com/lythka/hao/disk/usb"
)

// CheckoutOrder is an image built from a hao checkout's own files, with no release: a developer's build on this Mac (hao-app
// build-image --checkout). The assembly release/assemblies/NAME.json says what goes in; its input rows are the checkout's,
// each checked by its sha256 when it is read; the kit is made from them (place.OpenTree, kit.Make). Nothing is downloaded.
func (h Hao) CheckoutOrder(name string) (*Order, error) {
	refuse := func(err error) (*Order, error) {
		return nil, &work.Stop{What: "the profile " + name + " cannot be built from " + engine.Tilde(h.Top), Why: err.Error(), Err: err,
			Left: "nothing was built", Do: []string{"Name a build profile of profiles/, without .json."}}
	}
	path := filepath.Join(h.Top, "profiles", name+".json")
	if _, err := os.Stat(path); err != nil {
		if local := filepath.Join(h.Top, "store", "profiles", name+".json"); func() bool { _, e := os.Stat(local); return e == nil }() {
			path = local
		}
	}
	var a struct {
		Target string `json:"target"`
		Golden string `json:"golden_build"`
		Donor  string `json:"donor_build"`
		OCLP   string `json:"oclp"`
		Set    string `json:"patch_set"`
	}
	if err := readJSON(path, &a); err != nil {
		return refuse(err)
	}
	var t struct {
		Model string `json:"model"`
	}
	if err := readJSON(filepath.Join(h.Top, "release", "targets", a.Target+".json"), &t); err != nil {
		return refuse(err)
	}
	if a.Golden == "" || a.Donor == "" || t.Model == "" {
		return refuse(fmt.Errorf("%s names no macOS 27 build, Tahoe build or target model", engine.Tilde(path)))
	}
	tree, err := place.OpenTree(h.Top, name)
	if err != nil {
		return refuse(err)
	}
	o := &Order{Hao: h, Data: engine.LoadData(h.Top), admin: root.Start, checkout: tree,
		Release: &engine.Release{Version: "checkout", Channel: "checkout", Assembly: name, GoldenBuild: a.Golden, DonorBuild: a.Donor,
			OCLP: a.OCLP, Target: a.Target, ProvenModels: []string{t.Model}}}
	o.assembly, o.mac, o.recipes = path, a.Target, a.Set
	o.record = write.Record{Model: t.Model, Target: a.Target, Assembly: name, GoldenBuild: a.Golden, DonorBuild: a.Donor,
		HaoCommit: headOf(h.Top)}
	return o, nil
}

// Checkout reports an order made from a checkout (CheckoutOrder).
func (o *Order) Checkout() bool { return o.checkout != nil }

// stageCheckoutKit makes the kit from the checkout's rows into the job's share folder: kit.Make, with the recipes' own edit
// specs and the digests docs/MANIFEST.md shows.
func (ij *imageJob) stageCheckoutKit(ctx context.Context, rep *work.Report) error {
	if err := os.MkdirAll(filepath.Dir(ij.share()), 0o700); err != nil {
		return failed(ctx, "The staging folder could not be made", err)
	}
	digests, err := manifestDigests(ij.Top)
	if err != nil {
		return failed(ctx, "The recipes' digests could not be read", err)
	}
	c := kit.Config{
		Top:      ij.Top,
		Assembly: ij.assembly,
		Out:      ij.share(),
		Rows:     ij.checkout,
		Digests:  digests,
	}
	if err := kit.Make(ctx, rep, c); err != nil {
		return failed(ctx, "The installation files could not be put together", err)
	}
	return nil
}

// headOf is the commit the checkout TOP has out, with "+changes" when its files differ from it; "" when git cannot say.
func headOf(top string) string {
	out, err := exec.Command("git", "-C", top, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(out))
	if st, err := exec.Command("git", "-C", top, "status", "--porcelain", "--untracked-files=no").Output(); err == nil && len(st) > 0 {
		head += "+changes"
	}
	return head
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", engine.Tilde(path), err)
	}
	return nil
}

// manifestDigests are the recipes' digests docs/MANIFEST.md shows (its first table: | Patch | Digest | ...), which the
// pipeline's tests keep equal to patches.py's: a checkout's in place of a release's.
func manifestDigests(top string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(top, "docs", "MANIFEST.md"))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for line := range strings.Lines(string(b)) {
		f := strings.Split(line, "|")
		if len(f) < 4 {
			continue
		}
		name, digest := strings.TrimSpace(f[1]), strings.TrimSpace(f[2])
		if len(digest) == 12 && strings.Trim(digest, "0123456789abcdef") == "" && out[name] == "" {
			out[name] = digest
		}
	}
	if patches, err := schema3.DiscoverDirs(filepath.Join(top, "patches"), filepath.Join(top, "store", "patches")); err == nil {
		for _, p := range patches {
			if out[p.ID] != "" {
				continue
			}
			if d, derr := p.ContentDigest(); derr == nil && len(d) >= 12 {
				out[p.ID] = d[:12]
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("docs/MANIFEST.md lists no recipe digests")
	}
	return out, nil
}
