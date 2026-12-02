package memory

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Protect enforces the index process tree's memory budget.
func Protect() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create Windows job for index memory limit: %w", err)
	}

	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_JOB_MEMORY | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	limits.JobMemoryLimit = maxIndexMemoryBytes
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("set Windows job memory limit to %d bytes: %w", maxIndexMemoryBytes, err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("assign index process to its Windows memory-limit job (if the launcher restricts nested jobs, run kivgraph from a standalone terminal): %w", err)
	}
	// Keep the non-inheritable handle open until process exit, when Windows kills any remaining job members.
	return nil
}
