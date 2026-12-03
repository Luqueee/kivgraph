package memory

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Protect enforces the index process tree's memory budget.
func Protect() error {
	if err := protectLinuxIndexMemory(); err != nil {
		return fmt.Errorf("%w; run in a cgroup v2 with memory.max <= 2 GiB, memory.swap.max=0, and memory.oom.group=1 (for example: systemd-run --user --scope -p MemoryMax=2G -p MemorySwapMax=0 -p OOMPolicy=kill -- kivgraph index ...)", err)
	}
	return nil
}

func protectLinuxIndexMemory() error {
	current, err := currentIndexCgroup()
	if err != nil {
		return err
	}
	adj, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(adj)) == "-1000" {
		return errors.New("indexing process is exempt from the kernel OOM killer; remove OOMScoreAdjust=-1000")
	}
	limit, noSwap, oomGroup, err := current.memory()
	if err != nil {
		return err
	}
	if limit <= maxIndexMemoryBytes && noSwap && oomGroup {
		if err := current.exclusiveOOMGroups(strconv.Itoa(os.Getpid())); err != nil {
			return err
		}
		return nil
	}

	limit = min(limit, maxIndexMemoryBytes)
	var host unix.Sysinfo_t
	if unix.Sysinfo(&host) == nil {
		limit = min(limit, uint64(host.Totalram)*uint64(host.Unit)/2)
	}
	// The kernel rounds memory.max to pages; never round the budget up.
	page := uint64(os.Getpagesize())
	limit -= limit % page
	if limit == 0 {
		return errors.New("not enough memory for an indexing scope")
	}
	return startLinuxIndexScope(current, limit)
}

type indexCgroup struct {
	root, mount, path string
}

func (g indexCgroup) dir(path string) string {
	return filepath.Join(g.mount, strings.TrimPrefix(path, g.root))
}

func indexCgroupContains(parent, path string) bool {
	return parent == "/" || parent == path || strings.HasPrefix(path, parent+"/")
}

func indexCgroupPath(pid string) (string, error) {
	raw, err := os.ReadFile("/proc/" + pid + "/cgroup")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok && filepath.IsAbs(path) && filepath.Clean(path) == path {
			return path, nil
		}
	}
	return "", errors.New("no usable cgroup v2 membership in /proc/" + pid + "/cgroup")
}

func currentIndexCgroup() (indexCgroup, error) {
	path, err := indexCgroupPath("self")
	if err != nil {
		return indexCgroup{}, err
	}
	mounts, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return indexCgroup{}, err
	}
	defer mounts.Close()
	var best indexCgroup
	escapes := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	pid := strconv.Itoa(os.Getpid())
	scan := bufio.NewScanner(mounts)
	for scan.Scan() {
		before, after, ok := strings.Cut(scan.Text(), " - ")
		if !ok || !strings.HasPrefix(after, "cgroup2 ") {
			continue
		}
		fields := strings.Fields(before)
		if len(fields) < 5 {
			continue
		}
		root := escapes.Replace(fields[3])
		if !indexCgroupContains(root, path) || best.root != "" && len(best.root) <= len(root) {
			continue
		}
		g := indexCgroup{root: root, mount: escapes.Replace(fields[4]), path: path}
		if indexCgroupHasPID(g.dir(path), pid) {
			best = g
		}
	}
	if err := scan.Err(); err != nil {
		return indexCgroup{}, err
	}
	if best.root == "" {
		return indexCgroup{}, fmt.Errorf("cannot verify process membership in cgroup v2 %q", path)
	}
	return best, nil
}

func indexCgroupHasPID(dir, pid string) bool {
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return false
	}
	file, err := os.Open(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		if scan.Text() == pid {
			return true
		}
	}
	return false
}

func readIndexCgroupSetting(dir, name string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(raw)), err
}

func (g indexCgroup) memory() (limit uint64, noSwap, oomGroup bool, err error) {
	limit = math.MaxUint64
	ungroupedLimit := false
	for path := g.path; ; path = filepath.Dir(path) {
		dir := g.dir(path)
		oom, err := readIndexCgroupSetting(dir, "memory.oom.group")
		if err != nil {
			return 0, false, false, err
		}
		oomGroup = oomGroup || oom == "1"
		ram, err := readIndexCgroupSetting(dir, "memory.max")
		if err != nil {
			return 0, false, false, err
		}
		if ram != "" && ram != "max" {
			value, err := strconv.ParseUint(ram, 10, 64)
			if err != nil {
				return 0, false, false, fmt.Errorf("invalid memory.max at %s: %w", dir, err)
			}
			limit = min(limit, value)
			// An OOM invoked here cannot kill members of a group above here.
			ungroupedLimit = ungroupedLimit || !oomGroup
		}
		swap, err := readIndexCgroupSetting(dir, "memory.swap.max")
		if err != nil {
			return 0, false, false, err
		}
		noSwap = noSwap || swap == "0"
		if path == g.root {
			return limit, noSwap, oomGroup && !ungroupedLimit, nil
		}
	}
}

// exclusiveOOMGroups refuses reuse when an OOM group also contains another process.
// shortcut: membership can change after this check; use launcher-owned isolation to eliminate that race.
func (g indexCgroup) exclusiveOOMGroups(pid string) error {
	for path := g.path; ; path = filepath.Dir(path) {
		dir := g.dir(path)
		group, err := readIndexCgroupSetting(dir, "memory.oom.group")
		if err != nil {
			return err
		}
		if group == "1" {
			err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() {
					return nil
				}
				data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
				if err != nil {
					return err
				}
				for _, member := range strings.Fields(string(data)) {
					if member != pid {
						return fmt.Errorf("OOM group %q contains another process %s", dir, member)
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("cannot safely reuse index memory limit: %w", err)
			}
		}
		if path == g.root {
			return nil
		}
	}
}

func startLinuxIndexScope(current indexCgroup, limit uint64) error {
	uid := strconv.Itoa(os.Getuid())
	userSlice := "/user.slice/user-" + uid + ".slice"
	manager := userSlice + "/user@" + uid + ".service"
	parent := filepath.Dir(current.path)
	slice := filepath.Base(parent)
	inManager := indexCgroupContains(manager, parent)
	switch {
	case current.root != "/":
		return errors.New("cannot relocate indexing from a cgroup with hidden ancestors")
	case parent == manager:
		slice = "-.slice"
	case inManager && strings.HasSuffix(slice, ".slice"):
	case parent == userSlice && strings.HasPrefix(filepath.Base(current.path), "session-") && strings.HasSuffix(current.path, ".scope"):
		slice = "app.slice"
		parent = manager + "/app.slice"
	default:
		return fmt.Errorf("cannot create an indexing scope without leaving cgroup %q", current.path)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bus := func(args ...string) (string, error) {
		output, err := exec.CommandContext(ctx, "busctl", append([]string{"--user"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(output)), err
	}
	pidReply, err := bus("call", "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetConnectionUnixProcessID", "s", "org.freedesktop.systemd1")
	if err != nil {
		return fmt.Errorf("contact systemd user manager: %w: %s", err, pidReply)
	}
	managerPID, ok := strings.CutPrefix(pidReply, "u ")
	if !ok || !indexCgroupHasPID(current.dir(manager+"/init.scope"), managerPID) {
		return errors.New("systemd user manager is not in the local cgroup/PID hierarchy")
	}

	if err := checkIndexScopeMigration(current.dir(current.path)); err != nil {
		return err
	}
	const service = "org.freedesktop.systemd1"
	const object = "/org/freedesktop/systemd1"
	const iface = "org.freedesktop.systemd1.Manager"
	oldTasks, err := readIndexCgroupSetting(current.dir(current.path), "pids.max")
	if err != nil {
		return err
	}
	if oldTasks != "" && oldTasks != "max" {
		// Ordinary user units get DefaultTasksMax even without any task policy.
		defaultTasks, err := bus("get-property", service, object, iface, "DefaultTasksMax")
		if err != nil {
			return fmt.Errorf("query systemd DefaultTasksMax: %w: %s", err, defaultTasks)
		}
		if !inManager || defaultTasks != "t "+oldTasks {
			return fmt.Errorf("cannot leave source cgroup with pids.max=%s", oldTasks)
		}
	} else {
		oldTasks = strconv.FormatUint(math.MaxUint64, 10)
	}

	name := "kivgraph-index-" + rand.Text() + ".scope"
	pid := strconv.Itoa(os.Getpid())
	output, err := bus("call", service, object, iface, "StartTransientUnit", "ssa(sv)a(sa(sv))", name, "fail", "7",
		"Slice", "s", slice,
		"PIDs", "au", "1", pid,
		"MemoryMax", "t", strconv.FormatUint(limit, 10),
		"MemorySwapMax", "t", "0",
		"OOMPolicy", "s", "kill",
		"TasksMax", "t", oldTasks,
		"CollectMode", "s", "inactive-or-failed", "0")
	if err != nil {
		return fmt.Errorf("start systemd index scope: %w: %s", err, output)
	}

	want := filepath.Join(parent, name)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		path, err := indexCgroupPath("self")
		if err != nil {
			return err
		}
		if path == want {
			break
		}
		if path != current.path {
			return fmt.Errorf("systemd index scope moved process to unexpected cgroup %q", path)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("systemd did not attach the indexing process to %q: %w", want, ctx.Err())
		case <-ticker.C:
		}
	}

	dir := current.dir(want)
	if !indexCgroupHasPID(dir, pid) {
		return fmt.Errorf("cannot verify membership in new cgroup %q", want)
	}
	for _, setting := range [][2]string{{"memory.max", strconv.FormatUint(limit, 10)}, {"memory.swap.max", "0"}, {"memory.oom.group", "1"}} {
		got, err := readIndexCgroupSetting(dir, setting[0])
		if err != nil {
			return err
		}
		if got != setting[1] {
			return fmt.Errorf("index scope %s is %q, want %q", setting[0], got, setting[1])
		}
	}
	return nil
}

func checkIndexScopeMigration(dir string) error {
	// The new scope keeps all ancestor limits. Do not silently drop a limit on
	// the source unit itself, which the new scope cannot stay underneath.
	for _, setting := range [][2]string{
		{"memory.max", "max"}, {"memory.high", "max"}, {"memory.swap.max", "max"},
		{"memory.swap.high", "max"}, {"memory.zswap.max", "max"},
		{"memory.min", "0"}, {"memory.low", "0"}, {"memory.oom.group", "0"},
		{"cpu.max", "max"}, {"cpu.weight", "100"}, {"cpu.idle", "0"},
		{"cpu.uclamp.min", "0.00"}, {"cpu.uclamp.max", "max"}, {"cpuset.cpus", ""}, {"cpuset.mems", ""},
	} {
		got, err := readIndexCgroupSetting(dir, setting[0])
		if err != nil {
			return err
		}
		if setting[0] == "cpu.max" {
			got, _, _ = strings.Cut(got, " ")
		}
		if got != "" && got != setting[1] {
			return fmt.Errorf("cannot leave source cgroup with %s=%s", setting[0], got)
		}
	}
	ioLimit, err := readIndexCgroupSetting(dir, "io.max")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(ioLimit, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return fmt.Errorf("cannot leave source cgroup with io.max=%s", line)
		}
		for _, setting := range fields[1:] {
			key, value, ok := strings.Cut(setting, "=")
			if !ok || key == "" || value != "max" {
				return fmt.Errorf("cannot leave source cgroup with io.max=%s", line)
			}
		}
	}
	return nil
}
