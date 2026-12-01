package pythonloader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/testsupport"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

// The source both workers are shown. Every way it uses a declaration that is
// not a bare name is here: through a receiver, through a module, inside a
// quoted annotation, inside `cast`. The strings that are not annotations are
// here too, because reading those as names would be the opposite mistake.
const occurrencesSource = `import typing as t
from typing import Literal

P = t.ParamSpec("P")


class Vehicle:
    wheels: int = 4

    def drive(self) -> "Vehicle":
        return self


def wrap(function: "t.Callable[P, Vehicle]") -> "t.Callable[P, t.Optional[Vehicle]]":
    return function


def use(vehicle: Vehicle, mode: Literal["nothing"] = "nothing") -> int:
    vehicle.drive()
    other = t.cast("Vehicle", vehicle)
    label = "Vehicle is not a use here"
    return other.wheels + len(label)
`

func occurrencesProject(t *testing.T) (string, workspace.Repository) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "occurrences")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(occurrencesSource), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, workspace.Repository{Name: "occurrences", Path: root, RealPath: root}
}

// lineOf is where a piece of the source is, so an assertion names a line and
// not a number somebody has to count.
func lineOf(t *testing.T, fragment string) int {
	t.Helper()
	index := strings.Index(occurrencesSource, fragment)
	if index < 0 {
		t.Fatalf("the source has no %q", fragment)
	}
	return 1 + strings.Count(occurrencesSource[:index], "\n")
}

func textAt(reference facts.SemanticReference) string {
	return occurrencesSource[reference.Start:reference.End]
}

// The syntactic worker cannot say what `vehicle.drive` is. It used to say
// nothing, so `find_references` answered COMPLETE for a method while missing
// every use of it: 15 of 75 such answers on real code. It now records that it
// saw the name and did not resolve it, which is what turns the verdict.
func TestFallbackRecordsEveryMemberItDoesNotResolve(t *testing.T) {
	root, repository := occurrencesProject(t)
	payload, err := Run(context.Background(), "missing-scippython", "python3", repository, root)
	if err != nil {
		t.Fatal(err)
	}
	unresolved := map[string][]int{}
	for _, row := range payload.Unresolved {
		if row.Reason != "NAME_NOT_RESOLVED" {
			t.Errorf("unresolved %q has reason %q", row.RequestedSymbol, row.Reason)
		}
		if got := occurrencesSource[row.Start : row.Start+len(row.RequestedSymbol)]; got != row.RequestedSymbol {
			t.Errorf("unresolved %q points at %q", row.RequestedSymbol, got)
		}
		unresolved[row.RequestedSymbol] = append(unresolved[row.RequestedSymbol], row.StartLine)
	}
	for member, line := range map[string]int{
		"drive":  lineOf(t, "vehicle.drive()"),
		"wheels": lineOf(t, "other.wheels"),
		"cast":   lineOf(t, `t.cast("Vehicle"`),
	} {
		if !containsLine(unresolved[member], line) {
			t.Errorf("no unresolved row for .%s on line %d: have %v", member, line, unresolved[member])
		}
	}
	// Members inside a quoted annotation are members too.
	if !containsLine(unresolved["Callable"], lineOf(t, "def wrap(")) {
		t.Errorf("no unresolved row for Callable inside the quoted annotation: %v", unresolved["Callable"])
	}
	for _, value := range []string{"nothing", "Vehicle is not a use here"} {
		if len(unresolved[value]) != 0 {
			t.Errorf("%q was read as a name: %v", value, unresolved[value])
		}
	}
}

// insideQuotes says whether an offset of the source is inside a string literal
// of its line, which is where a quoted annotation's names are.
func insideQuotes(offset int) bool {
	lineStart := strings.LastIndex(occurrencesSource[:offset], "\n") + 1
	return strings.Count(occurrencesSource[lineStart:offset], `"`)%2 == 1
}

func TestFallbackResolvesANameInsideAQuotedAnnotation(t *testing.T) {
	root, repository := occurrencesProject(t)
	payload, err := Run(context.Background(), "missing-scippython", "python3", repository, root)
	if err != nil {
		t.Fatal(err)
	}
	quoted := map[int]map[string]bool{}
	for _, reference := range payload.References {
		if !insideQuotes(reference.Start) {
			continue
		}
		if reference.Kind != "TYPE_USES" || textAt(reference) != reference.Text {
			t.Errorf("quoted reference %+v: want a TYPE_USES whose evidence is its own name", reference)
		}
		if quoted[reference.StartLine] == nil {
			quoted[reference.StartLine] = map[string]bool{}
		}
		quoted[reference.StartLine][reference.Text] = true
	}
	for fragment, name := range map[string]string{
		`def drive(self)`:  "Vehicle",
		`t.cast("Vehicle"`: "Vehicle",
		`def wrap(`:        "P",
	} {
		if line := lineOf(t, fragment); !quoted[line][name] {
			t.Errorf("line %d: no use of %q inside the quotes, have %v", line, name, quoted[line])
		}
	}
	// A value of a Literal and an ordinary string name nothing.
	for _, fragment := range []string{`Literal["nothing"]`, `label = "Vehicle is n`} {
		if line := lineOf(t, fragment); len(quoted[line]) != 0 {
			t.Errorf("line %d: a string that is not an annotation was read as names: %v", line, quoted[line])
		}
	}
}

func containsLine(lines []int, want int) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

// The exact adapter asks Pyright about every name, and a name inside quotes was
// never asked about. `P` here is used nowhere else: it was a declaration with
// no reference at all, answered COMPLETE.
func TestExactPyrightResolvesNamesInsideQuotedAnnotations(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	_, repository := occurrencesProject(t)
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact",
		PythonPath:      "python3",
	}, repository, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]map[int]bool{}
	for _, reference := range payload.References {
		if textAt(reference) != reference.Text {
			t.Errorf("reference to %q has evidence %q", reference.Text, textAt(reference))
		}
		name := reference.TargetID[strings.Index(reference.TargetID, "\x00")+1:]
		name = name[:strings.Index(name, "\x00")]
		if targets[name] == nil {
			targets[name] = map[int]bool{}
		}
		targets[name][reference.StartLine] = true
	}
	for target, line := range map[string]int{
		"main.P":       lineOf(t, "def wrap("),
		"main.Vehicle": lineOf(t, "def wrap("),
	} {
		if !targets[target][line] {
			t.Errorf("no reference to %s on line %d: have lines %v", target, line, targets[target])
		}
	}
	// Pyright does not navigate from the string of a `cast`. That is its answer
	// and it is recorded as one: a row that says the name was seen and not
	// resolved, which is what keeps the verdict from saying COMPLETE.
	castLine, seen := lineOf(t, `t.cast("Vehicle"`), false
	for _, row := range payload.Unresolved {
		seen = seen || row.StartLine == castLine && row.RequestedSymbol == "Vehicle"
	}
	if !seen && !targets["main.Vehicle"][castLine] {
		t.Errorf("the name inside cast(...) on line %d left neither a reference nor an unresolved row", castLine)
	}
	if !targets["main.Vehicle"][lineOf(t, "def drive(self)")] {
		t.Errorf("the quoted return type of drive is not a reference to Vehicle: %v", targets["main.Vehicle"])
	}
	for _, row := range payload.Unresolved {
		if row.RequestedSymbol == "nothing" || strings.Contains(row.RequestedSymbol, " ") {
			t.Errorf("a string value was asked about as a name: %+v", row)
		}
	}
	if targets["main.Vehicle"][lineOf(t, `label = "Vehicle is n`)] {
		t.Error("a string that is not an annotation was read as a use of Vehicle")
	}
}

func TestExactPyrightUnicodeCallEvidence(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	options := Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact",
		PythonPath:      "python3",
	}
	for _, ending := range []struct{ name, text string }{{"LF", "\n"}, {"CRLF", "\r\n"}, {"CR", "\r"}} {
		for _, fixture := range []struct{ name, class, prefix string }{
			{"ASCII", "Cafe", "tea"}, {"Unicode", "Café", "🍵🍵🍵"},
		} {
			t.Run(ending.name+"/"+fixture.name, func(t *testing.T) {
				body := `    "` + fixture.prefix + `"; objetivo(); ` + fixture.class + `().tomar(); desconocido()`
				source := strings.Join([]string{
					"class " + fixture.class + ":",
					"    def tomar(self): pass",
					"def objetivo(): pass",
					"def usuario():",
					body, "",
				}, ending.text)
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
				payload, err := RunWithOptions(context.Background(), options,
					workspace.Repository{Name: "evidence", Path: root, RealPath: root}, filepath.Join("..", ".."))
				if err != nil {
					t.Fatal(err)
				}

				checkSpan := func(label string, start, end int, want string) {
					t.Helper()
					if start < 0 || end < start || end > len(source) {
						t.Errorf("%s: invalid byte range [%d:%d] in %d bytes", label, start, end, len(source))
					} else if got := source[start:end]; got != want {
						t.Errorf("%s: bytes [%d:%d] = %q, want %q", label, start, end, got, want)
					}
				}
				declarations := map[string]string{
					"main." + fixture.class: fixture.class + ":" + ending.text + "    def tomar(self): pass",
					"main.objetivo":         "objetivo(): pass",
					"main.usuario":          "usuario():" + ending.text + body,
				}
				for _, symbol := range payload.Symbols {
					if want, ok := declarations[symbol.QualifiedName]; ok {
						checkSpan(symbol.QualifiedName, symbol.Start, symbol.End, want)
						delete(declarations, symbol.QualifiedName)
					}
				}
				if len(declarations) != 0 {
					t.Errorf("missing declarations: %v", declarations)
				}

				calls := map[string]string{
					"objetivo": "main.objetivo", fixture.class: "main." + fixture.class, "tomar": "main." + fixture.class + ".tomar",
				}
				for _, ref := range payload.References {
					if ref.StartLine != 5 || ref.Kind != "CALLS_DIRECT" {
						continue
					}
					if target, ok := calls[ref.Text]; !ok || !strings.Contains(ref.TargetID, "\x00"+target+"\x00") {
						t.Errorf("incorrect call target: %+v", ref)
						continue
					}
					checkSpan(ref.Text, ref.Start, ref.End, ref.Text)
					delete(calls, ref.Text)
				}
				if len(calls) != 0 {
					t.Errorf("missing calls: %v", calls)
				}

				const missing = "desconocido"
				for _, row := range payload.Unresolved {
					if row.RequestedSymbol == missing {
						if row.StartLine != 5 || row.Reason != "NAME_NOT_RESOLVED" {
							t.Errorf("incorrect unresolved occurrence: %+v", row)
						}
						checkSpan(missing, row.Start, row.Start+len(missing), missing)
						return
					}
				}
				t.Errorf("missing unresolved occurrence for %q", missing)
			})
		}
	}
}

func TestExactPyrightResolvesOverloadCalls(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	root := testsupport.TempDir(t)
	for name, source := range map[string]string{
		"provider.py": `from typing import overload
from other_generated import Other

@overload
def convert(value: int) -> int: ...
@overload
def convert(value: str) -> str: ...
def convert(value: int | str) -> int | str:
    return value

def local():
    return convert(1)

class First:
    @overload
    def convert(self, value: int) -> int: ...
    @overload
    def convert(self, value: str) -> str: ...
    def convert(self, value: int | str) -> int | str:
        return value

    def local(self):
        return self.convert(1)

def ambiguous(receiver: First | Other):
    return receiver.convert(1)
`,
		"consumer.py": `from provider import convert as imported

def use():
    return imported('x')
`,
		"other_generated.py": `class Other:
    def convert(self, value: int) -> int:
        return value
`,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact",
		PythonPath:      "python3",
	}, workspace.Repository{Name: "overloads", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	const ambiguous = "provider.py\x00provider.ambiguous\x00function"
	const function = "provider.py\x00provider.convert\x00function"
	wantCalls := map[string]string{
		"provider.py\x00provider.local\x00function":     function,
		"provider.py\x00provider.First.local\x00method": "provider.py\x00provider.First.convert\x00method",
		"consumer.py\x00consumer.use\x00function":       function,
	}
	unresolvedAmbiguous := false
	for _, row := range payload.Unresolved {
		if row.RequestedSymbol != "convert" && row.RequestedSymbol != "imported" {
			continue
		}
		if row.SourceID != ambiguous || row.Reason != "AMBIGUOUS_DEFINITION" {
			t.Errorf("unexpected unresolved overload: %+v", row)
		} else {
			unresolvedAmbiguous = true
		}
	}
	if !unresolvedAmbiguous {
		t.Error("ambiguous call should stay unresolved when one possible target is excluded")
	}
	for _, reference := range payload.References {
		if reference.Kind != "CALLS_DIRECT" || (reference.Text != "convert" && reference.Text != "imported") {
			continue
		}
		if want := wantCalls[reference.SourceID]; reference.TargetID != want {
			t.Errorf("call from %q targets %q, want %q", reference.SourceID, reference.TargetID, want)
		}
		delete(wantCalls, reference.SourceID)
	}
	if len(wantCalls) != 0 {
		t.Errorf("missing calls: %v", wantCalls)
	}
	for _, row := range payload.Imports {
		if row.File == "consumer.py" && row.RequestedSymbol == "convert" && row.TargetID == function {
			return
		}
	}
	t.Error("consumer import did not resolve to provider.convert")
}

func TestExactPyrightCapturedAndRecursiveCalls(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	const source = `def outer(cb):
    def inner(n):
        if n: return inner(n - 1)
        return cb()
    return inner
`
	root := testsupport.TempDir(t)
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact", PythonPath: "python3",
	}, workspace.Repository{Name: "calls", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	const inner = "main.py\x00main.outer.inner\x00function"
	var recursive, captured bool
	for _, row := range payload.References {
		if row.SourceID != inner || row.Kind != "CALLS_DIRECT" {
			continue
		}
		if row.TargetID == inner && row.StartLine == 3 && row.Text == "inner" {
			recursive = true
		} else {
			t.Errorf("unexpected call from the closure: %+v", row)
		}
	}
	for _, row := range payload.Unresolved {
		if row.SourceID == inner && row.StartLine == 4 && row.RequestedSymbol == "cb" && row.Reason == "LOCAL_BINDING_NOT_INDEXED" {
			captured = true
		}
	}
	if !recursive || !captured {
		t.Errorf("recursive call recorded: %t; captured parameter recorded as unresolved: %t", recursive, captured)
	}
}

func TestExactPyrightDistinguishesUnindexedDefinitions(t *testing.T) {
	analyzer := os.Getenv("KIVGRAPH_PYRIGHT_LANGSERVER")
	if analyzer == "" {
		analyzer, _ = exec.LookPath("pyright-langserver")
	}
	if analyzer == "" {
		t.Skip("set KIVGRAPH_PYRIGHT_LANGSERVER or install pyright-langserver")
	}
	const source = `def inspect(parameter, choose, subject, *args, **kwargs):
    direct = parameter
    if choose:
        value = 1
    else:
        value = 2
    callback = ("é", lambda arg: arg)
    changed = 0
    def update():
        nonlocal changed
        changed = 1
        return changed
    outer = 0
    def bridge():
        def inner():
            nonlocal outer
            outer = 1
            return outer
    try:
        pass
    except (Exception) as error:
        result = error
    match subject:
        case {'key': key, **rest}:
            result = key, rest
        case [*tail]:
            result = tail
        case (0 as label) | (1 as label):
            result = label
    return direct, value, [element for element in range(1)], len(args), kwargs, missing
`
	root := testsupport.TempDir(t)
	if err := os.WriteFile(filepath.Join(root, "main.py"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := RunWithOptions(context.Background(), Options{
		AnalyzerCommand: "kivgraph-python-pyright --analyzer " + analyzer,
		AnalyzerMode:    "exact", PythonPath: "python3",
	}, workspace.Repository{Name: "unindexed", Path: root, RealPath: root}, filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.References) != 0 {
		t.Errorf("unindexed definitions produced references: %+v", payload.References)
	}
	want := map[string]string{
		"parameter": "LOCAL_BINDING_NOT_INDEXED",
		"choose":    "LOCAL_BINDING_NOT_INDEXED",
		"subject":   "LOCAL_BINDING_NOT_INDEXED",
		"args":      "LOCAL_BINDING_NOT_INDEXED",
		"kwargs":    "LOCAL_BINDING_NOT_INDEXED",
		"direct":    "LOCAL_BINDING_NOT_INDEXED",
		"arg":       "LOCAL_BINDING_NOT_INDEXED",
		"value":     "LOCAL_BINDING_NOT_INDEXED", // Both assignment sites count, even if documentSymbol only reports one.
		"element":   "LOCAL_BINDING_NOT_INDEXED",
		"error":     "LOCAL_BINDING_NOT_INDEXED",
		"key":       "LOCAL_BINDING_NOT_INDEXED",
		"rest":      "LOCAL_BINDING_NOT_INDEXED",
		"tail":      "LOCAL_BINDING_NOT_INDEXED",
		"label":     "LOCAL_BINDING_NOT_INDEXED",
		"changed":   "LOCAL_BINDING_NOT_INDEXED",
		"outer":     "LOCAL_TARGET_NOT_INDEXED", // The immediate enclosing scope does not bind outer.
		"Exception": "EXTERNAL_DEFINITION",
		"range":     "EXTERNAL_DEFINITION",
		"len":       "EXTERNAL_DEFINITION",
		"missing":   "NAME_NOT_RESOLVED",
	}
	for _, row := range payload.Unresolved {
		if row.Reason != want[row.RequestedSymbol] {
			t.Errorf("%s reason = %q, want %q", row.RequestedSymbol, row.Reason, want[row.RequestedSymbol])
		}
		delete(want, row.RequestedSymbol)
	}
	if len(want) != 0 {
		t.Errorf("missing unresolved occurrences: %v", want)
	}
}
