package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	mk "github.com/lythka/hao/plan/make"
)

func chain() *cobra.Command {
	var orders, base []string
	cmd := &cobra.Command{Use: "chain PACK", Short: "check that every file's patches link up in each order of recipes", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, done, err := openPack(args[0])
			if err != nil {
				return err
			}
			defer done()
			index := p.Index()
			before := map[string]string{}
			named, err := pairs(base, "--base")
			if err != nil {
				return err
			}
			for _, b := range named {
				before[b[0]] = b[1]
			}
			w := cmd.OutOrStdout()
			var walks []mk.Walk
			problems := 0
			for _, path := range orders {
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				var order []string
				for sc := bufio.NewScanner(f); sc.Scan(); {
					if name := strings.Fields(strings.SplitN(sc.Text(), "#", 2)[0]); len(name) > 0 {
						order = append(order, name[0])
					}
				}
				f.Close()
				walk := mk.Chain(index, order, before)
				walks = append(walks, walk)
				fmt.Fprintf(w, "%s: %d recipes, %d patches used, %d gaps\n", path, len(order), len(walk.Used), len(walk.Problems))
				for _, problem := range walk.Problems {
					fmt.Fprintln(w, "  gap:", problem)
				}
				problems += len(walk.Problems)
			}
			for _, i := range mk.Unused(index, walks...) {
				e := index.Patches[i]
				fmt.Fprintf(w, "not needed by any order: %s: %s for %.12s\n", e.Recipe, e.Path, e.Input)
			}
			if problems > 0 {
				return &mk.Refused{Why: fmt.Sprintf("%d gaps: a release with them would fail on a user's Mac", problems)}
			}
			return nil
		}}
	cmd.Flags().StringSliceVar(&orders, "order", nil, "a file of recipe names, one a line, in the order they are applied (a set); give one for each profile")
	cmd.Flags().StringSliceVar(&base, "base", nil, "PATH=SHA256: a file that is there before any recipe")
	_ = cmd.MarkFlagRequired("order")
	return cmd
}

func fromChain() *cobra.Command {
	var origin, pack, out string
	var links []string
	cmd := &cobra.Command{Use: "from-chain", Short: "make the patches of the recipes that change one signed file, in order", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			data, done, err := mk.MapFile(origin)
			if err != nil {
				return err
			}
			defer done()
			named, err := pairs(links, "--link")
			if err != nil {
				return err
			}
			var chain []mk.Link
			for _, l := range named {
				raw, err := os.ReadFile(l[1])
				if err != nil {
					return err
				}
				spec, err := mk.ReadSpec(raw)
				if err != nil {
					return err
				}
				chain = append(chain, mk.Link{Recipe: l[0], Spec: spec, Attr: mk.Attributes{Mode: "0755", Owner: "root:wheel"}})
			}
			results, err := mk.FromChain(cmd.Context(), data, chain)
			if err != nil {
				return err
			}
			b, err := mk.NewBuilder("local")
			if err != nil {
				return err
			}
			for i, res := range results {
				e, err := b.Add(cmd.Context(), res.Patch)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %.12s -> %.12s  copied %d  inserted %d\n", e.Recipe, e.Input, e.Output.SHA256, e.Copied, e.Inserted)
				if out != "" && i == len(results)-1 {
					if err := os.WriteFile(out, res.Output, 0o644); err != nil {
						return err
					}
				}
			}
			_, _, err = writePack(b, pack)
			return err
		}}
	f := cmd.Flags()
	f.StringVar(&origin, "origin", "", "the file before any recipe")
	f.StringSliceVar(&links, "link", nil, "RECIPE=SPEC, in the order the recipes are applied")
	f.StringVar(&pack, "pack", "", "the pack to write")
	f.StringVar(&out, "out", "", "also write the last link's file here")
	for _, name := range []string{"origin", "link", "pack"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}
