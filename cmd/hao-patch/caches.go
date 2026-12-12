package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/assemble"
)

func cacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "run Standard C external cache/seed helpers (shaders, icons, seeds)",
	}
	cmd.AddCommand(cacheShadersCmd(), cacheIconsCmd(), cacheSeedsCmd())
	return cmd
}

func resolveWorker(workerPath, workerSHA string) (string, string, error) {
	abs, err := filepath.Abs(workerPath)
	if err != nil {
		return "", "", err
	}
	if workerSHA != "" {
		return abs, workerSHA, nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return abs, hex.EncodeToString(h.Sum(nil)), nil
}

func runHelperStep(cmd *cobra.Command, fn func(ctx context.Context, rep *work.Report) (any, error)) error {
	var out any
	_, err := work.RunStep(cmd.Context(), "cache-helper", func(ctx context.Context, rep *work.Report) error {
		var rerr error
		out, rerr = fn(ctx, rep)
		return rerr
	})
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Fprintln(cmd.OutOrStdout(), string(b))
	return nil
}

func cacheShadersCmd() *cobra.Command {
	var workerPath, workerSHA, op, harvest, base, outDir string
	var additions []string
	var uid int
	var shareAccounts, dropDamaged bool
	cmd := &cobra.Command{
		Use:   "shaders",
		Short: "run shader-cache-worker to pack or merge macOS MetalOld HD 4000 shader caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wp, ws, err := resolveWorker(workerPath, workerSHA)
			if err != nil {
				return err
			}
			absOut, err := filepath.Abs(outDir)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(absOut, 0o755); err != nil {
				return err
			}
			req := producer.ShaderCacheHelperRequest{
				Operation:     op,
				Harvest:       harvest,
				UID:           uid,
				Base:          base,
				Additions:     additions,
				ShareAccounts: shareAccounts,
				DropDamaged:   dropDamaged,
			}
			return runHelperStep(cmd, func(ctx context.Context, rep *work.Report) (any, error) {
				wres, _, err := assemble.DispatchShaderCacheHelper(ctx, producer.Default(), rep, wp, ws, req, absOut)
				return wres, err
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&workerPath, "worker", "", "path to shader-cache-worker binary")
	f.StringVar(&workerSHA, "worker-sha256", "", "expected SHA-256 of shader-cache-worker (optional; hashed if empty)")
	f.StringVar(&op, "operation", "harvest", "operation: harvest or merge")
	f.StringVar(&harvest, "harvest", "", "path to laptop collect.sh harvest tar")
	f.IntVar(&uid, "uid", 0, "harvested user UID (auto-detected if 0)")
	f.StringVar(&base, "base", "", "base data.tar for merge")
	f.StringSliceVar(&additions, "add", nil, "additional data.tar packs to merge")
	f.BoolVar(&shareAccounts, "share-accounts", false, "share records across accounts of the same process")
	f.BoolVar(&dropDamaged, "drop-damaged", false, "drop corrupt MetalOld records whose SHA-256 fails")
	f.StringVar(&outDir, "out", "", "output directory")
	_ = cmd.MarkFlagRequired("worker")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

func cacheIconsCmd() *cobra.Command {
	var workerPath, workerSHA, op, harvest, indexPath, outDir string
	var uid int
	var buckets, recSize, rehashBuckets uint32
	cmd := &cobra.Command{
		Use:   "icons",
		Short: "run icon-cache-worker to pack or patch macOS IconServices v11 caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wp, ws, err := resolveWorker(workerPath, workerSHA)
			if err != nil {
				return err
			}
			absOut, err := filepath.Abs(outDir)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(absOut, 0o755); err != nil {
				return err
			}
			req := producer.IconCacheHelperRequest{
				Operation:     op,
				Harvest:       harvest,
				UID:           uid,
				Index:         indexPath,
				Buckets:       buckets,
				RecordSize:    recSize,
				RehashBuckets: rehashBuckets,
			}
			return runHelperStep(cmd, func(ctx context.Context, rep *work.Report) (any, error) {
				wres, _, err := assemble.DispatchIconCacheHelper(ctx, producer.Default(), rep, wp, ws, req, absOut)
				return wres, err
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&workerPath, "worker", "", "path to icon-cache-worker binary")
	f.StringVar(&workerSHA, "worker-sha256", "", "expected SHA-256 of icon-cache-worker (optional; hashed if empty)")
	f.StringVar(&op, "operation", "harvest", "operation: harvest or patch")
	f.StringVar(&harvest, "harvest", "", "path to laptop collect.sh harvest tar")
	f.IntVar(&uid, "uid", 0, "harvested user UID (auto-detected if 0)")
	f.StringVar(&indexPath, "index", "", "existing store.index path for patch")
	f.Uint32Var(&buckets, "buckets", 0, "bucket count when creating a new v11 store.index")
	f.Uint32Var(&recSize, "record-size", 172, "record byte size (172 for macOS 27, 152 for macOS 26)")
	f.Uint32Var(&rehashBuckets, "rehash-buckets", 0, "rehash bucket count for patch")
	f.StringVar(&outDir, "out", "", "output directory")
	_ = cmd.MarkFlagRequired("worker")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

func cacheSeedsCmd() *cobra.Command {
	var workerPath, workerSHA, op, harvest, outDir string
	var forbid []string
	var uid int
	cmd := &cobra.Command{
		Use:   "seeds",
		Short: "run seeds-worker for macOS Font Registry, User Template, or LaunchServices seeds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wp, ws, err := resolveWorker(workerPath, workerSHA)
			if err != nil {
				return err
			}
			absOut, err := filepath.Abs(outDir)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(absOut, 0o755); err != nil {
				return err
			}
			req := producer.SeedsHelperRequest{
				Operation: op,
				Harvest:   harvest,
				UID:       uid,
				Forbid:    forbid,
			}
			return runHelperStep(cmd, func(ctx context.Context, rep *work.Report) (any, error) {
				wres, _, err := assemble.DispatchSeedsHelper(ctx, producer.Default(), rep, wp, ws, req, absOut)
				return wres, err
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&workerPath, "worker", "", "path to seeds-worker binary")
	f.StringVar(&workerSHA, "worker-sha256", "", "expected SHA-256 of seeds-worker (optional; hashed if empty)")
	f.StringVar(&op, "operation", "font-registry", "operation: font-registry, user-template, or launchservices")
	f.StringVar(&harvest, "harvest", "", "path to harvest tar (font-registry/launchservices) or cpio (user-template)")
	f.IntVar(&uid, "uid", 0, "harvested user UID (auto-detected if 0)")
	f.StringSliceVar(&forbid, "forbid", nil, "disallowed substrings for launchservices contamination scan")
	f.StringVar(&outDir, "out", "", "output directory")
	_ = cmd.MarkFlagRequired("worker")
	_ = cmd.MarkFlagRequired("harvest")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}
