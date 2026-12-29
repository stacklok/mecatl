package memory

import "github.com/stacklok/mecatl/engine/prompt"

// Compile-time assertions that *Store satisfies the prompt-defined
// MemoryIndexSource and OperatorProfileSource ports.
var (
	_ prompt.MemoryIndexSource     = (*Store)(nil)
	_ prompt.OperatorProfileSource = (*Store)(nil)
)
