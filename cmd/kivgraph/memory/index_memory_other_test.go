//go:build !linux && !windows

package memory

import (
	"fmt"
	"runtime"
	"testing"
)

func TestProtectUnsupportedPlatform(t *testing.T) {
	want := fmt.Sprintf("%s has no supported hard memory limit for an indexing process tree; index on Linux or Windows instead", runtime.GOOS)
	if err := Protect(); err == nil || err.Error() != want {
		t.Fatalf("Protect() = %v, want %q", err, want)
	}
}
