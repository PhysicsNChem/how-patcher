package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"

	mk "github.com/lythka/hao/plan/make"
	"github.com/lythka/hao/plan/schema3"
)

// checkSpecsCmd validates Schema 3 *.patch.json files under --top (and any explicit edit specs passed as args).
func checkSpecsCmd() *cobra.Command {
	var top string
	cmd := &cobra.Command{
		Use:   "check-specs [SPEC...]",
		Short: "validate Schema 3 patches under --top (and optional edit specs)",
		RunE: func(cmd *cobra.Command, args []string) error {
			var specs []string
			var problems []string
			if top != "" {
				patchesDir := filepath.Join(top, "patches")
				v3Patches, err := schema3.Discover(patchesDir)
				if err != nil {
					problems = append(problems, fmt.Sprintf("schema3: %v", err))
				} else {
					for _, vp := range v3Patches {
						specs = append(specs, filepath.Join(patchesDir, vp.ID+".patch.json"))
					}
				}
			}
			for _, arg := range args {
				b, err := os.ReadFile(arg)
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s: %v", arg, err))
					continue
				}
				if _, err := mk.ReadSpec(b); err != nil {
					problems = append(problems, fmt.Sprintf("%s: %v", arg, err))
				}
				specs = append(specs, arg)
			}
			slices.Sort(problems)
			for _, p := range problems {
				fmt.Fprintln(cmd.ErrOrStderr(), "  problem:", p)
			}
			if len(problems) > 0 {
				return &mk.Refused{Why: fmt.Sprintf("%d spec problems found across %d specs", len(problems), len(specs))}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "ok: %d specs valid\n", len(specs))
			return nil
		},
	}
	cmd.Flags().StringVar(&top, "top", "", "repository root containing patches/")
	return cmd
}
