//go:build !linux && !windows

package main

import (
	"fmt"
	"runtime"
)

func protectIndexMemory() error {
	return fmt.Errorf("%s has no supported hard memory limit for an indexing process tree; index on Linux or Windows instead", runtime.GOOS)
}
