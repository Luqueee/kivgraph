package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExactPyrightDistinguishesExternalDefinitions(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	_, repository := writeProject(t, map[string]string{
		"pyrightconfig.json": `{"extraPaths": ["../external", ".venv/lib/site-packages"]}`,
		"main.py": `from provider import First, Second, convert
from other import Third
from installed import in_env
from helper_generated import skipped

def run(receiver: First | Second, separate: First | Third):
    return convert(1), receiver.shared(), separate.split(), in_env(), skipped(), missing()
`,
		"../external/provider.py": `from typing import overload

@overload
def convert(value: int) -> int: ...
@overload
def convert(value: str) -> str: ...
def convert(value: int | str) -> int | str:
    return value

class First:
    def shared(self) -> int:
        return 1

    def split(self) -> int:
        return 1

class Second:
    def shared(self) -> int:
        return 2
`,
		"../external/other.py": `class Third:
    def split(self) -> int:
        return 3
`,
		".venv/lib/site-packages/installed.py": "def in_env(): return 1\n",
		"helper_generated.py":                  "def skipped(): return 1\n",
	})
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact",
		PythonPath:      "python3",
	}, repository, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]struct{ reason, pathSuffix string }{
		"convert": {"EXTERNAL_DEFINITION", "/external/provider.py"},
		// These two alternatives share a file and differ only in their LSP ranges.
		"shared":  {"AMBIGUOUS_DEFINITION", "/external/provider.py"},
		"split":   {"AMBIGUOUS_DEFINITION", ""},
		"in_env":  {"EXTERNAL_DEFINITION", "/.venv/lib/site-packages/installed.py"},
		"skipped": {"TARGET_NOT_INDEXED", "/helper_generated.py"},
		"missing": {"NAME_NOT_RESOLVED", ""},
	}
	for _, row := range payload.References {
		if _, ok := want[row.Text]; ok && row.File == "main.py" {
			t.Errorf("unindexed target produced a repository reference: %+v", row)
		}
	}
	for _, row := range payload.Unresolved {
		if expected, ok := want[row.RequestedSymbol]; ok && row.File == "main.py" {
			path := filepath.ToSlash(row.Detail)
			if row.Reason != expected.reason || !strings.HasSuffix(path, expected.pathSuffix) || (expected.pathSuffix == "" && path != "") {
				t.Errorf("%s: reason %q, detail %q; want %q at *%q", row.RequestedSymbol, row.Reason, path, expected.reason, expected.pathSuffix)
			}
			delete(want, row.RequestedSymbol)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing unresolved occurrences: %v", want)
	}
}
