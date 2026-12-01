package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsIndexMemoryJob(t *testing.T) {
	switch os.Args[len(os.Args)-1] {
	case "index-memory-protected":
		if err := protectIndexMemory(); err != nil {
			t.Fatal(err)
		}
		requireWindowsIndexMemoryJob(t)
		runWindowsIndexMemoryChild(t, "index-memory-descendant")
	case "index-memory-descendant":
		requireWindowsIndexMemoryJob(t)
	default:
		runWindowsIndexMemoryChild(t, "index-memory-protected")
	}
}

func runWindowsIndexMemoryChild(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsIndexMemoryJob$", "--", mode)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", mode, err, output)
	}
}

func requireWindowsIndexMemoryJob(t *testing.T) {
	t.Helper()
	// A null job handle queries the current process's immediate job.
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		t.Fatal(err)
	}
	flags := limits.BasicLimitInformation.LimitFlags
	if flags&windows.JOB_OBJECT_LIMIT_JOB_MEMORY == 0 || limits.JobMemoryLimit != maxIndexMemoryBytes {
		t.Fatalf("job flags %#x and memory limit %d do not enforce an aggregate %d-byte limit", flags, limits.JobMemoryLimit, maxIndexMemoryBytes)
	}
	if flags&(windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK|windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK) != 0 {
		t.Fatalf("job flags %#x permit breakaway", flags)
	}
}
