package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestExactPyrightResolvesClassCallInTypeCheckingElse(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	const source = `from typing import TYPE_CHECKING

class _Operations:
    def __init__(self, value: int):
        pass

if TYPE_CHECKING:
    active = ()
else:
    active = (_Operations(m) for m in (1,))
    shadowed = (_Operations(1) for _Operations in ())
`
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact", PythonPath: "python3",
	}, workspace.Repository{Name: "runtime_else", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	const class = "main.py\x00main._Operations\x00class"
	var recovered, shadowUnresolved bool
	for _, row := range payload.References {
		if row.Text != "_Operations" {
			continue
		}
		if row.StartLine == 10 && row.StartColumn == 14 && row.EndLine == 10 && row.EndColumn == 25 &&
			row.TargetID == class && row.Kind == "CALLS_DIRECT" {
			recovered = true
		}
		if row.StartLine == 11 && row.TargetID == class {
			t.Errorf("the generator-local homonym resolved to the module class: %+v", row)
		}
	}
	for _, row := range payload.Unresolved {
		if row.RequestedSymbol != "_Operations" {
			continue
		}
		if row.StartLine == 10 {
			t.Errorf("the recovered call was also emitted as unresolved: %+v", row)
		}
		if row.StartLine == 11 && row.StartColumn == 16 {
			shadowUnresolved = true
		}
	}
	if !recovered || !shadowUnresolved {
		t.Errorf("runtime call recovered: %t; shadowed call remained unresolved: %t", recovered, shadowUnresolved)
	}
}
