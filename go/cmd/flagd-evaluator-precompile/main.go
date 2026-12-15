// Command flagd-evaluator-precompile fills a wazero compilation cache
// directory with the compiled flagd-evaluator WASM modules, so no process
// pays the cold compile (about a second) at start-up. Run it at build time and
// ship the directory; see PRECOMPILE.md.
//
//	flagd-evaluator-precompile -dir /opt/flagd-cache
//	flagd-evaluator-precompile -dir /opt/flagd-cache -validator=false
//
// The entries are keyed by the wazero version, the OS, the architecture and
// the CPU features of the machine that runs this command.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/tetratelabs/wazero"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "flagd-evaluator-precompile:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("flagd-evaluator-precompile", flag.ContinueOnError)
	dir := flags.String("dir", "", "compilation cache directory to fill (created with mode 0700 if missing)")
	validator := flags.Bool("validator", true, "also compile the validator module (needed by ValidationStrict and ValidationPermissive)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return fmt.Errorf("-dir is required")
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}

	ctx := context.Background()
	cache, err := wazero.NewCompilationCacheWithDir(*dir)
	if err != nil {
		return err
	}
	// Strict compiles both modules in NewFlagEvaluator; Off only the evaluator.
	mode := evaluator.ValidationOff
	if *validator {
		mode = evaluator.ValidationStrict
	}
	start := time.Now()
	e, err := evaluator.NewFlagEvaluator(
		evaluator.WithCompilationCache(cache),
		evaluator.WithValidationMode(mode),
	)
	if err != nil {
		cache.Close(ctx)
		return err
	}
	took := time.Since(start)
	e.Close()
	if err := cache.Close(ctx); err != nil {
		return err
	}

	// A failing cache only costs time: the evaluator falls back to the
	// in-memory one and succeeds. Check that entries were written.
	entries, err := list(*dir)
	if err != nil {
		return err
	}
	want := 1
	if *validator {
		want = 2
	}
	if len(entries) < want {
		return fmt.Errorf("expected %d cache entries in %s, found %d: the cache was not written (read-only or full directory?)", want, *dir, len(entries))
	}
	fmt.Fprintf(out, "modules ready in %s (about a second when compiled, tens of milliseconds when the directory already held them)\n", took.Round(time.Millisecond))
	for _, e := range entries {
		fmt.Fprintln(out, e)
	}
	return nil
}

// list returns "path (size)" for every file under dir, sorted.
func list(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		files = append(files, fmt.Sprintf("%s (%.1f MiB)", rel, float64(info.Size())/(1<<20)))
		return nil
	})
	sort.Strings(files)
	return files, err
}
