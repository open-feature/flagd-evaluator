package evaluator

import (
	"context"
	"fmt"
	"time"

	"github.com/tetratelabs/wazero"
)

// registerHostFunctions registers the host functions the WASM module imports:
// only host::get_current_time_unix_seconds (see HOST_FUNCTIONS.md).
func registerHostFunctions(ctx context.Context, r wazero.Runtime) error {
	_, err := r.NewHostModuleBuilder("host").
		NewFunctionBuilder().
		WithFunc(func() int64 {
			return time.Now().Unix()
		}).
		Export("get_current_time_unix_seconds").
		Instantiate(ctx)
	if err != nil {
		return fmt.Errorf("failed to instantiate host module: %w", err)
	}
	return nil
}
