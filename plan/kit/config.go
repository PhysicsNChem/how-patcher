package kit

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lythka/hao/plan/assemble"
	"github.com/lythka/hao/core/pyjson"
)

func (m *maker) configuration() error {
	const kit = "${KIT}"
	const local = "${LOCAL}"
	var inventory struct {
		Hash string `json:"image_sha256"`
	}
	if err := read(m.at("copy-inventory.json"), &inventory); err != nil {
		return err
	}
	obj := func(fields ...any) *pyjson.Object {
		out := pyjson.New()
		for i := 0; i < len(fields); i += 2 {
			out.Set(fields[i].(string), fields[i+1])
		}
		return out
	}
	hooks, posts := []any{}, []any{}
	payloadPath, kernelPath := "", ""
	for i, s := range m.plan.Steps {
		dir := stepDir(s.Stage, s.Name, i)
		if s.Stage == "oclp-hook" {
			hooks = append(hooks, obj("name", s.Name, "kc_hook", nil, "folder", local+"/"+dir))
			if payloadPath == "" && slices.Contains(s.Inputs, "golden_gate_userspace") {
				payloadPath = kit + "/" + dir + "/inputs/golden_gate_userspace"
			}
			if kernelPath == "" && slices.Contains(s.Inputs, "darwin27_kernel") {
				kernelPath = local + "/" + dir + "/inputs/darwin27_kernel"
			}
		} else {
			posts = append(posts, obj("name", s.Name, "script", nil, "folder", local+"/"+dir))
		}
	}
	var hardware any
	if m.a.Inputs["hardware"] != "" {
		hardware = obj("artifact", kit+"/assembly-inputs/hardware")
	}
	// This is also the order in which the assembler installs the donors.
	donors := pyjson.New()
	for _, role := range []string{"native", "extensions", "boot", "driverkit", "recovery"} {
		donors.Set(role, kit+"/assembly-inputs/"+role)
	}
	config := obj(
		"copy_inventory", kit+"/copy-inventory.json",
		"copy_image_sha256", inventory.Hash,
		"work", local+"/work",
		"size_bytes", m.a.Size,
		"name", m.a.Name,
		"payload", payloadPath,
		"kernel", kernelPath,
		"kdk", kit+"/kdk/"+m.kdk,
		"fl", local+"/source/fl",
		"donors", donors,
		"esp", local+"/source/esp",
		"hardware", hardware,
		"declared", kit+"/declared.json",
		"hooks", hooks,
		"posts", posts,
		"environment", obj("TMPDIR", local+"/tmp", "S", kit, "HAO_TARGET_MODEL", m.target.Model, "HAO_TARGET_DATA", kit+"/target-data.json"),
	)
	if exists(m.at("schema3-plan.json")) {
		s3 := obj("plan", kit+"/schema3-plan.json")
		if m.hasSchema3Files {
			s3.Set("repo_root", kit+"/schema3-files")
		}
		if len(m.schema3Artifacts) > 0 {
			arts := pyjson.New()
			for _, k := range slices.Sorted(maps.Keys(m.schema3Artifacts)) {
				arts.Set(k, kit+"/"+m.schema3Artifacts[k])
			}
			s3.Set("artifacts", arts)
		}
		if len(m.schema3Generated) > 0 {
			gens := pyjson.New()
			for _, k := range slices.Sorted(maps.Keys(m.schema3Generated)) {
				gens.Set(k, kit+"/"+m.schema3Generated[k])
			}
			s3.Set("generated", gens)
		}
		if exists(m.at("schema3-stock")) {
			s3.Set("stock_dir", kit+"/schema3-stock")
		}
		config.Set("schema3", s3)
	}
	if exists(m.at("assembly-source", "volgroup")) {
		config.Set("volgroup", local+"/source/volgroup")
	}
	if m.aotWorkerSHA256 != "" && exists(m.at("assembly-source", "aot-worker")) {
		config.Set("aot_worker", local+"/source/aot-worker")
		config.Set("aot_worker_sha256", m.aotWorkerSHA256)
		config.Set("aot_cpu", m.aotCPU())
	}
	if m.a.CacheHook != "" {
		config.Set("cache_rebuild_hook", m.a.CacheHook)
	}
	record := obj("schema", 1, "assembly", strings.TrimSuffix(filepath.Base(m.Assembly), ".json"), "config", config)
	if err := writeObject(m.at("kit.json"), record, 2); err != nil {
		return err
	}
	k, err := assemble.ReadKit(m.share)
	if err != nil {
		return err
	}
	k.Dir = "/private/var/ssdshare"
	render, err := k.Render(assemble.Rendering{Local: "/Volumes/builder-work/job"})
	if err != nil {
		return err
	}
	return os.WriteFile(m.at("guest-config.json"), render.JSON(), 0644)
}

func writeObject(path string, value any, indent int) error {
	return os.WriteFile(path, append(pyjson.Dumps(value, indent, false), '\n'), 0644)
}
