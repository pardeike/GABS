package process

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// findWindowsProcessesByName reads the process table in-process: starting
// tasklist for each scan costs 100 ms or more, and far more on a busy PC. The
// name must match the whole image name, including case and any ".exe".
func findWindowsProcessesByName(ctx context.Context, name string) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A path or an inner wildcard is a config mistake. Report a failed scan, so
	// liveness says unknown instead of a false stopped.
	if base := strings.TrimSuffix(name, "*"); base == "" || strings.ContainsAny(base, `\*`) {
		return nil, fmt.Errorf("%q is not a process name", name)
	}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(snapshot)

	var pids []int
	entry := syscall.ProcessEntry32{Size: uint32(unsafe.Sizeof(syscall.ProcessEntry32{}))}
	for err = syscall.Process32First(snapshot, &entry); err == nil; err = syscall.Process32Next(snapshot, &entry) {
		if syscall.UTF16ToString(entry.ExeFile[:]) == name {
			pids = append(pids, int(entry.ProcessID))
		}
	}
	if err != syscall.ERROR_NO_MORE_FILES {
		return nil, err
	}
	return pids, nil
}
