// Package compilerservice makes the one file of the row metal_compiler_compat that a release publishes without it: the
// legacy MTLCompilerService of OCLP's Metal (row oclp_hardware) with a load command for hao's compiler compatibility
// library, so that it repairs every shader the HD 4000's compiler is given, signed ad hoc with the service's
// identifier, entitlements and flags, and its Info.plist and CodeResources bound again. The row's build.json pins
// what it is made from and what it must be (src/metal/live-text/on-mac compiler-service).
package compilerservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/edit/codesig"
	"github.com/lythka/hao/producers/inputs/apple27"
)

// Row is the row the step completes.
const Row = "metal_compiler_compat"

const (
	service = "System/Library/Frameworks/Metal.framework/Versions/A/XPCServices/MTLCompilerService.xpc/Contents/MacOS/MTLCompilerService"
	library = "/System/Library/PrivateFrameworks/MTLCompiler.framework/Versions/3802/Libraries/libhaoMetalCompilerCompat.dylib"
	what    = "the Metal compiler service"
)

// The service's files as the row's build.json names its inputs, and where they are in its bundle's Contents.
var inputs = [][2]string{{"service/MTLCompilerService", "MacOS/MTLCompilerService"}, {"service/Info.plist", "Info.plist"},
	{"service/CodeResources", "_CodeSignature/CodeResources"}}

func wrapErr(ctx context.Context, errp *error) {
	var s *work.Stop
	if *errp != nil && ctx.Err() != nil {
		*errp = context.Cause(ctx)
	} else if *errp != nil && !errors.As(*errp, &s) {
		*errp = apple27.Failed(what+" could not be made", *errp)
	}
}

// Stage builds, signs, and pins MTLCompilerService from read-only rowDir and oclpDir into stageDir,
// returning the relative path within stageDir.
func Stage(ctx context.Context, rep *work.Report, rowDir, oclpDir, stageDir string) (rel string, err error) {
	defer wrapErr(ctx, &err)
	var record struct{ Inputs, Files map[string]string }
	b, err := os.ReadFile(filepath.Join(rowDir, "build.json"))
	if err == nil {
		err = json.Unmarshal(b, &record)
	}
	if err != nil {
		return "", err
	}
	if rep != nil {
		rep.Item(path.Base(service))
	}
	found, err := filepath.Glob(filepath.Join(oclpDir, "payload", "*", path.Dir(path.Dir(service))))
	if err != nil || len(found) != 1 {
		return "", errors.Join(err, fmt.Errorf("%s: %d copies of the service, not one", oclpDir, len(found)))
	}
	var files [3][]byte
	for i, in := range inputs {
		if files[i], err = os.ReadFile(filepath.Join(found[0], in[1])); err != nil {
			return "", err
		}
		if got := work.SHA256(files[i]); got != record.Inputs[in[0]] {
			return "", &work.Stop{What: what + " cannot be made from this OCLP", Why: in[1] + " is not the file this release was made from",
				Left: "nothing was put in place", Do: []string{"Start again: hao makes OCLP's part again when it is not the right one."},
				Err: fmt.Errorf("%s: sha256 %s, the row records %s", filepath.Join(found[0], in[1]), got, record.Inputs[in[0]])}
		}
	}
	signed, err := sign(ctx, filepath.Dir(stageDir), files)
	if err != nil {
		return "", err
	}
	if got := work.SHA256(signed); got != record.Files[service] {
		return "", &work.Stop{What: what + " did not come out as this release expects", Why: "the checksum is different", Left: "nothing was put in place",
			Do: []string{"Start again. If it happens again, send a report: it is a fault in hao."}, Err: fmt.Errorf("made %s, the row records %q", got, record.Files[service])}
	}
	rel = filepath.Join("replace", service)
	dst := filepath.Join(stageDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(dst, signed, 0o755); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// sign is the service with the library's load command, signed ad hoc by codesign in a bundle of the service's files as
// they are (codesign makes a new resource seal for the bundle: the service's own two files are bound again instead), and
// its signature's reserved space made the same whichever macOS signed it.
func sign(ctx context.Context, tmp string, files [3][]byte) ([]byte, error) {
	changed, err := codesig.AddDylib(files[0], codesig.LCLoadDylib, library, 0, 0, 0)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(tmp, "service-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	contents := filepath.Join(dir, "MTLCompilerService.xpc", "Contents")
	for i, in := range inputs {
		b := files[i]
		if i == 0 {
			b = changed
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(contents, in[1])), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(contents, in[1]), b, 0o644); err != nil {
			return nil, err
		}
	}
	executable := filepath.Join(contents, inputs[0][1])
	if err := codesig.Codesign(ctx, "-f", "-s", "-", "--preserve-metadata=identifier,entitlements,flags,runtime", executable); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(executable)
	if err == nil {
		b, err = codesig.Reserve(b)
	}
	if err != nil {
		return nil, err
	}
	return codesig.BindSpecialSlots(b, map[uint32][]byte{1: files[1], 3: files[2]})
}
