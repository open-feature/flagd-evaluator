// Command flagd-evaluator-precompile fills a wazero compilation cache
// directory with the compiled flagd-evaluator WASM modules, so no process
// pays the cold compile (about a second) at start-up. Run it at build time and
// ship the directory; see PRECOMPILE.md.
//
//	flagd-evaluator-precompile -dir /opt/flagd-cache
//	flagd-evaluator-precompile -dir /opt/flagd-cache -validator=false
//
// The entries are keyed by the wazero version, the OS, the architecture and
// the CPU features of the machine that runs this command. It works on amd64
// and arm64 only: elsewhere wazero interprets the modules and has nothing to
// cache.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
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
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Errorf("%s is not supported: wazero compiles to machine code on amd64 and arm64 only, so there is nothing to cache", runtime.GOARCH)
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}

	start := time.Now()
	if err := compileInto(*dir, *validator); err != nil {
		return err
	}
	took := time.Since(start)

	// A failing cache only costs time: the evaluator falls back to the
	// in-memory cache and succeeds. The entries' names are the module's
	// content and this CPU's features, so a scratch run into an empty
	// directory names the ones this run needs; each must be in dir, whatever
	// else (old versions, other CPUs) the directory holds.
	scratch, err := os.MkdirTemp("", "flagd-precompile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := compileInto(scratch, *validator); err != nil {
		return err
	}
	want, err := list(scratch)
	if err != nil {
		return err
	}
	if len(want) == 0 {
		return fmt.Errorf("wazero wrote no cache entries on this platform")
	}
	have, err := list(*dir)
	if err != nil {
		return err
	}
	var missing []string
	for name := range want {
		if have[name] == 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("%d cache entries missing in %s, the cache was not written (read-only or full directory?): %s", len(missing), *dir, strings.Join(missing, ", "))
	}
	fmt.Fprintf(out, "modules ready in %s (about a second when compiled, tens of milliseconds when the directory already held them)\n", took.Round(time.Millisecond))
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(out, "%s (%.1f MiB)\n", name, float64(have[name])/(1<<20))
	}
	return nil
}

// compileInto creates an evaluator on a compilation cache in dir, which
// compiles the modules it needs into the cache, and closes both. The
// validator module is compiled by ValidationStrict, not by ValidationOff.
func compileInto(dir string, validator bool) error {
	ctx := context.Background()
	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		return err
	}
	defer cache.Close(ctx)
	mode := evaluator.ValidationOff
	if validator {
		mode = evaluator.ValidationStrict
	}
	e, err := evaluator.NewFlagEvaluator(
		evaluator.WithCompilationCache(cache),
		evaluator.WithValidationMode(mode),
	)
	if err != nil {
		return err
	}
	e.Close()
	return nil
}

// list returns the cache entries under dir by path relative to dir, with
// their sizes. Temporary files of an interrupted write are not entries.
func list(dir string) (map[string]int64, error) {
	files := map[string]int64{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".tmp") {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		files[rel] = info.Size()
		return nil
	})
	return files, err
}
