package controlcenter

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

//go:embed data/guards.json
var defaultGuardsJSON []byte

// GuardSpec describes the target binary identity, cave geometry, step handlers,
// and call sites for ControlCenter transition-step guards. Loading this as data
// allows supporting additional ControlCenter binaries without engine code edits.
type GuardSpec struct {
	UUID           string      `json:"uuid"`
	OriginalSHA256 string      `json:"original_sha256"`
	Base           uint64      `json:"base"`
	EhFrameEnd     uint64      `json:"eh_frame_end"`
	Cave           uint64      `json:"cave"`
	TextEnd        uint64      `json:"text_end"`
	Getter         uint64      `json:"getter"`
	Release        uint64      `json:"release"`
	Steps          []guardStep `json:"steps"`
	Sites          []guardSite `json:"sites"`
}

// ParseSpec decodes and validates a GuardSpec JSON document.
func ParseSpec(raw []byte) (GuardSpec, error) {
	var sp GuardSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sp); err != nil {
		return GuardSpec{}, fmt.Errorf("controlcenter guards spec: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return GuardSpec{}, fmt.Errorf("controlcenter guards spec: trailing data")
	}
	sp.UUID = strings.ToUpper(strings.TrimSpace(sp.UUID))
	sp.OriginalSHA256 = strings.ToLower(strings.TrimSpace(sp.OriginalSHA256))
	if len(sp.UUID) != 32 || len(sp.OriginalSHA256) != 64 || sp.TextEnd <= sp.Base || sp.Cave < sp.Base || sp.Cave >= sp.TextEnd || len(sp.Steps) == 0 || len(sp.Sites) == 0 {
		return GuardSpec{}, fmt.Errorf("controlcenter guards spec: incomplete or invalid geometry")
	}
	return sp, nil
}

// DefaultSpec returns the embedded default ControlCenter guard specification.
func DefaultSpec() GuardSpec {
	sp, err := ParseSpec(defaultGuardsJSON)
	if err != nil {
		panic(err)
	}
	return sp
}
