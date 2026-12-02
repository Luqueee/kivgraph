package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/toolchain"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestExactPyrightReportsPytestFixtureDefinitions(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const site = ".venv/lib/python3.11/site-packages/"
	const provider = site + "_pytest/monkeypatch.py"
	const source = `import pytest
from provider import Host

@pytest.fixture
def host() -> Host:
    return Host()

def helper(monkeypatch):
    monkeypatch.setenv("key", "not a fixture")

def test_contract(monkeypatch, host):
    text = "🧪"; monkeypatch.setenv("key", text)
    monkeypatch.setattr(Host, "version", 1)
    host.run(1)
    Host().run(2)
    pytest.MonkeyPatch().setenv("key", "already typed")
    host.missing()

def test_inline(monkeypatch): return monkeypatch.setenv("key", "same line")
`
	for name, text := range map[string]string{
		"pyproject.toml":  "[tool.basedpyright]\nvenvPath = '.'\nvenv = '.venv'\n",
		"test_example.py": source,
		"provider.py": `from pathlib import Path
from typing import overload

Path(__file__).with_suffix(".ran").touch()

class Host:
    @overload
    def run(self, value: int) -> int: ...
    @overload
    def run(self, value: str) -> str: ...
    def run(self, value: int | str) -> int | str:
        return value
`,
		site + "pytest/__init__.py": `from _pytest.fixtures import fixture as fixture
from _pytest.monkeypatch import MonkeyPatch as MonkeyPatch
`,
		site + "pytest/py.typed":     "",
		site + "_pytest/py.typed":    "",
		site + "_pytest/__init__.py": "",
		site + "_pytest/fixtures.py": `def fixture(function):
    return function
`,
		provider: `from collections.abc import Generator
from _pytest.fixtures import fixture

class MonkeyPatch:
    def setenv(self, name: str, value: str) -> None: ...
    def setattr(self, target: object, name: str, value: object) -> None: ...

@fixture
def monkeypatch() -> Generator[MonkeyPatch, None, None]:
    yield MonkeyPatch()
`,
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	payload, err := RunWithOptions(ctx, Options{
		AnalyzerMode:    "exact",
		AnalyzerCommand: toolchain.PyrightAnalyzerCommand(analyzer),
		PythonPath:      "python3",
		IncludeTests:    true,
	}, workspace.Repository{Name: "fixture-contracts", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	external := filepath.Join(root, provider)
	const local = "PYTEST_FIXTURE_LOCAL_DEFINITION"
	const fixtureExternal = "PYTEST_FIXTURE_EXTERNAL_DEFINITION"
	const missing = "NAME_NOT_RESOLVED"
	want := map[int]struct{ symbol, reason, detail string }{
		9:  {"setenv", missing, ""},
		12: {"setenv", fixtureExternal, external + ":5:9 setenv"},
		13: {"setattr", fixtureExternal, external + ":6:9 setattr"},
		14: {"run", local, "provider.py:11 provider.Host.run"},
		16: {"setenv", "EXTERNAL_DEFINITION", external},
		17: {"missing", missing, ""},
		19: {"setenv", missing, ""},
	}
	for _, row := range payload.Unresolved {
		if row.File != "test_example.py" {
			continue
		}
		if expected, ok := want[row.StartLine]; ok && row.RequestedSymbol == expected.symbol {
			if row.Reason != expected.reason || row.Detail != expected.detail {
				t.Errorf("unexpected diagnostic at line %d: %+v; want %+v", row.StartLine, row, expected)
			}
			if row.StartLine == 12 && (row.StartColumn != 29 || row.Start != strings.Index(source, `setenv("key", text)`)) {
				t.Errorf("fixture diagnostic lost its original UTF-16 column or byte offset: %+v", row)
			}
			delete(want, row.StartLine)
		} else if row.Reason == local || row.Reason == fixtureExternal {
			t.Errorf("unexpected or duplicate fixture diagnostic: %+v", row)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing diagnostics: %+v", want)
	}
	var exact bool
	for _, row := range payload.References {
		if row.File != "test_example.py" || (row.Text != "run" && row.Text != "setenv" && row.Text != "setattr") {
			continue
		}
		if row.StartLine == 15 && row.Kind == "CALLS_DIRECT" && row.TargetID == "provider.py\x00provider.Host.run\x00method" {
			exact = true
		} else {
			t.Errorf("fixture navigation manufactured an exact edge: %+v", row)
		}
	}
	if !exact {
		t.Error("the original exact overload call was lost")
	}
	if contents, err := os.ReadFile(filepath.Join(root, "test_example.py")); err != nil || string(contents) != source {
		t.Errorf("the original source was modified (read error: %v)", err)
	}
	if _, err := os.Stat(filepath.Join(root, "provider.ran")); !os.IsNotExist(err) {
		t.Errorf("the project source must not execute (marker stat: %v)", err)
	}
}
