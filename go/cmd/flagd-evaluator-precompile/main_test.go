package main

import (
	"bytes"
	"context"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

func entries(t *testing.T, dir string) map[string]time.Time {
	t.Helper()
	m := map[string]time.Time{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		m[p] = info.ModTime()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// An evaluator on the filled directory reads both modules from it: no entry
// is written again.
func TestPrecompileFillsCacheAnEvaluatorHits(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"-dir", dir}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	before := entries(t, dir)
	if len(before) != 2 {
		t.Fatalf("want 2 entries (evaluator, validator), got %d", len(before))
	}

	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close(context.Background())
	e, err := evaluator.NewFlagEvaluator(evaluator.WithCompilationCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	after := entries(t, dir)
	if len(after) != len(before) {
		t.Fatalf("entries: %d before, %d after", len(before), len(after))
	}
	for p, mod := range before {
		if !after[p].Equal(mod) {
			t.Fatalf("%s was written again: not a cache hit", p)
		}
	}
}

func TestPrecompileWithoutValidator(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"-dir", dir, "-validator=false"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if n := len(entries(t, dir)); n != 1 {
		t.Fatalf("want 1 entry (evaluator only), got %d", n)
	}
}

func TestPrecompileRequiresDir(t *testing.T) {
	if err := run(nil, &bytes.Buffer{}); err == nil {
		t.Fatal("expected an error without -dir")
	}
}
