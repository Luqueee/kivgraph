package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestExactPyrightResolvesMemberOfLocalClass(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	const source = `def factory():
    class Local:
        def __init__(self, value: int):
            self.value = value

        def read(self):
            result = self.value
            return result

    return Local(1).read()
`
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact", PythonPath: "python3",
	}, workspace.Repository{Name: "members", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	const member = "main.py\x00main.factory.Local.value\x00variable"
	const reader = "main.py\x00main.factory.Local.read\x00method"
	var declared, referenced bool
	for _, row := range payload.Symbols {
		if row.ID == member && row.StartLine == 4 && row.StartColumn == 17 {
			declared = true
		}
	}
	for _, row := range payload.References {
		if row.Text == "result" || (row.Text == "value" && row.StartLine == 4) {
			t.Errorf("unexpected reference to a method local or parameter: %+v", row)
		}
		if row.SourceID == reader && row.TargetID == member && row.Kind == "REFERENCES" && row.Text == "value" && row.StartLine == 7 && row.StartColumn == 26 {
			referenced = true
		}
	}
	if !declared || !referenced {
		t.Errorf("class member declared: %t; reference from method: %t", declared, referenced)
	}
}
