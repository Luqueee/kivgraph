package release_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallPathConsent(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("interactive installer fixture requires Linux amd64")
	}
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script is needed to provide a controlling terminal")
	}
	base := t.TempDir()
	bundle := filepath.Join(base, "kivgraph-linux-amd64")
	if err := os.MkdirAll(filepath.Join(bundle, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	var sums strings.Builder
	for _, name := range []string{"kivgraph", "kivgraph-ts-worker"} {
		body := []byte("#!/bin/sh\nprintf '1.2.3\\n'\n")
		if err := os.WriteFile(filepath.Join(bundle, "bin", name), body, 0o755); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%x  bin/%s\n", sha256.Sum256(body), name)
	}
	if err := os.WriteFile(filepath.Join(bundle, "SHA256SUMS"), []byte(sums.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(base, "kivgraph-linux-amd64.tar.gz")
	cmd := exec.Command("tar", "-czf", archive, "-C", base, filepath.Base(bundle))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating fixture: %v: %s", err, output)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "SHA256SUMS"), []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(data), filepath.Base(archive))), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(base, "fake-bin")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	curl := "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n  case \"$1\" in --output) dest=$2; shift 2;; *) url=$1; shift;; esac\ndone\ncp \"$FIXTURE/${url##*/}\" \"$dest\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "curl"), []byte(curl), 0o700); err != nil {
		t.Fatal(err)
	}
	installer, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, shell, answer   string
		interactive, accepted bool
	}{
		{"noninteractive", "bash", "y\n", false, false},
		{"colon", "bash", "y\n", true, false},
		{"refused", "bash", "n\n", true, false},
		{"accepted", "bash", "y\n", true, true},
		{"zsh", "zsh", "y\n", true, true},
		{"fish", "fish", "y\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(base, tc.name)
			bin := filepath.Join(home, "bin '$(touch injected)")
			if tc.name == "colon" {
				bin += ":other"
			}
			profile := filepath.Join(home, ".bashrc")
			if tc.shell == "zsh" {
				profile = filepath.Join(home, ".zshrc")
			} else if tc.shell == "fish" {
				profile = filepath.Join(home, ".config", "fish", "config.fish")
			}
			env := append(os.Environ(),
				"HOME="+home, "SHELL=/bin/bash", "TEST_SHELL=/bin/"+tc.shell, "ZDOTDIR=", "XDG_CONFIG_HOME=",
				"PATH="+fakeBin+":"+os.Getenv("PATH"), "FIXTURE="+base,
				"KIVGRAPH_INSTALL_ROOT="+filepath.Join(home, "install"), "KIVGRAPH_BIN_DIR="+bin,
				"KIVGRAPH_CONFIGURE=0", "KIVGRAPH_TELEMETRY=0", "INSTALL_SCRIPT="+installer)
			run := func(interactive bool, answer string) string {
				t.Helper()
				var command *exec.Cmd
				if interactive {
					command = exec.Command("script", "-q", "-e", "-c", `env SHELL="$TEST_SHELL" bash "$INSTALL_SCRIPT"`, "/dev/null")
				} else {
					command = exec.Command("setsid", "env", "SHELL=/bin/"+tc.shell, "bash", installer)
				}
				command.Env = env
				command.Stdin = strings.NewReader(answer)
				output, err := command.CombinedOutput()
				if err != nil {
					t.Fatalf("installer failed: %v\n%s", err, output)
				}
				return string(output)
			}
			output := run(tc.interactive, tc.answer)
			if tc.name == "colon" {
				if !strings.Contains(output, "cannot be added to PATH") || strings.Contains(output, "to use kivgraph in this shell, run:") {
					t.Fatalf("incorrect instruction for colon in PATH: %s", output)
				}
			} else if !strings.Contains(output, "to use kivgraph in this shell, run:") {
				t.Fatalf("missing activation instruction: %s", output)
			}
			content, err := os.ReadFile(profile)
			if !tc.accepted {
				if !os.IsNotExist(err) {
					t.Fatalf("profile changed without consent: %q, %v", content, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			run(true, "y\n")
			again, err := os.ReadFile(profile)
			if err != nil || string(again) != string(content) {
				t.Fatalf("profile changed on reinstall: %q => %q (%v)", content, again, err)
			}
			if tc.shell == "bash" {
				check := exec.Command("bash", "-c", `. "$1"; printf '%s' "$PATH"`, "bash", profile)
				check.Env = append(os.Environ(), "PATH=/usr/bin:/bin")
				got, err := check.Output()
				if err != nil || string(got) != bin+":/usr/bin:/bin" {
					t.Fatalf("unsafe or incorrect PATH: %q, %v", got, err)
				}
			}
			if _, err := os.Stat("injected"); !os.IsNotExist(err) {
				t.Fatalf("profile executed path contents: %v", err)
			}
		})
	}
}

func TestUninstallRemovesOnlyTheManagedBundleAndLaunchers(t *testing.T) {
	installRoot, binDir, home := fakeInstallation(t)
	config := filepath.Join(home, ".config", "kivgraph", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	result := runUninstaller(t, home, installRoot, binDir, "--yes")
	if result.err != nil {
		t.Fatalf("uninstaller failed for installRoot=%q binDir=%q --yes: %v\n%s",
			installRoot, binDir, result.err, result.output)
	}
	for _, path := range []string{installRoot, filepath.Join(binDir, "kivgraph"), filepath.Join(binDir, "kivgraph-ts-worker")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("managed path %q still exists or could not be inspected: %v", path, err)
		}
	}
	if data, err := os.ReadFile(config); err != nil || string(data) != "keep me\n" {
		t.Errorf("uninstaller changed preserved configuration: data=%q err=%v", data, err)
	}
	if !strings.Contains(result.output, "configuration and graph state were preserved") {
		t.Errorf("uninstaller did not report preserved state:\n%s", result.output)
	}
}

func TestUninstallRefusesAnUnrelatedLauncher(t *testing.T) {
	installRoot, binDir, home := fakeInstallation(t)
	launcher := filepath.Join(binDir, "kivgraph")
	body := "#!/bin/sh\n# user-owned wrapper for " + filepath.Join(installRoot, "bin", "kivgraph") + "\necho user-owned\n"
	if err := os.WriteFile(launcher, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	result := runUninstaller(t, home, installRoot, binDir, "--yes")
	if result.err == nil {
		t.Fatal("uninstaller removed an unrelated launcher")
	}
	if !strings.Contains(result.output, "unrelated launcher") {
		t.Errorf("uninstaller gave no ownership error:\n%s", result.output)
	}
	if _, err := os.Stat(installRoot); err != nil {
		t.Errorf("uninstaller changed the bundle after refusing the launcher: %v", err)
	}
	if _, err := os.Stat(launcher); err != nil {
		t.Errorf("uninstaller changed the unrelated launcher: %v", err)
	}
}

func TestUninstallRefusesASymbolicLinkInstallationRoot(t *testing.T) {
	home := t.TempDir()
	target := t.TempDir()
	installRoot := filepath.Join(home, "link-to-install")
	if err := os.Symlink(target, installRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	binDir := filepath.Join(home, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}

	result := runUninstaller(t, home, installRoot, binDir, "--yes")
	if result.err == nil {
		t.Fatal("uninstaller followed a symbolic-link installation root")
	}
	if !strings.Contains(result.output, "symbolic-link installation root") {
		t.Errorf("uninstaller gave no symlink refusal:\n%s", result.output)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("uninstaller changed the symlink target: %v", err)
	}
}

func TestUninstallRequiresConfirmationWhenNonInteractive(t *testing.T) {
	installRoot, binDir, home := fakeInstallation(t)
	result := runUninstaller(t, home, installRoot, binDir)
	if result.err == nil {
		t.Fatal("uninstaller removed a bundle without confirmation")
	}
	if !strings.Contains(result.output, "confirmation required") {
		t.Errorf("uninstaller gave no non-interactive confirmation error:\n%s", result.output)
	}
	if _, err := os.Stat(installRoot); err != nil {
		t.Errorf("uninstaller changed the bundle without confirmation: %v", err)
	}
}

type commandResult struct {
	output string
	err    error
}

func runUninstaller(t *testing.T, home, installRoot, binDir string, arguments ...string) commandResult {
	t.Helper()
	script := filepath.Join("..", "..", "scripts", "uninstall.sh")
	command := exec.Command("bash", append([]string{script}, arguments...)...)
	command.Env = append(os.Environ(),
		"HOME="+home,
		"KIVGRAPH_INSTALL_ROOT="+installRoot,
		"KIVGRAPH_BIN_DIR="+binDir,
	)
	output, err := command.CombinedOutput()
	return commandResult{output: string(output), err: err}
}

func fakeInstallation(t *testing.T) (installRoot, binDir, home string) {
	t.Helper()
	base := t.TempDir()
	home = filepath.Join(base, "home")
	installRoot = filepath.Join(home, ".local", "opt", "kivgraph")
	binDir = filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(filepath.Join(installRoot, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installRoot, "manifest.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"kivgraph", "kivgraph-ts-worker"} {
		path := filepath.Join(installRoot, "bin", target)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		launcher := filepath.Join(binDir, target)
		body := "#!/usr/bin/env bash\n# Managed by the Kivgraph release installer.\nexec " + path + " \"$@\"\n"
		if err := os.WriteFile(launcher, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return installRoot, binDir, home
}
