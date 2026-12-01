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
)

func TestExactPythonNavigatesPublishedLocalConstruction(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required")
	}
	const provider = `class Parcel:
    def __init__(self):
        self.shown = 1
        self.hidden = 2

    def read(self):
        return self.shown

    def already(self):
        return True

from pathlib import Path
Path(__file__).resolve().parents[1].joinpath("provider.ran").touch()
`
	const factory = `from suppliers import warehouse as origin

def make(flag=False):
    value = origin.Parcel()
    return value

`
	const source = factory + `from suppliers import other as second

def make_other():
    return second.Parcel()

def _take(value):
    return ("😀", value.shown, value.read(), value.hidden, value.already())

def _other(value):
    return value.read()

def _mixed(value):
    return value.read()

def _escapes(value):
    return value.read()

def homonym(make):
    _escapes(make())

def run():
    value = make()
    _take(value)
    _take(value=make())
    _other(make_other())
    _mixed(value)
    _mixed(make_other())
`
	const mutation = factory + `def _take(value):
    return value.read()

def run():
    value = make()
    setattr(value, "read", lambda: None)
    _take(value)
`
	const branching = `from suppliers import warehouse as origin

def make(flag):
    if flag:
        return origin.Parcel()
    return origin.Parcel()

def _take(value):
    return value.read()

def run():
    _take(make(True))
`
	const external = `import external as origin

def make():
    return origin.Parcel()

def _take(value):
    return value.read()

def run():
    _take(make())
`
	const dynamic = `from importlib import import_module

def make():
    origin = import_module("suppliers.warehouse")
    return origin.Parcel()

def _take(value):
    return value.read()

def run():
    _take(make())
`
	root, repository := writeProject(t, map[string]string{
		"suppliers/warehouse.py": provider,
		"suppliers/other.py":     provider,
		"../external.py":         provider,
		"test_examples.py":       source,
		"test_mutation.py":       mutation,
		"test_branches.py":       branching,
		"test_external.py":       external,
		"test_dynamic.py":        dynamic,
		"../lsp.py":              constructionLanguageServer,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	payload, err := RunWithOptions(ctx, Options{
		AnalyzerMode:    "exact",
		AnalyzerCommand: toolchain.PyrightAnalyzerCommand(`python3 "` + filepath.ToSlash(filepath.Join(root, "..", "lsp.py")) + `"`),
		PythonPath:      "python3",
		IncludeTests:    true,
	}, repository, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	type occurrence struct {
		file, member string
		line         int
	}
	const local = "LOCAL_CONSTRUCTION_DEFINITION"
	const missing = "NAME_NOT_RESOLVED"
	const examples = "test_examples.py"
	lineOf := func(source, marker string) int {
		t.Helper()
		index := strings.Index(source, marker)
		if index < 0 {
			t.Fatalf("missing source marker %q", marker)
		}
		return 1 + strings.Count(source[:index], "\n")
	}
	site := lineOf(source, "😀")
	want := map[occurrence][2]string{
		{examples, "shown", site}:                              {local, "suppliers/warehouse.py:3:14 suppliers.warehouse.Parcel.shown"},
		{examples, "read", site}:                               {local, "suppliers/warehouse.py:6:9 suppliers.warehouse.Parcel.read"},
		{examples, "hidden", site}:                             {missing, ""},
		{examples, "read", lineOf(source, "def _other") + 1}:   {local, "suppliers/other.py:6:9 suppliers.other.Parcel.read"},
		{examples, "read", lineOf(source, "def _mixed") + 1}:   {missing, ""},
		{examples, "read", lineOf(source, "def _escapes") + 1}: {missing, ""},
	}
	for file, input := range map[string]string{
		"test_mutation.py": mutation, "test_branches.py": branching,
		"test_external.py": external, "test_dynamic.py": dynamic,
	} {
		want[occurrence{file, "read", lineOf(input, "return value.read()")}] = [2]string{missing, ""}
	}
	for _, row := range payload.Unresolved {
		key := occurrence{row.File, row.RequestedSymbol, row.StartLine}
		if expected, ok := want[key]; ok {
			if row.Reason != expected[0] || row.Detail != expected[1] {
				t.Errorf("unexpected diagnostic %+v, want %q", row, expected)
			}
			if key == (occurrence{examples, "shown", site}) &&
				(row.Start != strings.Index(source, "shown") || row.StartColumn != 24) {
				t.Errorf("diagnostic shifted from the original occurrence: %+v", row)
			}
			delete(want, key)
		} else if row.Reason == local {
			t.Errorf("unexpected construction diagnostic: %+v", row)
		}
	}
	if len(want) > 0 {
		t.Errorf("missing diagnostics: %+v", want)
	}
	var original bool
	for _, row := range payload.References {
		if row.File != examples || row.StartLine != site {
			continue
		}
		switch row.Text {
		case "shown", "read", "hidden":
			t.Errorf("construction navigation fabricated a relation: %+v", row)
		case "already":
			original = row.TargetID == "suppliers/warehouse.py\x00suppliers.warehouse.Parcel.already\x00method"
		}
	}
	if !original {
		t.Error("existing exact relation was lost")
	}
	if _, err := os.Stat(filepath.Join(root, "provider.ran")); !os.IsNotExist(err) {
		t.Errorf("provider source was executed: %v", err)
	}
}

// Only the constructor and already() have definition results. The initializer's
// two assignments are real, but documentSymbol publishes just one of them.
const constructionLanguageServer = `import ast
import json
from pathlib import Path
import sys

root = Path(__file__).resolve().parent / "project"
docs = {}

def symbol(name, kind, start, end, children=()):
    selection = {"line": start[0], "character": start[1]}
    selection_end = {"line": start[0], "character": start[1] + len(name)}
    return {"name": name, "kind": kind, "range": {"start": selection, "end": {"line": end[0], "character": end[1]}},
            "selectionRange": {"start": selection, "end": selection_end}, "children": children}

def declarations(code):
    rows = []
    if code.startswith("class Parcel:"):
        methods = [symbol(name, 6, (line, 8), (line + 1, 25))
                   for name, line in (("read", 5), ("already", 8))]
        return [symbol("Parcel", 5, (0, 6), (9, 19), [symbol("shown", 13, (2, 13), (2, 18)), *methods])]
    for node in ast.parse(code).body:
        if isinstance(node, ast.FunctionDef):
            rows.append(symbol(node.name, 12, (node.lineno - 1, 4), (node.end_lineno - 1, node.end_col_offset)))
    return rows

def location(path, line, col, length):
    return {"uri": path.as_uri(), "range": {"start": {"line": line, "character": col},
            "end": {"line": line, "character": col + length}}}

def handle(method, p):
    if method == "initialize":
        return {"capabilities": {}}
    if method == "textDocument/didOpen":
        doc = p["textDocument"]
        docs[doc["uri"]] = doc["text"]
    if method == "textDocument/documentSymbol":
        return declarations(docs[p["textDocument"]["uri"]])
    if method == "textDocument/definition":
        doc = p["textDocument"]["uri"]
        code = docs[doc]
        line, col = p["position"]["line"], p["position"]["character"]
        text = code.splitlines()[line]
        if text[col:].startswith("Parcel()"):
            if "from suppliers import other as second" in code and text[:col].endswith("second."):
                return location(root / "suppliers/other.py", 0, 6, 6)
            if "from suppliers import warehouse as origin" in code or "import_module(" in code:
                return location(root / "suppliers/warehouse.py", 0, 6, 6)
            if "import external as origin" in code:
                return location(root.parent / "external.py", 0, 6, 6)
        column = len(text[:text.find("already()")].encode("utf-16-le")) // 2
        if "value.already()" in text and col == column:
            return location(root / "suppliers/warehouse.py", 8, 8, 7)

while header := sys.stdin.buffer.readline():
    size = int(header.split(b":")[1])
    sys.stdin.buffer.readline()
    request = json.loads(sys.stdin.buffer.read(size))
    result = handle(request["method"], request["params"])
    if "id" in request:
        reply = json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}).encode()
        sys.stdout.buffer.write(f"Content-Length: {len(reply)}\r\n\r\n".encode() + reply)
        sys.stdout.buffer.flush()
`
