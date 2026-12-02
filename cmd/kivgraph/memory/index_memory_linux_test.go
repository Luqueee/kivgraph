package memory

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIndexScopeMigrationPreservesIOLimits(t *testing.T) {
	dir := t.TempDir()
	if err := checkIndexScopeMigration(dir); err != nil {
		t.Fatalf("absent io.max: %v", err)
	}
	for _, test := range []struct {
		value string
		ok    bool
	}{
		{"8:0 rbps=max wbps=1024", false},
		{"8:0 invalid", false},
		{"8:0", false},
		{"8:0 rbps=max wbps=max\n8:1 riops=max wiops=max", true},
		{"", true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "io.max"), []byte(test.value), 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkIndexScopeMigration(dir)
		if (err == nil) != test.ok || err != nil && !strings.Contains(err.Error(), "io.max") {
			t.Errorf("io.max %q: error = %v, want accepted=%v", test.value, err, test.ok)
		}
	}
}

func TestIndexLinuxMemoryOOMHierarchy(t *testing.T) {
	root := t.TempDir()
	put := func(path, name, value string) {
		t.Helper()
		dir := filepath.Join(root, path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("/parent", "memory.max", "536870912")
	put("/parent", "memory.swap.max", "0")
	put("/parent", "memory.oom.group", "1")
	put("/parent/index", "memory.max", "268435456")
	g := indexCgroup{root: "/", mount: root, path: "/parent/index"}
	limit, noSwap, grouped, err := g.memory()
	if err != nil || limit != 268435456 || !noSwap || grouped {
		t.Fatalf("child limit can OOM below parent group: limit=%d noSwap=%v grouped=%v error=%v", limit, noSwap, grouped, err)
	}
	put("/parent/index", "memory.oom.group", "1")
	limit, noSwap, grouped, err = g.memory()
	if err != nil || limit != 268435456 || !noSwap || !grouped {
		t.Fatalf("child grouping should cover both OOM domains: limit=%d noSwap=%v grouped=%v error=%v", limit, noSwap, grouped, err)
	}
}

func TestExclusiveOOMGroups(t *testing.T) {
	root := t.TempDir()
	put := func(path, name, value string) {
		t.Helper()
		dir := filepath.Join(root, path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("/parent", "memory.oom.group", "1")
	put("/parent", "cgroup.procs", "")
	put("/parent/index", "memory.oom.group", "1")
	put("/parent/index", "cgroup.procs", "101\n")
	put("/parent/sibling", "cgroup.procs", "202\n")
	g := indexCgroup{root: "/", mount: root, path: "/parent/index"}
	if err := g.exclusiveOOMGroups("101"); err == nil || !strings.Contains(err.Error(), "202") {
		t.Fatalf("shared ancestor: error = %v, want the other PID", err)
	}
	put("/parent/sibling", "cgroup.procs", "")
	if err := g.exclusiveOOMGroups("101"); err != nil {
		t.Fatalf("dedicated group: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "parent", "sibling", "cgroup.procs")); err != nil {
		t.Fatal(err)
	}
	if err := g.exclusiveOOMGroups("101"); err == nil {
		t.Fatal("unreadable group membership must not be accepted")
	}
}

// Run explicitly on a host with a local systemd user manager. Only test helpers
// enter the test slice; it is capped before either of them executes the test binary.
func TestIndexLinuxMemoryLive(t *testing.T) {
	const env = "KIVGRAPH_TEST_LINUX_MEMORY_LIVE"
	if os.Getenv(env) != "1" {
		t.Skip("set " + env + "=1 to test real Linux cgroups and the systemd user manager")
	}
	if n := len(os.Args); n >= 4 && os.Args[n-2] == "--" {
		checkLiveIndexCgroup(t, os.Args[n-1])
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	slice := "kivgraphmemorytest" + rand.Text() + ".slice"
	output, err := exec.CommandContext(ctx, "busctl", "--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager",
		"StartTransientUnit", "ssa(sv)a(sa(sv))", slice, "fail", "3", "MemoryMax", "t", "134217728", "MemorySwapMax", "t", "0", "CollectMode", "s", "inactive-or-failed", "0").CombinedOutput()
	if err != nil {
		t.Fatalf("start test slice: %v: %s", err, output)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "systemctl", "--user", "stop", slice).CombinedOutput(); err != nil {
			t.Errorf("stop test slice: %v: %s", err, out)
		}
	})

	for _, mode := range []string{"create", "inherit", "refuse", "shared", "tasks-error", "tasks-mismatch"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"--user", "--scope", "--quiet", "--slice=" + slice}
			switch mode {
			case "inherit", "shared":
				args = append(args, "-p", "OOMPolicy=kill")
			case "create":
				args = append(args, "-p", "OOMPolicy=continue")
			case "refuse":
				args = append(args, "-p", "OOMPolicy=continue", "-p", "MemoryMax=64M")
			case "tasks-error", "tasks-mismatch":
				args = append(args, "-p", "OOMPolicy=continue", "-p", "TasksMax=65536")
			}
			args = append(args, "--")
			if mode == "shared" {
				args = append(args, "sh", "-c", `"$@"; status=$?; exit "$status"`, "sh")
			}
			args = append(args, os.Args[0], "-test.run=^TestIndexLinuxMemoryLive$", "--", mode)
			cmd := exec.CommandContext(ctx, "systemd-run", args...)
			if mode == "tasks-error" || mode == "tasks-mismatch" {
				realBus, err := exec.LookPath("busctl")
				if err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				reply := `echo 't 42'`
				if mode == "tasks-error" {
					reply = `echo 'simulated bus failure' >&2; exit 1`
				}
				script := fmt.Sprintf("#!/bin/sh\nif [ \"$2\" = get-property ]; then %s; exit; fi\nexec %q \"$@\"\n", reply, realBus)
				if err := os.WriteFile(filepath.Join(dir, "busctl"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run isolated index helper: %v: %s", err, out)
			}
			if mode == "create" {
				_, rest, found := strings.Cut(string(out), "index-cgroup=")
				if !found {
					t.Fatalf("missing created cgroup in helper output: %s", out)
				}
				dir, _, _ := strings.Cut(rest, "\n")
				deadline := time.Now().Add(2 * time.Second)
				for {
					_, err := os.Stat(dir)
					if os.IsNotExist(err) {
						break
					}
					if err != nil || time.Now().After(deadline) {
						t.Fatalf("empty index scope was not collected: %s: %v", dir, err)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
}

func checkLiveIndexCgroup(t *testing.T, mode string) {
	t.Helper()
	before, err := currentIndexCgroup()
	if err != nil {
		t.Fatal(err)
	}
	guardErr := Protect()
	after, err := currentIndexCgroup()
	if err != nil {
		t.Fatal(err)
	}
	if mode == "refuse" {
		if guardErr == nil || !strings.Contains(guardErr.Error(), "cannot leave source cgroup with memory.max=") || after.path != before.path {
			t.Fatalf("index helper did not refuse to leave its constrained scope: %s -> %s: %v", before.path, after.path, guardErr)
		}
		return
	}
	if mode == "shared" {
		if guardErr == nil || !strings.Contains(guardErr.Error(), "contains another process") || after.path != before.path {
			t.Fatalf("index helper accepted a shared OOM group: %s -> %s: %v", before.path, after.path, guardErr)
		}
		return
	}
	if mode == "tasks-error" || mode == "tasks-mismatch" {
		want := "cannot leave source cgroup with pids.max="
		if mode == "tasks-error" {
			want = "query systemd DefaultTasksMax:"
		}
		if guardErr == nil || !strings.Contains(guardErr.Error(), want) || after.path != before.path {
			t.Fatalf("index helper: %s -> %s: %v, want %q", before.path, after.path, guardErr, want)
		}
		return
	}
	if guardErr != nil {
		t.Fatal(guardErr)
	}
	if mode == "create" {
		if after.path == before.path || filepath.Dir(after.path) != filepath.Dir(before.path) {
			t.Fatalf("index helper did not enter a new scope in the same constrained slice: %s -> %s", before.path, after.path)
		}
		fmt.Println("index-cgroup=" + after.dir(after.path))
	} else if after.path != before.path {
		t.Fatalf("index helper left its already-safe cgroup: %s -> %s", before.path, after.path)
	}
	limit, noSwap, grouped, err := after.memory()
	if err != nil || limit != 134217728 || !noSwap || !grouped {
		t.Fatalf("index helper: limit=%d noSwap=%v grouped=%v error=%v", limit, noSwap, grouped, err)
	}
	out, err := exec.CommandContext(t.Context(), "cat", "/proc/self/cgroup").Output()
	if err != nil || !strings.Contains(string(out), "0::"+after.path+"\n") {
		t.Fatalf("subprocess is not in the protected cgroup %s: %q, %v", after.path, out, err)
	}
}
