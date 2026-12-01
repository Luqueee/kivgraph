package mojoloader

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestMojoSemanticCoverage(t *testing.T) {
	executable, err := ResolveCommand(DefaultCommand)
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip(DefaultCommand + " is not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "mojo", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	before := fixtureSnapshot(t, root)
	options := Options{Repository: workspace.Repository{Name: "mojo-basic", Path: root, Exclusions: []string{"ignored"}}, Command: executable}
	index := func(options Options) facts.SemanticPayload {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		payload, err := Index(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	payload := index(options)
	var files []string
	for _, file := range payload.Files {
		files = append(files, file.Path)
	}
	if !slices.Equal(files, []string{"broken.mojo", "consumer.mojo", "provider.mojo", "shapes.mojo"}) {
		t.Fatalf("indexed files = %v", files)
	}
	if !payload.Authoritative || payload.Language != facts.LanguageMojo {
		t.Fatalf("unexpected analyzer result: language=%q authoritative=%t", payload.Language, payload.Authoritative)
	}
	byID := make(map[string]facts.SemanticSymbol, len(payload.Symbols))
	var overloads []string
	for _, symbol := range payload.Symbols {
		byID[symbol.ID] = symbol
		if symbol.Name == "pick" {
			overloads = append(overloads, symbol.Signature)
			if symbol.Kind != "function" || symbol.File != "provider.mojo" || !strings.HasPrefix(before[symbol.File][symbol.Start:symbol.End], symbol.Signature+":\n    return x") {
				t.Fatalf("unexpected overload declaration: %+v", symbol)
			}
		}
	}
	if !slices.Equal(overloads, []string{"def pick(x: Int) -> Int", "def pick(x: String) -> String"}) {
		t.Fatalf("pick overloads = %v", overloads)
	}
	chooseCalls := map[int]string{}
	var fieldRead, nestedCall, moduleImport bool
	for _, ref := range payload.References {
		source, target := byID[ref.SourceID], byID[ref.TargetID]
		if ref.Text == "choose" && ref.Kind == string(facts.CallsDirect) {
			if source.Name != "main" || source.File != "consumer.mojo" || target.Name != "pick" || target.File != "provider.mojo" {
				t.Fatalf("misattributed alias call: %+v -> %+v", source, target)
			}
			line := strings.Split(before[ref.File], "\n")[ref.StartLine-1]
			if ref.StartColumn != strings.Index(line, "choose") || before[ref.File][ref.Start:ref.End] != "choose" {
				t.Fatalf("wrong UTF-8 call range: %+v", ref)
			}
			chooseCalls[ref.StartLine] = target.Signature
		}
		if source.QualifiedName == "Box.read" && target.QualifiedName == "Box.value" && target.Kind == "field" && ref.Kind == string(facts.References) {
			fieldRead = true
		}
		if source.QualifiedName == "nested" && target.QualifiedName == "nested.local" && ref.Kind == string(facts.CallsDirect) {
			nestedCall = true
		}
		if ref.Text == "provider" && source.QualifiedName == "consumer" && source.Kind == facts.ModuleSymbolKind &&
			target.QualifiedName == "provider" && target.Kind == facts.ModuleSymbolKind && ref.Kind == string(facts.ImportsSymbol) {
			moduleImport = true
		}
		if ref.Text == "absent" || ref.Text == "print" || ref.Text == "pick" {
			t.Fatalf("unproven target became an exact reference: %+v", ref)
		}
	}
	if len(chooseCalls) != 2 || chooseCalls[5] != overloads[0] || chooseCalls[6] != overloads[1] {
		t.Fatalf("alias calls did not select their overload: %v", chooseCalls)
	}
	if !fieldRead || !nestedCall {
		t.Fatalf("missed field reference or claimed a nested call for the wrong scope: field=%t nested=%t", fieldRead, nestedCall)
	}
	if !moduleImport {
		t.Fatal("an observed module location did not resolve the import")
	}
	if !slices.ContainsFunc(payload.Unresolved, func(row facts.SemanticUnresolved) bool {
		return row.RequestedSymbol == "absent" && byID[row.SourceID].Name == "broken" && row.File == "broken.mojo" && row.StartLine == 2 && row.StartColumn == 4
	}) || !slices.ContainsFunc(payload.Diagnostics, func(row facts.SemanticDiagnostic) bool {
		return row.File == "broken.mojo" && strings.Contains(row.Detail, "absent")
	}) {
		t.Fatalf("missing unresolved analyzer error: unresolved=%+v diagnostics=%+v", payload.Unresolved, payload.Diagnostics)
	}
	if !slices.ContainsFunc(payload.Unresolved, func(row facts.SemanticUnresolved) bool {
		return row.RequestedSymbol == "pick" && row.Reason == "AMBIGUOUS_TARGET"
	}) {
		t.Fatal("an overloaded import should remain unresolved")
	}
	if next := index(options); !reflect.DeepEqual(payload, next) {
		t.Fatal("unchanged workspace produced different semantic facts")
	}
	options.Repository.Exclusions = []string{"ignored", "provider.mojo"}
	withoutProvider := index(options)
	if slices.ContainsFunc(withoutProvider.Files, func(file facts.SemanticFile) bool { return file.Path == "provider.mojo" }) ||
		slices.ContainsFunc(withoutProvider.References, func(ref facts.SemanticReference) bool {
			return ref.Text == "choose" || ref.Text == "provider"
		}) ||
		!slices.ContainsFunc(withoutProvider.Unresolved, func(row facts.SemanticUnresolved) bool {
			return row.RequestedSymbol == "choose" && row.Reason == "TARGET_NOT_INDEXED"
		}) {
		t.Fatalf("excluded provider still took part in exact resolution: %+v", withoutProvider)
	}
	if after := fixtureSnapshot(t, root); !reflect.DeepEqual(before, after) {
		t.Fatal("Mojo indexing changed the source fixture")
	}
}

func fixtureSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			files[filepath.ToSlash(relative)+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(relative)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
