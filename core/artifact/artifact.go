// Package artifact defines hao's core content-addressed artifact, tree, inventory,
// read-only view, and identity scope types (Standard B1).
//
// Everything in this package depends solely on the Go standard library and
// internal/core/delta so that producer identity hashes remain stable and free of
// host, network, or orchestration dependencies.
package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/lythka/hao/core/delta"
)

// Digest is a lowercase 64-character hex SHA-256 content digest.
type Digest string

var reDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Valid reports whether d is a canonical lowercase SHA-256 hex string.
func (d Digest) Valid() bool { return reDigest.MatchString(string(d)) }

// DigestBytes returns the SHA-256 Digest of b.
func DigestBytes(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(hex.EncodeToString(sum[:]))
}

// DigestJSON marshals v deterministically (encoding/json sorts map keys) and returns its SHA-256 Digest.
func DigestJSON(v any) (Digest, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return DigestBytes(raw), nil
}

// DigestReader hashes r until EOF, aborting early if ctx ends.
func DigestReader(ctx context.Context, r io.Reader) (Digest, int64, error) {
	h := sha256.New()
	buf := make([]byte, 128<<10)
	var n int64
	for {
		if err := context.Cause(ctx); err != nil {
			return "", n, err
		}
		k, rerr := r.Read(buf)
		if k > 0 {
			_, _ = h.Write(buf[:k])
			n += int64(k)
		}
		if rerr == io.EOF {
			return Digest(hex.EncodeToString(h.Sum(nil))), n, nil
		}
		if rerr != nil {
			return "", n, rerr
		}
	}
}

// Scope classifies the granularity of an artifact or cache identity (Standard B1).
type Scope string

const (
	ScopeFile        Scope = "file"
	ScopeVolumeGroup Scope = "volume-group"
	ScopeCacheFamily Scope = "cache-family"
	ScopeImage       Scope = "image"
	ScopeSlice       Scope = "slice"
	ScopeSignature   Scope = "signature"
)

// AllScopes lists every valid identity scope.
var AllScopes = []Scope{
	ScopeFile,
	ScopeVolumeGroup,
	ScopeCacheFamily,
	ScopeImage,
	ScopeSlice,
	ScopeSignature,
}

// ValidScope reports whether s is one of the defined identity scopes.
func ValidScope(s Scope) bool { return slices.Contains(AllScopes, s) }

// Identity uniquely keys a producer result by its scope, the producer's own identity hash,
// the content digests of its declared inputs, and the canonical digest of its typed settings.
// It intentionally carries no timestamps, host paths, OS build strings, or volume UUIDs.
type Identity struct {
	Scope        Scope             `json:"scope"`
	Producer     string            `json:"producer"`
	ProducerHash Digest            `json:"producer_hash"`
	Inputs       map[string]Digest `json:"inputs,omitempty"`
	SettingsHash Digest            `json:"settings_hash,omitempty"`
}

// Validate checks that id has a valid scope, producer name, producer hash, and input digests.
func (id Identity) Validate() error {
	if !ValidScope(id.Scope) {
		return fmt.Errorf("invalid identity scope %q", id.Scope)
	}
	if strings.TrimSpace(id.Producer) == "" {
		return errors.New("identity missing producer name")
	}
	if !id.ProducerHash.Valid() {
		return fmt.Errorf("identity for %q has invalid producer hash %q", id.Producer, id.ProducerHash)
	}
	for k, d := range id.Inputs {
		if k == "" {
			return fmt.Errorf("identity for %q has empty input key", id.Producer)
		}
		if !d.Valid() {
			return fmt.Errorf("identity for %q input %q has invalid digest %q", id.Producer, k, d)
		}
	}
	if id.SettingsHash != "" && !id.SettingsHash.Valid() {
		return fmt.Errorf("identity for %q has invalid settings hash %q", id.Producer, id.SettingsHash)
	}
	return nil
}

// Key computes the deterministic SHA-256 cache key for this Identity.
func (id Identity) Key() Digest {
	raw, _ := json.Marshal(id)
	return DigestBytes(raw)
}

// ArtifactKind identifies what payload an Artifact carries.
type ArtifactKind string

const (
	ArtifactBlob      ArtifactKind = "blob"
	ArtifactTree      ArtifactKind = "tree"
	ArtifactDelta     ArtifactKind = "delta"
	ArtifactInventory ArtifactKind = "inventory"
	ArtifactReceipt   ArtifactKind = "receipt"
)

// Artifact is a content-addressed output returned by a producer.
type Artifact struct {
	Name      string         `json:"name"`
	Kind      ArtifactKind   `json:"kind"`
	Scope     Scope          `json:"scope,omitempty"`
	Digest    Digest         `json:"digest,omitempty"`
	Size      int64          `json:"size,omitempty"`
	Path      string         `json:"path,omitempty"`
	Tree      *Tree          `json:"tree,omitempty"`
	Delta     *delta.Delta   `json:"delta,omitempty"`
	Inventory *Inventory     `json:"inventory,omitempty"`
	Identity  Identity       `json:"identity,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
}

// Validate checks structural invariants on a.
func (a Artifact) Validate() error {
	if a.Name == "" {
		return errors.New("artifact missing name")
	}
	if a.Digest != "" && !a.Digest.Valid() {
		return fmt.Errorf("artifact %q: invalid digest %q", a.Name, a.Digest)
	}
	if a.Scope != "" && !ValidScope(a.Scope) {
		return fmt.Errorf("artifact %q: invalid scope %q", a.Name, a.Scope)
	}
	if a.Tree != nil {
		if err := a.Tree.Validate(); err != nil {
			return fmt.Errorf("artifact %q tree: %w", a.Name, err)
		}
	}
	if a.Delta != nil {
		if err := a.Delta.Validate(); err != nil {
			return fmt.Errorf("artifact %q delta: %w", a.Name, err)
		}
	}
	if a.Inventory != nil {
		if err := a.Inventory.Validate(); err != nil {
			return fmt.Errorf("artifact %q inventory: %w", a.Name, err)
		}
	}
	return nil
}
