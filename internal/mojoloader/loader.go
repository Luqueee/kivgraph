// Package mojoloader produces semantic facts from the Mojo SDK language server.
package mojoloader

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

const DefaultCommand = "mojo-lsp-server"

type Options struct {
	Repository workspace.Repository
	Command    string
}

// ResolveCommand resolves the same executable used by Index, without a shell.
func ResolveCommand(command string) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		command = DefaultCommand
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return "", fmt.Errorf("find Mojo analyzer %q: %w", command, err)
	}
	return filepath.Abs(path)
}

// Index opens one immutable Mojo workspace and resolves uses at their source locations.
func Index(ctx context.Context, options Options) (facts.SemanticPayload, error) {
	if err := ctx.Err(); err != nil {
		return facts.SemanticPayload{}, err
	}
	repository := options.Repository
	root := repository.RealPath
	if root == "" {
		root = repository.Path
	}
	if root == "" {
		return facts.SemanticPayload{}, fmt.Errorf("mojo repository %q has no root", repository.Name)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return facts.SemanticPayload{}, err
	}
	payload := facts.SemanticPayload{
		Version: 1, Authoritative: true, Analyzer: DefaultCommand, Repository: repository.Name, Language: facts.LanguageMojo,
		Package: facts.SemanticPackage{Name: repository.Name, RootPath: root},
	}
	paths, err := discover(ctx, root, repository.Exclusions)
	if err != nil {
		return facts.SemanticPayload{}, fmt.Errorf("discover Mojo files: %w", err)
	}
	if len(paths) == 0 {
		return payload, nil
	}
	executable, err := ResolveCommand(options.Command)
	if err != nil {
		return facts.SemanticPayload{}, err
	}
	err = runServer(ctx, executable, root, func(c *client) error {
		return observe(ctx, c, root, paths, &payload)
	})
	if err := ctx.Err(); err != nil {
		return facts.SemanticPayload{}, err
	}
	if err != nil {
		return facts.SemanticPayload{}, fmt.Errorf("index Mojo repository %q: %w", repository.Name, err)
	}
	return payload, nil
}

func discover(ctx context.Context, root string, exclusions []string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == root || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if !entry.IsDir() && (!entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".mojo")) {
			return nil
		}
		excluded, err := workspace.MatchesExclusion(root, path, exclusions)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if excluded || entry.Name() == ".git" || workspace.IsSkippedDirectory(path) {
				return filepath.SkipDir
			}
		} else if !excluded {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

func observe(ctx context.Context, c *client, root string, paths []string, payload *facts.SemanticPayload) error {
	var initialized struct {
		ServerInfo   struct{ Version string }
		Capabilities struct {
			PositionEncoding       string
			SemanticTokensProvider struct {
				Legend struct{ TokenTypes []string }
			}
		}
	}
	if err := c.call("initialize", map[string]any{
		"processId": os.Getpid(), "rootUri": fileURI(root),
		"capabilities": map[string]any{
			"general":      map[string]any{"positionEncodings": []string{"utf-8"}},
			"textDocument": map[string]any{"documentSymbol": map[string]bool{"hierarchicalDocumentSymbolSupport": true}},
		},
	}, &initialized); err != nil {
		return err
	}
	// Mojo 1.2 omits positionEncoding but uses UTF-8 byte columns, even after non-BMP text.
	if encoding := initialized.Capabilities.PositionEncoding; encoding != "" && encoding != "utf-8" {
		return fmt.Errorf("unsupported Mojo LSP position encoding %q", encoding)
	}
	tokenTypes := initialized.Capabilities.SemanticTokensProvider.Legend.TokenTypes
	if len(tokenTypes) == 0 {
		return fmt.Errorf("mojo LSP did not advertise semantic tokens")
	}
	payload.AnalyzerVersion = initialized.ServerInfo.Version
	if err := c.notify("initialized", map[string]any{}); err != nil {
		return err
	}

	documents := make(map[string]*document, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !utf8.Valid(data) {
			return fmt.Errorf("mojo source %q is not UTF-8", path)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		doc := &document{source: newSource(filepath.ToSlash(relative), string(data)), uri: fileURI(path)}
		documents[path] = doc
		if err := c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
			"uri": doc.uri, "languageId": "mojo", "version": 1, "text": doc.text,
		}}); err != nil {
			return err
		}
		// Drain didOpen diagnostics before writing another potentially large document.
		var symbols []documentSymbol
		if err := c.call("textDocument/documentSymbol", doc.params(), &symbols); err != nil {
			return err
		}
		doc.declare(payload, symbols)
	}
	useUnresolved := len(payload.Unresolved)
	for _, path := range paths {
		if err := documents[path].uses(c, payload, tokenTypes, documents); err != nil {
			return fmt.Errorf("analyze %s: %w", documents[path].path, err)
		}
	}
	var finalDiagnostics facts.SemanticPayload
	errorPositions := make(map[string]map[int]bool, len(paths))
	for _, path := range paths {
		doc := documents[path]
		errorPositions[doc.path] = doc.diagnose(c.diagnostics[doc.uri], &finalDiagnostics)
	}
	payload.References = slices.DeleteFunc(payload.References, func(ref facts.SemanticReference) bool {
		return errorPositions[ref.File][ref.Start]
	})
	payload.Unresolved = append(payload.Unresolved[:useUnresolved], slices.DeleteFunc(payload.Unresolved[useUnresolved:], func(row facts.SemanticUnresolved) bool {
		return errorPositions[row.File][row.Start]
	})...)
	payload.Diagnostics = append(payload.Diagnostics, finalDiagnostics.Diagnostics...)
	payload.Unresolved = append(payload.Unresolved, finalDiagnostics.Unresolved...)
	return nil
}

type document struct {
	*source
	uri        string
	selections map[sourceRange]destination
}

type documentSymbol struct {
	Name, Detail   string
	Kind           int
	Range          sourceRange
	SelectionRange sourceRange
	Children       []documentSymbol
}

type declaration struct {
	facts.SemanticSymbol
	selection sourceRange
	callable  bool
}

type destination struct {
	id       string
	callable bool
}

func (d *document) params() map[string]any {
	return map[string]any{"textDocument": map[string]string{"uri": d.uri}}
}

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

func uriPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	path := filepath.FromSlash(u.Path)
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

func (d *document) declare(payload *facts.SemanticPayload, symbols []documentSymbol) {
	payload.Files = append(payload.Files, facts.SemanticFile{Path: d.path})
	end := d.point(len(d.text))
	payload.Symbols = append(payload.Symbols, facts.SemanticSymbol{
		ID: d.module, File: d.path, Name: filepath.Base(d.path), QualifiedName: strings.ReplaceAll(strings.TrimSuffix(d.path, filepath.Ext(d.path)), "/", "."),
		Signature: facts.ModuleSymbolKind + " " + d.path,
		Kind:      facts.ModuleSymbolKind, StartLine: 1, EndLine: end.Line + 1, EndColumn: end.Character, End: len(d.text),
	})
	var declarations []declaration
	d.flatten(symbols, "", "", &declarations)
	slices.SortStableFunc(declarations, func(a, b declaration) int { return a.Start - b.Start })
	type identity struct{ name, kind, signature string }
	counts := make(map[identity]int, len(declarations))
	locations := make(map[position]int, len(declarations))
	for _, decl := range declarations {
		counts[identity{decl.QualifiedName, decl.Kind, decl.Signature}]++
		locations[decl.selection.Start]++
	}
	d.selections = make(map[sourceRange]destination, len(declarations))
	for _, decl := range declarations {
		if decl.Signature == "" {
			d.unresolved(payload, "", decl.Name, decl.Start, "MISSING_SIGNATURE", "Mojo LSP supplied no declaration signature")
			decl.ID = ""
		} else if counts[identity{decl.QualifiedName, decl.Kind, decl.Signature}] != 1 || locations[decl.selection.Start] != 1 {
			d.unresolved(payload, "", decl.Name, decl.Start, "AMBIGUOUS_DECLARATION", decl.Signature)
			decl.ID = ""
		} else {
			payload.Symbols = append(payload.Symbols, decl.SemanticSymbol)
		}
		d.selections[decl.selection] = destination{decl.ID, decl.callable}
		parent := len(d.scopes) - 1
		for parent >= 0 && decl.Start >= d.scopes[parent].end {
			parent = d.scopes[parent].parent
		}
		d.scopes = append(d.scopes, scope{decl.Start, decl.End, decl.ID, parent})
	}
}

func (d *document) flatten(symbols []documentSymbol, prefix, parentKind string, declarations *[]declaration) {
	for _, row := range symbols {
		kind := declarationKind(row.Kind, parentKind)
		sel := row.SelectionRange
		nameStart, nameEnd, ok := d.span(sel)
		if kind == "" || !ok || nameStart == nameEnd || d.text[nameStart:nameEnd] != row.Name {
			continue
		}
		qualified := row.Name
		if prefix != "" {
			qualified = prefix + "." + qualified
		}
		start, end := nameStart, nameEnd
		if rangeStart, rangeEnd, ok := d.span(row.Range); ok && rangeStart <= start && end <= rangeEnd {
			start, end = rangeStart, rangeEnd
		}
		line := d.lines[sel.Start.Line]
		if start == nameStart && end == nameEnd && line.statementEnd >= end {
			start, end = line.start+line.indent, line.statementEnd
			if kind == "function" || kind == "method" || kind == "struct" || kind == "trait" {
				end = max(end, line.suiteEnd)
			}
		}
		from, to := d.point(start), d.point(end)
		*declarations = append(*declarations, declaration{facts.SemanticSymbol{
			ID: fmt.Sprintf("%s\x00%d", d.path, nameStart), File: d.path, Name: row.Name, QualifiedName: qualified,
			Kind: kind, Exported: !strings.HasPrefix(row.Name, "_") && parentKind != "function" && parentKind != "method",
			Signature: strings.TrimSpace(row.Detail), StartLine: from.Line + 1, StartColumn: from.Character,
			Start: start, EndLine: to.Line + 1, EndColumn: to.Character, End: end,
		}, sel, kind == "function" || kind == "method" && parentKind == "struct"})
		d.flatten(row.Children, qualified, kind, declarations)
	}
}

func declarationKind(kind int, parent string) string {
	switch kind {
	case 6, 9: // Method, Constructor
		return "method"
	case 7:
		return "property"
	case 8:
		return "field"
	case 11:
		return "trait"
	case 12:
		if parent == "struct" || parent == "trait" {
			return "method"
		}
		return "function"
	case 13:
		return "variable"
	case 14:
		return "constant"
	case 23:
		return "struct"
	default:
		return ""
	}
}

func (d *document) uses(c *client, payload *facts.SemanticPayload, tokenTypes []string, documents map[string]*document) error {
	var tokens struct{ Data []int }
	if err := c.call("textDocument/semanticTokens/full", d.params(), &tokens); err != nil {
		return err
	}
	if len(tokens.Data)%5 != 0 {
		return fmt.Errorf("incomplete semantic token")
	}
	var start position
	for i := 0; i < len(tokens.Data); i += 5 {
		deltaLine, deltaColumn, length, kind := tokens.Data[i], tokens.Data[i+1], tokens.Data[i+2], tokens.Data[i+3]
		if deltaLine < 0 || deltaColumn < 0 || length <= 0 || kind < 0 || kind >= len(tokenTypes) {
			return fmt.Errorf("invalid semantic token")
		}
		if deltaLine != 0 {
			start.Line += deltaLine
			start.Character = 0
		}
		start.Character += deltaColumn
		end := position{start.Line, start.Character + length}
		r := sourceRange{start, end}
		if _, isDeclaration := d.selections[r]; isDeclaration {
			continue
		}
		from, to, ok := d.span(r)
		if !ok {
			return fmt.Errorf("invalid semantic token range %+v", r)
		}
		text, tokenKind := d.text[from:to], tokenTypes[kind]
		switch tokenKind {
		case "variable", "function", "method", "property", "class", "interface", "type", "namespace", "enum", "enumMember", "struct":
		default:
			continue
		}
		if !isIdentifier(text) {
			continue
		}
		if err := d.resolveUse(c, documents, payload, r, from, to, text, tokenKind); err != nil {
			return err
		}
	}
	return nil
}

func (d *document) diagnose(diagnostics []diagnostic, payload *facts.SemanticPayload) map[int]bool {
	positions := make(map[int]bool, len(diagnostics))
	seenRows := make(map[facts.SemanticDiagnostic]bool, len(diagnostics))
	seenErrors := make(map[facts.SemanticUnresolved]bool, len(diagnostics))
	for _, diagnostic := range diagnostics {
		from, to, ok := d.span(diagnostic.Range)
		row := facts.SemanticDiagnostic{File: d.path, Reason: "ANALYZER_DIAGNOSTIC", Detail: diagnostic.Message}
		if ok {
			row.StartLine, row.StartColumn = diagnostic.Range.Start.Line+1, diagnostic.Range.Start.Character
		}
		if !seenRows[row] {
			payload.Diagnostics = append(payload.Diagnostics, row)
			seenRows[row] = true
		}
		if ok && (diagnostic.Severity == 0 || diagnostic.Severity == 1) {
			text := ""
			if isIdentifier(d.text[from:to]) {
				text = d.text[from:to]
			}
			positions[from] = true
			before := len(payload.Unresolved)
			d.unresolved(payload, d.owner(from), text, from, "ANALYZER_DIAGNOSTIC", diagnostic.Message)
			row := payload.Unresolved[before]
			if seenErrors[row] {
				payload.Unresolved = payload.Unresolved[:before]
			} else {
				seenErrors[row] = true
			}
		}
	}
	return positions
}

type location struct {
	URI   string
	Range sourceRange
}

func (d *document) resolveUse(c *client, documents map[string]*document, payload *facts.SemanticPayload, r sourceRange, from, to int, text, tokenKind string) error {
	sourceID := d.owner(from)
	if sourceID == "" {
		d.unresolved(payload, "", text, from, "AMBIGUOUS_SOURCE", "enclosing declaration is ambiguous")
		return nil
	}
	params := d.params()
	params["position"] = r.Start
	var raw json.RawMessage
	if err := c.call("textDocument/definition", params, &raw); err != nil {
		return err
	}
	var positions []location
	if raw[0] == '{' {
		positions = make([]location, 1)
		if err := json.Unmarshal(raw, &positions[0]); err != nil {
			return err
		}
	} else if err := json.Unmarshal(raw, &positions); err != nil {
		return err
	}
	var target destination
	var moduleTarget bool
	var reason, detail string
	switch len(positions) {
	case 0:
		reason, detail = "DEFINITION_NOT_FOUND", "Mojo LSP returned no definition"
	case 1:
		location := positions[0]
		if doc := documents[uriPath(location.URI)]; doc != nil {
			if tokenKind == "namespace" && location.Range == (sourceRange{}) {
				target.id, moduleTarget = doc.module, true
			} else {
				target = doc.selections[location.Range]
			}
		}
		reason, detail = "TARGET_NOT_INDEXED", "Mojo LSP definition is not an indexed declaration"
	default:
		reason, detail = "AMBIGUOUS_TARGET", "Mojo LSP returned multiple definitions"
	}
	if target.id == "" {
		// Local bindings are intentionally outside the graph's declaration set.
		if tokenKind != "variable" || reason == "AMBIGUOUS_TARGET" || len(positions) == 1 && documents[uriPath(positions[0].URI)] == nil {
			d.unresolved(payload, sourceID, text, from, reason, detail)
		}
		return nil
	}
	kind := facts.References
	if moduleTarget {
		prefix := strings.TrimSpace(d.text[d.lines[r.Start.Line].start:from])
		if prefix == "from" || prefix == "import" {
			kind = facts.ImportsSymbol
		}
	} else if target.callable && (tokenKind == "function" || tokenKind == "method") && d.callSyntax(to, r.End.Line) {
		kind = facts.CallsDirect
	}
	payload.References = append(payload.References, facts.SemanticReference{
		File: d.path, SourceID: sourceID, TargetID: target.id, Kind: string(kind), Text: text,
		Start: from, StartLine: r.Start.Line + 1, StartColumn: r.Start.Character,
		End: to, EndLine: r.End.Line + 1, EndColumn: r.End.Character,
	})
	return nil
}

func (d *document) callSyntax(end, line int) bool {
	// shortcut: only prove a direct call from a same-line argument opener; use a Mojo syntax tree for split specializations.
	tail := strings.TrimSpace(d.text[end:d.lines[line].end])
	if strings.HasPrefix(tail, "[") {
		depth := 0
		for i, r := range tail {
			switch r {
			case '\'', '"', '#', '\\':
				return false
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					return strings.HasPrefix(strings.TrimSpace(tail[i+1:]), "(")
				}
			}
		}
	}
	return strings.HasPrefix(tail, "(")
}

func (d *document) unresolved(payload *facts.SemanticPayload, sourceID, name string, offset int, reason, detail string) {
	p := d.point(offset)
	payload.Unresolved = append(payload.Unresolved, facts.SemanticUnresolved{
		File: d.path, SourceID: sourceID, RequestedSymbol: name, Reason: reason, Detail: detail,
		Start: offset, StartLine: p.Line + 1, StartColumn: p.Character,
	})
}
