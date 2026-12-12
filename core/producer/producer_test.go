package producer

import (
	"context"
	"testing"

	"github.com/lythka/hao/core/artifact"
)

func TestRegistryRegisterLookupAndStamps(t *testing.T) {
	reg := NewRegistry()
	called := false
	p := NewFunc(Spec{
		Name:         OpKernelLink,
		Family:       "kernel",
		Package:      "internal/image/step/kernel",
		Reads:        []string{"system", "hook"},
		Writes:       []string{"preboot"},
		HookRecipes:  []string{"darwin27-kernel"},
		StageRecipes: []string{"darwin27-kernel"},
	}, func(ctx context.Context, req Request) (Result, error) {
		called = true
		return Result{Lines: []string{"linked"}}, nil
	})
	reg.MustRegister(p)

	if !reg.HasHook("darwin27-kernel") || !reg.NeedsStage("darwin27-kernel") {
		t.Fatal("hook/stage metadata not indexed")
	}
	op, ok := reg.HookOp("darwin27-kernel")
	if !ok || op != OpKernelLink {
		t.Fatalf("HookOp: %q %v", op, ok)
	}
	res, err := reg.Run(context.Background(), op, Request{})
	if err != nil || !called || len(res.Lines) != 1 || res.Lines[0] != "linked" {
		t.Fatalf("Run: %+v %v", res, err)
	}

	stamp := string(artifact.DigestBytes([]byte("kernel-pkg-v1")))
	reg.SetStamps(map[string]string{"internal/image/step/kernel": stamp})
	got, ok := reg.Identity(OpKernelLink)
	if !ok || string(got) != stamp {
		t.Fatalf("Identity = %q %v, want %q", got, ok, stamp)
	}
}

func TestSingleDispatchOwner(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(NewFunc(Spec{Name: "first", HookRecipes: []string{"h"}, PostRecipes: []string{"p"}, Rows: []string{"r"}}, nil))
	for _, spec := range []Spec{
		{Name: "first"},
		{Name: "second", HookRecipes: []string{"h"}},
		{Name: "second", PostRecipes: []string{"p"}},
		{Name: "second", HookRecipes: []string{"fresh"}, Rows: []string{"r"}},
	} {
		if err := reg.Register(NewFunc(spec, nil)); err == nil {
			t.Errorf("accepted conflicting registration %+v", spec)
		}
	}
	if len(reg.All()) != 1 || reg.HasHook("fresh") {
		t.Fatal("failed registration left a partial entry")
	}
}
