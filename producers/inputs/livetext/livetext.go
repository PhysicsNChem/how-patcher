// Package livetext makes the two parts of the row live_text_framework that a release publishes without them, from macOS
// 27's System image on this Mac: runtime/MPSNDArray.metallib, Apple's MPSNDArray shader library with only its barrier
// and atomic calls repaired for the HD 4000's compiler (the shader-repair worker, profile legacy-sync), and
// runtime/detector, TextRecognition's text detector with its input binding rewritten. The row's runtime/build.json
// pins what they are made from and what they must be (src/metal/live-text/on-mac runtime).
package livetext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/worker"
	"github.com/lythka/hao/producers/inputs/apple27"
)

// Row is the row the step completes.
const Row = "live_text_framework"

const (
	library  = "System/Library/Frameworks/MetalPerformanceShaders.framework/Versions/A/Frameworks/MPSNDArray.framework/Versions/A/Resources/default.metallib"
	detector = "System/Library/PrivateFrameworks/TextRecognition.framework/Versions/A/Resources/cr_td_model_v3_e5.mlmodelc.bundle"
	what     = "Live Text's runtime"
	redo     = "Start again. If it happens again, send a report: it is a fault in hao."
)

// The detector takes a 480x480 BGRA pixel_buffer, which does not bind on the HD 4000. Its copy takes the same bytes as a
// uint8 tensor_buffer and transposes them to the tensor the rest of the model uses; nothing else of the model changes.
var rewrites = [][2]string{
	{"pixel_buffer<FMT_32BGRA, shape=[480, 480]> img_input",
		"tensor_buffer<uint8, shape=[480, 480, 4], strides=[1920, 4, 1], interleave_factors=[1, 1, 1]> img_input"},
	{"tensor<uint8, [4, 480, 480]> img_input_tensor_raw = pixel_buffer_to_tensor(input=img_input);",
		`tensor<uint8, [480, 480, 4]> diagnostic_bgra_hwc = tensor_buffer_to_tensor(input=img_input);
        tensor<int32, [3]> diagnostic_bgra_perm = const()[name=string("diagnostic_bgra_perm"), val=tensor<int32, [3]>([2, 0, 1])];
        tensor<uint8, [4, 480, 480]> img_input_tensor_raw = transpose(x=diagnostic_bgra_hwc, perm=diagnostic_bgra_perm);`},
}

// StageFromSystem repairs MPSNDArray.metallib and rewrites the TextRecognition detector from a
// read-only mounted System root and partial rowDir strictly into stageDir.
func StageFromSystem(
	ctx context.Context,
	rep *work.Report,
	rowDir string,
	sys *os.Root,
	w worker.Worker,
	runWorker func(ctx context.Context, rep *work.Report, w worker.Worker, req any, out string) (*worker.Result, error),
	stageDir string,
) error {
	return stageFromSystemWith(ctx, rep, rowDir, sys, func(ctx context.Context, rep *work.Report, source, out, want string) error {
		return runRepair(ctx, rep, w, runWorker, source, out, want)
	}, stageDir)
}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	if *errp != nil && ctx.Err() != nil {
		*errp = context.Cause(ctx)
	} else if *errp != nil && !errors.As(*errp, &s) {
		*errp = apple27.Failed(what+" could not be made", *errp)
	}
}

func stageFromSystemWith(
	ctx context.Context,
	rep *work.Report,
	rowDir string,
	sys *os.Root,
	repair func(ctx context.Context, rep *work.Report, source, out, want string) error,
	stageDir string,
) (err error) {
	defer wrapErr(ctx, &err)
	var record struct {
		Files  map[string]string `json:"files"`
		Inputs struct {
			Library struct {
				Source string `json:"source_sha256"`
			} `json:"MPSNDArray.metallib"`
		} `json:"inputs"`
	}
	b, err := os.ReadFile(filepath.Join(rowDir, "runtime", "build.json"))
	if err == nil {
		err = json.Unmarshal(b, &record)
	}
	if err != nil {
		return err
	}
	wanted := map[string]string{}
	for k, v := range record.Files {
		if rel, ok := strings.CutPrefix(k, "detector/"); ok {
			wanted[rel] = v
		}
	}
	if rep != nil {
		rep.Item(filepath.Base(detector))
	}
	sum, err := work.HashFile(ctx, sys, library, nil)
	if err != nil {
		return err
	}
	if sum != record.Inputs.Library.Source {
		return &work.Stop{What: what + " cannot be made from this System", Why: "its MPSNDArray library is not the one this release was made from",
			Left: "nothing was put in place", Do: []string{"Start again: hao makes the macOS 27 images again when they are not the right ones."},
			Err: fmt.Errorf("%s: sha256 %s, the row records %s", library, sum, record.Inputs.Library.Source)}
	}
	rtDir := filepath.Join(stageDir, "runtime")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		return err
	}
	detDir := filepath.Join(rtDir, "detector")
	got, err := copyDetector(sys, detDir)
	if err != nil {
		return err
	}
	if !maps.Equal(got, wanted) {
		return &work.Stop{What: what + " did not come out as this release expects", Why: "the text detector is different",
			Left: "nothing was put in place", Do: []string{redo}, Err: fmt.Errorf("made %v, the row records %v", got, wanted)}
	}
	repaired, err := os.MkdirTemp(filepath.Dir(stageDir), "livetext-repair-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(repaired)
	if err := repair(ctx, rep, filepath.Join(sys.Name(), library), repaired, record.Files["MPSNDArray.metallib"]); err != nil {
		return err
	}
	libSrc := filepath.Join(repaired, "MPSNDArray.metallib")
	if err := os.Chmod(libSrc, 0o644); err != nil {
		return err
	}
	return os.Rename(libSrc, filepath.Join(rtDir, "MPSNDArray.metallib"))
}

// runRepair has the shader-repair worker repair SOURCE's legacy synchronization into OUT/MPSNDArray.metallib, which must be WANT.
func runRepair(ctx context.Context, rep *work.Report, w worker.Worker, runWorker func(context.Context, *work.Report, worker.Worker, any, string) (*worker.Result, error), source, out, want string) error {
	type repairLibrary struct {
		Source  string `json:"source"`
		Path    string `json:"path"`
		Profile string `json:"profile"`
	}
	type repairRequest struct {
		Libraries []repairLibrary `json:"libraries"`
	}
	w.Want = map[string]string{"MPSNDArray.metallib": want}
	lib := repairLibrary{Source: source, Path: "MPSNDArray.metallib", Profile: "legacy-sync"}
	req := repairRequest{Libraries: []repairLibrary{lib}}
	if runWorker != nil {
		_, err := runWorker(ctx, rep, w, req, out)
		return err
	}
	_, err := w.Run(ctx, rep, req, out)
	return err
}

// copyDetector copies the System's text detector to OUT, folders 0755 and files 0644 as the row records them, with its
// input binding rewritten, and gives the sha256 of each file by its path in OUT. A link in it is refused.
func copyDetector(sys *os.Root, out string) (map[string]string, error) {
	src, err := sys.OpenRoot(detector)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	files := map[string]string{}
	err = fs.WalkDir(src.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		to := filepath.Join(out, rel)
		switch {
		case err != nil:
			return err
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("a link in the text detector: %s", rel)
		case d.IsDir():
			return errors.Join(os.Mkdir(to, 0o755), os.Chmod(to, 0o755))
		}
		b, err := fs.ReadFile(src.FS(), rel)
		if err == nil && rel == "model.mil" {
			for _, r := range rewrites {
				if n := bytes.Count(b, []byte(r[0])); n != 1 {
					return fmt.Errorf("the text detector's model.mil has %d of %q, not one", n, r[0])
				}
				b = bytes.Replace(b, []byte(r[0]), []byte(r[1]), 1)
			}
		}
		if err == nil {
			files[rel] = work.SHA256(b)
			err = errors.Join(os.WriteFile(to, b, 0o644), os.Chmod(to, 0o644))
		}
		return err
	})
	return files, err
}
