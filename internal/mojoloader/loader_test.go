package mojoloader

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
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

func TestDiagnosticRequiresExplicitRangeCoordinates(t *testing.T) {
	for _, input := range []string{
		`{}`,
		`{"range":{}}`,
		`{"range":{"start":{"line":0,"character":0}}}`,
		`{"range":{"start":{"line":0},"end":{"line":0,"character":0}}}`,
		`{"range":{"start":{"character":0},"end":{"line":0,"character":0}}}`,
		`{"range":{"start":{"line":0,"character":0},"end":{"line":0}}}`,
		`{"range":{"start":{"line":0,"character":0},"end":{"character":0}}}`,
	} {
		var got diagnostic
		if err := json.Unmarshal([]byte(input), &got); err == nil || !strings.Contains(err.Error(), "missing its range") {
			t.Errorf("diagnostic %s: error = %v, want missing range", input, err)
		}
	}
	var got diagnostic
	input := `{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"message":"error","severity":1}`
	if err := json.Unmarshal([]byte(input), &got); err != nil || got != (diagnostic{Message: "error", Severity: 1}) {
		t.Fatalf("explicit zero range: diagnostic = %+v, error = %v", got, err)
	}
}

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

func TestLateDiagnosticsReplaceEarlierNotifications(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a.mojo": "target()\nretract()\n",
		"b.mojo": "def target():\n    pass\ndef retract():\n    pass\n",
		"c.mojo": "",
	}
	var paths []string
	for _, name := range []string{"a.mojo", "b.mojo", "c.mojo"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(files[name]), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	deadline := time.Now().Add(10 * time.Second)
	if err := clientConn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := serverConn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		server := &client{in: serverConn, out: bufio.NewReader(serverConn)}
		notify := func(diags []diagnostic) error {
			return server.notify(diagnosticsMethod, map[string]any{"uri": fileURI(paths[0]), "diagnostics": diags})
		}
		for {
			var msg rpcMessage
			if err := readFrame(server.out, &msg); err != nil {
				serverDone <- err
				return
			}
			if len(msg.ID) == 0 {
				continue
			}
			var params struct {
				TextDocument struct{ URI string }
				Position     position
			}
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				serverDone <- err
				return
			}
			var result any
			switch msg.Method {
			case "initialize":
				result = map[string]any{"capabilities": map[string]any{"semanticTokensProvider": map[string]any{"legend": map[string]any{"tokenTypes": []string{"function"}}}}}
			case "textDocument/documentSymbol":
				result = []documentSymbol{}
				if params.TextDocument.URI == fileURI(paths[0]) {
					if err := notify([]diagnostic{{Range: sourceRange{position{1, 0}, position{1, 7}}, Message: "retracted", Severity: 1}}); err != nil {
						serverDone <- err
						return
					}
				}
				if params.TextDocument.URI == fileURI(paths[1]) {
					result = []documentSymbol{
						{Name: "target", Detail: "def target()", Kind: 12, Range: sourceRange{position{0, 4}, position{0, 10}}, SelectionRange: sourceRange{position{0, 4}, position{0, 10}}},
						{Name: "retract", Detail: "def retract()", Kind: 12, Range: sourceRange{position{2, 4}, position{2, 11}}, SelectionRange: sourceRange{position{2, 4}, position{2, 11}}},
					}
				}
			case "textDocument/semanticTokens/full":
				result = map[string]any{"data": []int{}}
				if params.TextDocument.URI == fileURI(paths[0]) {
					result = map[string]any{"data": []int{0, 0, 6, 0, 0, 1, 0, 7, 0, 0}}
				}
				if params.TextDocument.URI == fileURI(paths[2]) {
					late := diagnostic{Range: sourceRange{position{0, 0}, position{0, 6}}, Message: "late error", Severity: 1}
					if err := notify([]diagnostic{late, late}); err != nil {
						serverDone <- err
						return
					}
				}
			case "textDocument/definition":
				line, length := 0, 6
				if params.Position.Line == 1 {
					line, length = 2, 7
				}
				result = location{URI: fileURI(paths[1]), Range: sourceRange{position{line, 4}, position{line, 4 + length}}}
			}
			if err := server.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}); err != nil {
				serverDone <- err
				return
			}
		}
	}()
	c := &client{in: clientConn, out: bufio.NewReader(clientConn), diagnostics: make(map[string][]diagnostic)}
	var payload facts.SemanticPayload
	err := observe(context.Background(), c, root, paths, &payload)
	clientConn.Close()
	<-serverDone
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Diagnostics) != 1 || payload.Diagnostics[0].Detail != "late error" ||
		len(payload.Unresolved) != 1 || payload.Unresolved[0].RequestedSymbol != "target" ||
		payload.Unresolved[0].Reason != "ANALYZER_DIAGNOSTIC" {
		t.Fatalf("final diagnostics not reflected exactly once: diagnostics=%+v unresolved=%+v", payload.Diagnostics, payload.Unresolved)
	}
	if len(payload.References) != 1 || payload.References[0].Text != "retract" {
		t.Fatalf("late error retained a false edge or retraction lost an edge: %+v", payload.References)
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
