package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestPythonAnnotationSlotsAndKeywordCallbacks(t *testing.T) {
	const source = `import helpers
import typing as t
from enum import Enum
from typing import Annotated, Literal

class Record:
    pass

class Choice(Enum):
    OPTION = 1

def marker() -> str:
    return "marker"

def accept(**kwargs: object) -> None:
    pass

def use(
    plain: t.Annotated[list[Record], marker, "PlainMetadata"],
    forward: Annotated[list["Record"], "ForwardMetadata"],
    whole: "Annotated[list[Record], marker, 'WholeMetadata']",
    nested: "Annotated[list['Record'], 'NestedMetadata']",
    literal: Literal[Choice.OPTION, "PlainLiteral"],
    quoted_literal: "Literal[Choice.OPTION, 'QuotedLiteral']",
    outer_literal: Annotated[Literal[Choice.OPTION], "OuterMetadata"],
    inner_value: Annotated[Record, list["NestedValue"]],
) -> None:
    accept(callback=marker)
    accept(callback=helpers.handler)
    accept(callback=Record)
    accept(**marker)
`
	for _, mode := range []string{"fallback", "exact"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range map[string]string{
				"main.py":    source,
				"helpers.py": "def handler() -> str:\n    return 'handler'\n",
			} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			repository := workspace.Repository{Name: "annotation-edges", Path: root, RealPath: root}
			var payload facts.SemanticPayload
			var err error
			if mode == "exact" {
				analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
				if analyzer == "" {
					analyzer, _ = exec.LookPath("pyright-langserver")
				}
				if analyzer == "" {
					t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
				}
				payload, err = RunWithOptions(context.Background(), Options{
					AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
					AnalyzerMode:    "exact",
					PythonPath:      "python3",
				}, repository, filepath.Join("..", ".."))
			} else {
				payload, err = Run(context.Background(), "missing-scippython", "python3", repository, root)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct {
				fragment, name, kind string
				exactMayBeUnresolved bool
			}{
				{"plain:", "Record", "TYPE_USES", false},
				{"plain:", "marker", "REFERENCES", false},
				{"forward:", "Record", "TYPE_USES", true},
				{"whole:", "Record", "TYPE_USES", false},
				{"whole:", "marker", "REFERENCES", true},
				{"nested:", "Record", "TYPE_USES", true},
				{"literal:", "Choice", "REFERENCES", false},
				{"quoted_literal:", "Choice", "REFERENCES", true},
				{"outer_literal:", "Choice", "REFERENCES", false},
				{"inner_value:", "Record", "TYPE_USES", false},
				{"accept(callback=marker)", "marker", "PASSES_AS_CALLBACK", false},
				{"accept(callback=helpers.handler)", "handler", "PASSES_AS_CALLBACK", false},
				{"accept(callback=Record)", "Record", "REFERENCES", false},
				{"accept(**marker)", "marker", "REFERENCES", false},
			} {
				start := strings.Index(source, want.fragment)
				start += strings.Index(source[start:], want.name)
				found := false
				for _, ref := range payload.References {
					if ref.File != "main.py" || ref.Start != start {
						continue
					}
					found = true
					if ref.Kind != want.kind || ref.Text != want.name || ref.End != start+len(want.name) {
						t.Errorf("%s %s: got %+v, want %s", want.fragment, want.name, ref, want.kind)
					}
				}
				if !found && mode == "exact" && want.exactMayBeUnresolved {
					for _, row := range payload.Unresolved {
						found = found || row.File == "main.py" && row.Start == start && row.RequestedSymbol == want.name
					}
				}
				if !found {
					t.Errorf("%s %s: missing %s", want.fragment, want.name, want.kind)
				}
			}
			for _, value := range []string{"PlainMetadata", "ForwardMetadata", "WholeMetadata", "NestedMetadata", "PlainLiteral", "QuotedLiteral", "OuterMetadata", "NestedValue"} {
				start := strings.Index(source, value)
				for _, ref := range payload.References {
					if ref.File == "main.py" && ref.Start == start {
						t.Errorf("string value %q was indexed as a reference: %+v", value, ref)
					}
				}
				for _, row := range payload.Unresolved {
					if row.File == "main.py" && row.Start == start {
						t.Errorf("string value %q was indexed as an unresolved name: %+v", value, row)
					}
				}
			}
		})
	}
}
