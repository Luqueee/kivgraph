package pythonloader

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/toolchain"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestPyrightUsesBasedPyrightVenv(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
		if analyzer == "" {
			t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
		}
	}
	t.Setenv("PATH", filepath.Dir(analyzer)+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, native := range []string{"none", "pyrightconfig.json", "tool.pyright"} {
		t.Run(native, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			write := func(path, text string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(root, "main.py"), `from kivgraph_offline_venv_fixture import report
from kivgraph_offline_pth_fixture import pth_only

report()
pth_only()
`)
			config := "[tool.basedpyright]\nvenvPath = 'environments with spaces'\nvenv = 'local-env'\n"
			if native == "tool.pyright" {
				config += "[tool.pyright]\npythonVersion = '3.11'\n"
			} else if native == "pyrightconfig.json" {
				write(filepath.Join(root, native), `{"pythonVersion":"3.11"}`)
			}
			write(filepath.Join(root, "pyproject.toml"), config)
			site := filepath.Join(root, "environments with spaces", "local-env", "lib", "python3.11", "site-packages")
			provider := filepath.Join(site, "kivgraph_offline_venv_fixture.pyi")
			write(provider, "def report() -> int: ...\n")
			pthDir := t.TempDir()
			pthProvider := filepath.Join(pthDir, "kivgraph_offline_pth_fixture.pyi")
			write(pthProvider, "def pth_only() -> int: ...\n")
			marker := filepath.Join(root, "pth-ran")
			write(filepath.Join(site, "fixture.pth"), fmt.Sprintf("import pathlib; pathlib.Path(%s).touch()\n%s\n", strconv.Quote(marker), pthDir))

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			payload, err := RunWithOptions(ctx, Options{
				AnalyzerMode:    "exact",
				AnalyzerCommand: toolchain.PyrightAnalyzerCommand(filepath.Base(analyzer)),
				PythonPath:      "python3",
			}, workspace.Repository{Name: "offline-venv", Path: root, RealPath: root}, filepath.Join("..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			var report, pthOnly facts.SemanticUnresolved
			for _, row := range payload.Unresolved {
				if row.File != "main.py" {
					continue
				}
				switch row.RequestedSymbol {
				case "report":
					report = row
				case "pth_only":
					pthOnly = row
				}
			}
			checkDefinition := func(row facts.SemanticUnresolved, provider string) {
				t.Helper()
				if native != "none" {
					if row.Reason != "NAME_NOT_RESOLVED" || row.Detail != "" {
						t.Errorf("the BasedPyright venv overrode native settings for %s: %+v", provider, row)
					}
					return
				}
				expected, err := os.Stat(provider)
				if err != nil {
					t.Fatal(err)
				}
				observed, err := os.Stat(row.Detail)
				if row.Reason != "EXTERNAL_DEFINITION" || err != nil || !os.SameFile(observed, expected) {
					t.Errorf("the call did not resolve to the external fixture at %s: %+v", provider, row)
				}
			}
			checkDefinition(report, provider)
			checkDefinition(pthOnly, pthProvider) // Pyright reads plain paths without executing import lines.
			if native == "none" {
				for _, file := range payload.Files {
					if file.Path != "main.py" {
						t.Errorf("dependency file was indexed as project source: %s", file.Path)
					}
				}
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the .pth hook must not execute (marker stat: %v)", err)
			}
		})
	}
}
