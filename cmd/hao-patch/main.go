// Command hao-patch is the developer's hand on the patch engine: it makes a patch from an edit spec or from two or more
// files, lists and explains a pack, and applies one patch of it. A release is made by the release tools, which call the
// same packages.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/lythka/hao/core/work"
	_ "github.com/lythka/hao/internal/register"
	mk "github.com/lythka/hao/plan/make"
	"github.com/lythka/hao/plan/patch"
)

// Exit codes, as hao documents them (docs/commands.md).
const (
	exitFailed  = 1
	exitUsage   = 2
	exitSHA     = 4
	exitRefused = 5
)

func main() {
	root := &cobra.Command{Use: "hao-patch", Short: "make, list, explain and apply hao's patches", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(fromSpec(), fromChain(), makeCmd(), packCmd(), list(), explain(), apply(), convert(), chain(), checkSpecsCmd(), convertTreeCmd(), deltaCmd(), v3Cmd(), releaseCmd(), earlyKextsCmd(), recoveryOverlaysCmd(), definitionsIndexCmd(), cacheCmd())
	if err := root.ExecuteContext(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "hao-patch:", text(err))
		var refused *mk.Refused
		var stop *work.Stop
		switch {
		case errors.As(err, &refused):
			os.Exit(exitRefused)
		case errors.As(err, &stop):
			os.Exit(exitFailed)
		case errors.Is(err, errUsage):
			os.Exit(exitUsage)
		}
		os.Exit(exitFailed)
	}
}

var errUsage = errors.New("usage")

func usage(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
}

func text(err error) string {
	var stop *work.Stop
	if !errors.As(err, &stop) {
		return err.Error()
	}
	out := stop.Error()
	if stop.Left != "" {
		out += "\n  " + stop.Left
	}
	for _, do := range stop.Do {
		out += "\n  -> " + do
	}
	return out
}

// attrs are the flags every making command has.
type attrs struct {
	recipe, pack, scope, mode, owner string
	flags                            []string
	stats                            bool
}

func (a *attrs) add(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&a.recipe, "recipe", "", "the recipe the patch belongs to")
	f.StringVar(&a.pack, "pack", "", "the pack to write")
	f.StringVar(&a.scope, "scope", patch.ScopeLocal, "release (refuses bytes derived from a source's code) or local")
	f.StringVar(&a.mode, "mode", "0644", "the mode the made file is installed with")
	f.StringVar(&a.owner, "owner", "root:wheel", "its owner")
	f.StringSliceVar(&a.flags, "flag", nil, "a file flag it gets, such as restricted")
	f.BoolVar(&a.stats, "stats", false, "print sizes, time and peak memory as one JSON line")
	_ = cmd.MarkFlagRequired("recipe")
	_ = cmd.MarkFlagRequired("pack")
}

// writePack writes the builder's pack beside its name and gives it the name when it is whole.
func writePack(b *mk.Builder, path string) (string, int64, error) {
	tmp, err := os.CreateTemp(dirOf(path), ".hao-pack-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	sum, err := b.Write(tmp)
	if err != nil {
		tmp.Close()
		return "", 0, err
	}
	size, _ := tmp.Seek(0, io.SeekCurrent)
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", 0, err
	}
	return sum, size, os.Rename(tmp.Name(), path)
}

func bytesReader(b []byte) io.Reader { return strings.NewReader(string(b)) }

func dirOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i+1]
	}
	return "."
}

func peakMemory() int64 {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return ru.Maxrss // bytes on macOS
}

func printStats(w io.Writer, what string, e patch.Entry, packSize int64, began time.Time, more map[string]any) {
	row := map[string]any{"what": what, "path": e.Path, "kind": e.Kind, "output_bytes": e.Output.Size, "output_sha256": e.Output.SHA256,
		"copied": e.Copied, "inserted": e.Inserted, "pack_bytes": packSize, "seconds": time.Since(began).Seconds(), "peak_bytes": peakMemory()}
	if e.Body != nil {
		row["body_bytes"], row["operations_bytes"] = e.Body.Length, e.Body.Size
	}
	for k, v := range more {
		row[k] = v
	}
	raw, _ := json.Marshal(row)
	fmt.Fprintln(w, string(raw))
}

func fromSpec() *cobra.Command {
	var a attrs
	var spec, input, entitlements, out, edited string
	cmd := &cobra.Command{Use: "from-spec", Short: "make the patch of an edit spec (format 1 or 2) for one real input", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			began := time.Now()
			raw, err := os.ReadFile(spec)
			if err != nil {
				return err
			}
			s, err := mk.ReadSpec(raw)
			if err != nil {
				return err
			}
			data, done, err := mk.MapFile(input)
			if err != nil {
				return err
			}
			defer done()
			var ents []byte
			if entitlements != "" {
				if ents, err = os.ReadFile(entitlements); err != nil {
					return err
				}
			}
			res, err := mk.FromSpec(cmd.Context(), a.recipe, s, data, ents, mk.Attributes{Mode: a.mode, Owner: a.owner, Flags: a.flags})
			if err != nil {
				return err
			}
			b, err := mk.NewBuilder(a.scope)
			if err != nil {
				return err
			}
			e, err := b.Add(cmd.Context(), res.Patch)
			if err != nil {
				return err
			}
			sum, size, err := writePack(b, a.pack)
			if err != nil {
				return err
			}
			for path, content := range map[string][]byte{out: res.Output, edited: res.Edited} {
				if path != "" {
					if err := os.WriteFile(path, content, 0o644); err != nil {
						return err
					}
				}
			}
			if a.stats {
				printStats(cmd.OutOrStdout(), "make", e, size, began, map[string]any{"pack_sha256": sum, "input_sha256": e.Input,
					"edited_sha256": work.SHA256(res.Edited), "expect": s.Expect[e.Input]})
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %s -> %s  copied %d  inserted %d  pack %d bytes, sha256 %s\n",
					e.Kind, e.Path, e.Input[:12], e.Output.SHA256[:12], e.Copied, e.Inserted, size, sum)
			}
			return nil
		}}
	a.add(cmd)
	f := cmd.Flags()
	f.StringVar(&spec, "spec", "", "the edit spec")
	f.StringVar(&input, "input", "", "the file the spec changes")
	f.StringVar(&entitlements, "entitlements", "", "the signed file sign.entitlements_from names")
	f.StringVar(&out, "out", "", "also write the made file here")
	f.StringVar(&edited, "edited", "", "also write the file as it is before signing here")
	_ = cmd.MarkFlagRequired("spec")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

func pairs(list []string, what string) ([][2]string, error) {
	var out [][2]string
	for _, item := range list {
		k, v, ok := strings.Cut(item, "=")
		if !ok || k == "" || v == "" {
			return nil, usage("%s is NAME=VALUE, not %q", what, item)
		}
		out = append(out, [2]string{k, v})
	}
	return out, nil
}

func makeCmd() *cobra.Command {
	var a attrs
	var path, target, holds, why, input string
	var sources, reasons []string
	var opt mk.DiffOptions
	var dump string
	cmd := &cobra.Command{Use: "make", Short: "make a splice: how a file is put together from one or more sources", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			began := time.Now()
			named, err := pairs(sources, "--source")
			if err != nil {
				return err
			}
			why2, err := pairs(reasons, "--reason")
			if err != nil {
				return err
			}
			if len(why2) != 1 {
				return usage("give one --reason ID=TEXT")
			}
			p := mk.Patch{Recipe: a.recipe, Path: path, Kind: patch.KindSplice, Input: input, Mode: a.mode, Owner: a.owner, Flags: a.flags,
				Reasons: []mk.Reason{{ID: why2[0][0], Text: why2[0][1]}}, Holds: holds, HoldsWhy: why}
			var maps [][]byte
			for _, s := range named {
				data, done, err := mk.MapFile(s[1])
				if err != nil {
					return err
				}
				defer done()
				maps = append(maps, data)
				p.Sources = append(p.Sources, mk.Bytes(s[0], data))
			}
			out, done, err := mk.MapFile(target)
			if err != nil {
				return err
			}
			defer done()
			p.Target = mk.Bytes("output", out)
			if p.Pieces, err = mk.Diff(cmd.Context(), maps, out, opt); err != nil {
				return err
			}
			found := time.Since(began)
			b, err := mk.NewBuilder(a.scope)
			if err != nil {
				return err
			}
			if dump != "" {
				b.Operations = func(_ patch.Entry, raw []byte) { err = errors.Join(err, os.WriteFile(dump, raw, 0o644)) }
			}
			e, err2 := b.Add(cmd.Context(), p)
			if err = errors.Join(err, err2); err != nil {
				return err
			}
			sum, size, err := writePack(b, a.pack)
			if err != nil {
				return err
			}
			if a.stats {
				printStats(cmd.OutOrStdout(), "make", e, size, began, map[string]any{"pack_sha256": sum, "pieces": len(p.Pieces), "find_seconds": found.Seconds()})
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "splice  %s  -> %s  %d pieces  copied %d  inserted %d  pack %d bytes, sha256 %s\n",
					e.Path, e.Output.SHA256[:12], len(p.Pieces), e.Copied, e.Inserted, size, sum)
			}
			return nil
		}}
	a.add(cmd)
	f := cmd.Flags()
	f.StringVar(&path, "path", "", "where the made file is installed")
	f.StringVar(&target, "target", "", "the file to make")
	f.StringSliceVar(&sources, "source", nil, "NAME=FILE: a file the patch reads; name the file being replaced \"input\"")
	f.StringVar(&input, "replaces", "", "sha256 of the file at the path, when the patch does not read it")
	f.StringSliceVar(&reasons, "reason", nil, "ID=TEXT: why the change is there")
	f.StringVar(&holds, "holds", "", "what the inserted bytes are: ours, or derived (a source's code in changed form)")
	f.StringVar(&why, "holds-why", "", "the account of that; needed for derived")
	f.IntVar(&opt.Seed, "seed", 0, "bytes that must be equal to begin a copy (8 to 16)")
	f.IntVar(&opt.Min, "min", 0, "the shortest copy worth an operation")
	f.IntVar(&opt.Table, "table", 0, "the most table entries")
	f.StringVar(&dump, "operations", "", "also write the operations here as they are before deflate, for measuring compressors")
	for _, name := range []string{"path", "target", "source", "reason", "holds"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func openPack(path string) (*patch.Pack, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	// A developer's pack has no release that names its sha256; each body is still checked against its index sha256 when read.
	p, err := patch.OpenUnchecked(f, st.Size())
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return p, func() { f.Close() }, nil
}

func list() *cobra.Command {
	return &cobra.Command{Use: "list PACK", Short: "list the patches of a pack", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, done, err := openPack(args[0])
			if err != nil {
				return err
			}
			defer done()
			index := p.Index()
			w := cmd.OutOrStdout()
			var copied, inserted, derived int64
			fmt.Fprintf(w, "%s pack, %d patches\n", index.Scope, len(index.Patches))
			for _, e := range index.Patches {
				in := "-"
				if e.Input != "" {
					in = e.Input[:12]
				}
				out := "(made during the build)"
				if e.Kind != patch.KindLate {
					out = e.Output.SHA256[:12]
				}
				fmt.Fprintf(w, "%-6s %-7s %s  %s -> %s  copied %d  inserted %d  %s\n", e.Kind, e.Holds, e.Recipe+": "+e.Path, in, out, e.Copied, e.Inserted,
					strings.Join(append([]string{e.Output.Mode, e.Output.Owner}, e.Output.Flags...), " "))
				copied, inserted = copied+e.Copied, inserted+e.Inserted
				if e.Holds == patch.Derived {
					derived += e.Inserted
				}
			}
			fmt.Fprintf(w, "total: copied from sources %d bytes, inserted %d bytes (%d of them hold a source's code in changed form)\n", copied, inserted, derived)
			return nil
		}}
}

func find(p *patch.Pack, recipe, path, input string) (*patch.Patch, error) {
	if input == "" {
		for _, e := range p.Index().Patches {
			if e.Recipe == recipe && e.Path == path {
				input = e.Input
				break
			}
		}
	}
	return p.Find(recipe, path, input)
}

func explain() *cobra.Command {
	var pieces bool
	var input string
	cmd := &cobra.Command{Use: "explain PACK RECIPE PATH", Short: "say what one patch does and why", Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, done, err := openPack(args[0])
			if err != nil {
				return err
			}
			defer done()
			pt, err := find(p, args[1], args[2], input)
			if err != nil {
				return err
			}
			e := pt.Entry()
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "%s\n  recipe  %s\n  kind    %s\n", e.Path, e.Recipe, e.Kind)
			if e.Input != "" {
				fmt.Fprintf(w, "  for     the file with sha256 %s\n", e.Input)
			}
			for _, s := range e.Sources {
				fmt.Fprintf(w, "  reads   %s  %d bytes  sha256 %s\n", s.Name, s.Size, s.SHA256)
			}
			if e.Late != nil {
				args, _ := json.Marshal(e.Late.Args)
				fmt.Fprintf(w, "  late    %s %s\n", e.Late.Name, args)
				for _, r := range e.Late.Reads() {
					fmt.Fprintf(w, "  reads   %s (installed)\n", r)
				}
			} else {
				fmt.Fprintf(w, "  makes   %d bytes  sha256 %s\n", e.Output.Size, e.Output.SHA256)
			}
			fmt.Fprintf(w, "  as      %s\n", strings.Join(append([]string{e.Output.Mode, e.Output.Owner}, e.Output.Flags...), " "))
			if e.Kind != patch.KindLate && e.Kind != patch.KindDoc {
				fmt.Fprintf(w, "  bytes   %d copied from sources, %d inserted: %s", e.Copied, e.Inserted, e.Holds)
				if e.HoldsWhy != "" {
					fmt.Fprintf(w, " (%s)", e.HoldsWhy)
				}
				fmt.Fprintln(w)
			}
			for _, g := range e.Groups {
				fmt.Fprintf(w, "  why     %s: %s\n          %d pieces, %d bytes copied, %d inserted\n", g.ID, g.Reason, g.Pieces, g.Copied, g.Inserted)
			}
			if !pieces {
				return nil
			}
			return pt.Pieces(cmd.Context(), func(pc patch.Piece) error {
				if pc.Copy {
					name := ""
					if len(e.Sources) > pc.Source {
						name = e.Sources[pc.Source].Name
					}
					fmt.Fprintf(w, "  %#10x  copy    %8d  from %s at %#x  (%s)\n", pc.At, pc.Length, name, pc.Offset, e.Groups[pc.Group].ID)
				} else {
					fmt.Fprintf(w, "  %#10x  insert  %8d  (%s)\n", pc.At, pc.Length, e.Groups[pc.Group].ID)
				}
				return nil
			})
		}}
	cmd.Flags().BoolVar(&pieces, "pieces", false, "list every piece")
	cmd.Flags().StringVar(&input, "input", "", "sha256 of the input, where the recipe has patches for several")
	return cmd
}

func apply() *cobra.Command {
	var sources []string
	var out, input string
	var stats bool
	cmd := &cobra.Command{Use: "apply PACK RECIPE PATH", Short: "apply one patch and write the file it makes", Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			began := time.Now()
			named, err := pairs(sources, "--source")
			if err != nil {
				return err
			}
			p, done, err := openPack(args[0])
			if err != nil {
				return err
			}
			defer done()
			pt, err := find(p, args[1], args[2], input)
			if err != nil {
				return err
			}
			files := &patch.Files{Paths: map[string]string{}}
			defer files.Close()
			for _, s := range named {
				files.Paths[s[0]] = s[1]
			}
			res, err := pt.ApplyFile(cmd.Context(), files, out)
			if err != nil {
				return err
			}
			if stats {
				e := pt.Entry()
				printStats(cmd.OutOrStdout(), "apply", e, 0, began, nil)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %d bytes  sha256 %s\n", out, res.Size, res.SHA256)
			}
			return nil
		}}
	f := cmd.Flags()
	f.StringSliceVar(&sources, "source", nil, "NAME=FILE: a file the patch reads")
	f.StringVar(&out, "out", "", "the file to write; it appears only when it is right")
	f.StringVar(&input, "input", "", "sha256 of the input, where the recipe has patches for several")
	f.BoolVar(&stats, "stats", false, "print sizes, time and peak memory as one JSON line")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}
