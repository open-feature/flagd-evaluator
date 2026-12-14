package evaluator

import "testing"

// TestReleaseAfterCompile checks that a cold compilation returns its garbage
// to the OS once and a compilation cache hit does not (#324).
func TestReleaseAfterCompile(t *testing.T) {
	if err := pinShared(); err != nil { // the shared cache is warm from here
		t.Fatal(err)
	}
	calls := 0
	orig := releaseMemory
	releaseMemory = func() { calls++ }
	t.Cleanup(func() { releaseMemory = orig })

	hit, err := NewFlagEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	hit.Close()
	if calls != 0 {
		t.Fatalf("a cache hit released memory %d times, want 0", calls)
	}

	cold, err := NewFlagEvaluator(WithoutCompilationCache())
	if err != nil {
		t.Fatal(err)
	}
	cold.Close()
	if calls != 1 {
		t.Fatalf("a cold compilation released memory %d times, want 1", calls)
	}
}
