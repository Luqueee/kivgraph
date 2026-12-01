package main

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

	for _, mode := range []string{"create", "inherit", "refuse"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"--user", "--scope", "--quiet", "--slice=" + slice}
			switch mode {
			case "inherit":
				args = append(args, "-p", "OOMPolicy=kill")
			case "refuse":
				args = append(args, "-p", "MemoryMax=64M")
			}
			args = append(args, "--", os.Args[0], "-test.run=^TestIndexLinuxMemoryLive$", "--", mode)
			out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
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
	guardErr := protectIndexMemory()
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
	if guardErr != nil {
		t.Fatal(guardErr)
	}
	if mode == "create" {
		if !strings.HasPrefix(filepath.Base(after.path), "kivgraph-index-") || filepath.Dir(after.path) != filepath.Dir(before.path) {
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
