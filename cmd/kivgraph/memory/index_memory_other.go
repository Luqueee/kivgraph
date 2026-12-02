//go:build !linux && !windows

package memory

import (
	"fmt"
	"runtime"
)

// Protect enforces the index process tree's memory budget.
func Protect() error {
	return fmt.Errorf("%s has no supported hard memory limit for an indexing process tree; index on Linux or Windows instead", runtime.GOOS)
}
