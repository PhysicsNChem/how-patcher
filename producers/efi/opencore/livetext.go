// Package opencore applies the set's target-specific OpenCore configuration.
package opencore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/core/plist"
)

const Config = "EFI/OC/config.plist"
const vendor = "4D1FDA02-38C7-4A6A-9CC6-4BCCA8B30102"
const apple = "7C436110-AB2A-4BBB-A880-FE41995C9F82"
const runtimeRoot = "/usr/lib/hao-live-text"
const umbrella = runtimeRoot + "/LiveText.dylib"

var bootArg = regexp.MustCompile(`(?:^|[[:space:]])revblock=([^[:space:]]+)`)

func child(d *plist.PlistDict, key string) (*plist.PlistDict, error) {
	v, ok := d.Get(key)
	if !ok {
		n := new(plist.PlistDict)
		d.Set(key, n)
		return n, nil
	}
	n, ok := v.(*plist.PlistDict)
	if !ok {
		return nil, fmt.Errorf("expected dictionary at %s", key)
	}
	return n, nil
}

func filtered(s string) (string, error) {
	var kept []string
	for _, token := range strings.Split(s, ",") {
		if token == "media" || token == "" {
			continue
		}
		if strings.Contains(token, "media") {
			return "", fmt.Errorf("ambiguous media substring in %q", token)
		}
		kept = append(kept, token)
	}
	if len(kept) == 0 {
		return "none", nil
	}
	return strings.Join(kept, ","), nil
}

func changeValue(v any, boot bool) (any, error) {
	var raw string
	switch v := v.(type) {
	case string:
		raw = v
	case []byte:
		for _, c := range v {
			if c > 127 {
				return nil, errors.New("non-ASCII NVRAM data")
			}
		}
		raw = string(v)
	default:
		return nil, errors.New("expected a text NVRAM value")
	}
	raw = strings.TrimRight(raw, "\x00")
	if strings.ContainsRune(raw, 0) {
		return nil, errors.New("embedded NUL in NVRAM value")
	}
	var err error
	if boot {
		matches := bootArg.FindAllStringSubmatchIndex(raw, -1)
		if len(matches) == 0 {
			return v, nil
		}
		if len(matches) > 1 {
			return nil, errors.New("more than one revblock boot argument")
		}
		start, end := matches[0][2], matches[0][3]
		var out string
		out, err = filtered(raw[start:end])
		raw = raw[:start] + out + raw[end:]
	} else {
		raw, err = filtered(raw)
	}
	if _, ok := v.([]byte); ok {
		return []byte(raw), err
	}
	return raw, err
}

func editLiveText(data []byte) ([]byte, error) {
	v, _, err := plist.ReadPlist(data)
	if err != nil {
		return nil, err
	}
	cfg, ok := v.(*plist.PlistDict)
	if !ok {
		return nil, errors.New("expected config dictionary")
	}
	nv, err := child(cfg, "NVRAM")
	if err != nil {
		return nil, err
	}
	add, err := child(nv, "Add")
	if err != nil {
		return nil, err
	}
	rev, err := child(add, vendor)
	if err != nil {
		return nil, err
	}
	value, ok := rev.Get("revblock")
	if !ok {
		value = "auto"
	}
	value, err = changeValue(value, false)
	if err != nil {
		return nil, err
	}
	rev.Set("revblock", value)
	del, err := child(nv, "Delete")
	if err != nil {
		return nil, err
	}
	v, ok = del.Get(vendor)
	if !ok {
		v = new(plist.PlistArray)
		del.Set(vendor, v)
	}
	arr, ok := v.(*plist.PlistArray)
	if !ok {
		return nil, errors.New("expected NVRAM Delete list")
	}
	if !slices.ContainsFunc(arr.Items, func(x any) bool { s, _ := x.(string); return s == "revblock" }) {
		arr.Items = append(arr.Items, "revblock")
	}
	if _, present := add.Get(apple); present {
		d, err := child(add, apple)
		if err != nil {
			return nil, err
		}
		if arg, ok := d.Get("boot-args"); ok {
			arg, err = changeValue(arg, true)
			if err != nil {
				return nil, err
			}
			d.Set("boot-args", arg)
		}
	}
	return plist.WritePlist(cfg, false)
}

// checkRuntime reads the Live Text manifest and checks either the installed runtime or the folded cache record.
func checkRuntime(sys interface {
	Name() string
	ReadFile(string) ([]byte, error)
}) error {
	if sys.Name() == "/" {
		return errors.New("expected a mounted image System")
	}
	var m struct {
		Unit             string
		Compiler         string   `json:"compiler_mode"`
		Root             string   `json:"install_root"`
		Loads            []string `json:"load_paths"`
		StartupLibraries []string `json:"startup_libraries"`
		Files            map[string]string
	}
	b, err := sys.ReadFile("usr/lib/hao-live-text/build.json")
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, &m); err != nil {
		return err
	}
	if m.Unit != "src/metal/live-text" || m.Compiler != "shared" || m.Root == "" || len(m.Loads) != 1 || !strings.HasPrefix(m.Loads[0], m.Root+"/") {
		return errors.New("expected the shared-compiler Live Text runtime")
	}
	loadPath := m.Loads[0]
	expected := m.Files[strings.TrimPrefix(loadPath, m.Root+"/")]
	if len(expected) != 64 {
		return errors.New("missing Live Text digest")
	}
	lib := strings.TrimPrefix(loadPath, "/")
	starts := m.StartupLibraries
	if len(starts) == 0 {
		starts = []string{"usr/lib/libhelloblur.dylib", "usr/lib/libHaoMetalShim.dylib"}
	}
	b, err = sys.ReadFile(lib)
	if errors.Is(err, os.ErrNotExist) {
		var record struct{ Providers map[string]string }
		b, err = sys.ReadFile("System/Library/CoreServices/golden-gate-shared-cache.json")
		if err != nil {
			return err
		}
		if err = json.Unmarshal(b, &record); err != nil {
			return err
		}
		if record.Providers[lib] != expected {
			return errors.New("folded Live Text differs from manifest")
		}
		for _, p := range starts {
			if _, ok := record.Providers[p]; ok {
				return nil
			}
		}
		return errors.New("no folded startup library")
	}
	if err != nil {
		return err
	}
	if work.SHA256(b) != expected {
		return errors.New("Live Text differs from manifest")
	}
	found := false
	for _, p := range starts {
		b, err := sys.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !bytes.Contains(b, []byte(loadPath+"\x00")) {
			return fmt.Errorf("%s does not load Live Text", p)
		}
		found = true
	}
	if !found {
		return errors.New("no startup library for Live Text")
	}
	return nil
}
