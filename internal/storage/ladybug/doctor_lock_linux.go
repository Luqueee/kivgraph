//go:build ladybug && cgo && linux

package ladybug

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

func externalStorageLocks(path string) ([]int, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, true, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, true, errors.New("database stat has no Linux inode data")
	}
	data, err := os.ReadFile("/proc/locks")
	if err != nil {
		if os.IsNotExist(err) || os.IsPermission(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	identity := linuxLockIdentity(uint64(stat.Dev), stat.Ino)
	pids := parseExternalLockPIDs(string(data), identity, os.Getpid(), func(pid int, identity string) bool {
		return linuxPIDHoldsLock(info, pid, identity)
	})
	return pids, true, nil
}

func linuxLockIdentity(device, inode uint64) string {
	major := ((device & 0x00000000000fff00) >> 8) | ((device & 0xfffff00000000000) >> 32)
	minor := (device & 0x00000000000000ff) | ((device & 0x00000ffffff00000) >> 12)
	return fmt.Sprintf("%02x:%02x:%d", major, minor, inode)
}

func parseExternalLockPIDs(data, identity string, currentPID int, confirm func(int, string) bool) []int {
	inode := identity[strings.LastIndexByte(identity, ':'):]
	seen := make(map[int]struct{})
	for line := range strings.SplitSeq(data, "\n") {
		pid, locked := linuxLockOwner(line)
		if pid <= 0 || pid == currentPID {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		if locked == identity || strings.HasSuffix(locked, inode) && confirm(pid, locked) {
			seen[pid] = struct{}{}
		}
	}
	pids := make([]int, 0, len(seen))
	for pid := range seen {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}

func linuxLockOwner(line string) (int, string) {
	fields := strings.Fields(line)
	// Blocked requests have an extra "->" field and do not hold a lock.
	if len(fields) != 8 {
		return 0, ""
	}
	pid, _ := strconv.Atoi(fields[4])
	return pid, fields[5]
}

func linuxPIDHoldsLock(info os.FileInfo, pid int, identity string) bool {
	// Btrfs stat reports a subvolume device, but /proc/locks uses the superblock
	// device. Confirm both the file and the lock: inodes can repeat across subvolumes.
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	entries, err := os.ReadDir(filepath.Join(proc, "fd"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		fd, err := os.Stat(filepath.Join(proc, "fd", entry.Name()))
		if err != nil || !os.SameFile(info, fd) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(proc, "fdinfo", entry.Name()))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if row, ok := strings.CutPrefix(line, "lock:"); ok {
				if owner, locked := linuxLockOwner(row); owner == pid && locked == identity {
					return true
				}
			}
		}
	}
	return false
}
