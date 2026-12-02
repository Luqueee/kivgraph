package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Luqueee/kivgraph/internal/executable"
	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/goloader"
	"github.com/Luqueee/kivgraph/internal/goworkspace"
	"github.com/Luqueee/kivgraph/internal/testsupport"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestFullBuildsGoFactsOutsideTheRepository(t *testing.T) {
	root := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(root, "go.mod"), "module example.com/fullfixture\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(root, "fixture.go"), `package fixture

func Greeting() string { return "hello" }
`)
	workFile := filepath.Join(testsupport.TempDir(t), "go.work")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{
			Name:      "fixture",
			Path:      root,
			RealPath:  root,
			Languages: []string{"go"},
		}},
		SyntheticWorkFile: workFile,
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoRepositories != 1 || report.GoModules != 1 || report.GoDefinitions == 0 {
		t.Fatalf("full report = %+v, want one repository/module and definitions", report)
	}
	// A lone module resolves from its own manifest. A workspace could only
	// widen its build list, so none is installed.
	if report.GoWorkspaces != 0 {
		t.Fatalf("workspaces = %d, want none for a single module", report.GoWorkspaces)
	}
	if _, err := os.Stat(workFile); !os.IsNotExist(err) {
		t.Fatalf("synthetic work file %q error = %v, want absent", workFile, err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.work")); !os.IsNotExist(err) {
		t.Fatalf("repository go.work error = %v, want absent", err)
	}
}

func TestFullBuildsPythonSemanticFacts(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "python", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	set, report, err := Full(context.Background(), FullOptions{
		Repositories:     []workspace.Repository{{Name: "python-basic", Path: root, RealPath: root, Languages: []string{"python"}}},
		PythonIndexer:    "missing-scippython",
		PythonPath:       "python3",
		WorkingDirectory: workingDirectory,
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.PythonRepositories != 1 || report.PythonSymbols == 0 || report.PythonReferences == 0 {
		t.Fatalf("full report = %+v, want Python repository, symbols and references", report)
	}
}

func TestFullBuildsDartSemanticFacts(t *testing.T) {
	if _, err := exec.LookPath("dart"); err != nil {
		t.Skip("dart SDK is not installed")
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "dart", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	set, report, err := Full(context.Background(), FullOptions{
		Repositories:     []workspace.Repository{{Name: "dart-basic", Path: root, RealPath: root, Languages: []string{"dart"}}},
		DartAnalyzer:     "dart",
		DartSDKPath:      "dart",
		WorkingDirectory: workingDirectory,
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.DartRepositories != 1 || report.DartSymbols == 0 || report.DartReferences == 0 {
		t.Fatalf("full report = %+v, want Dart repository, symbols and references", report)
	}
}

func TestFullHonoursConfiguredGoExclusionsDuringLoad(t *testing.T) {
	root := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(root, "go.mod"), "module example.com/fullfixture\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(root, "fixture.go"), `package fixture

func Greeting() string { return "hello" }
`)
	excluded := filepath.Join(root, "excluded")
	if err := os.MkdirAll(excluded, 0o700); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", excluded, err)
	}
	writeFullFixture(t, filepath.Join(excluded, "invalid.go"), `package invalid

var _ = missing.Symbol
`)

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{
			Name:       "fixture",
			Path:       root,
			RealPath:   root,
			Languages:  []string{"go"},
			Exclusions: []string{"excluded"},
		}},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoLoads != 1 || report.GoLoadErrors != 0 || report.GoDefinitions == 0 {
		t.Fatalf("full report = %+v, want one clean load with definitions", report)
	}
}

// A directory that the build configuration excludes is not a broken index: it
// contributes no symbol, the pass completes, and the gap is declared as an
// unresolved reference instead of being dropped. Requesting the tag brings
// the same package into the graph.
func TestFullIndexesPackagesGuardedByBuildTags(t *testing.T) {
	fixture := func(t *testing.T) string {
		t.Helper()
		root := testsupport.TempDir(t)
		writeFullFixture(t, filepath.Join(root, "go.mod"), "module example.com/fullfixture\n\ngo 1.24\n")
		writeFullFixture(t, filepath.Join(root, "fixture.go"), `package fixture

func Greeting() string { return "hello" }
`)
		writeFullFixture(t, filepath.Join(root, "tagged", "tagged.go"), `//go:build fixturetag

package tagged

func Tagged() string { return "tagged" }
`)
		return root
	}
	repository := func(root string) workspace.Repository {
		return workspace.Repository{Name: "fixture", Path: root, RealPath: root, Languages: []string{"go"}}
	}

	root := fixture(t)
	set, report, err := Full(context.Background(), FullOptions{
		Repositories:      []workspace.Repository{repository(root)},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoLoadErrors != 0 || report.GoLoadDiagnostics == 0 {
		t.Fatalf("full report = %+v, want no blocking error and a declared diagnostic", report)
	}
	declared := false
	for _, entry := range set.Unresolved {
		if entry.Reason == "PACKAGE_NOT_BUILDABLE" && entry.RequestedPackage == "example.com/fullfixture/tagged" {
			declared = true
		}
	}
	if !declared {
		t.Fatalf("unresolved = %#v, want the excluded package declared", set.Unresolved)
	}
	for _, symbol := range set.Symbols {
		if symbol.Name == "Tagged" {
			t.Fatalf("excluded package contributed symbol %q", symbol.Name)
		}
	}

	tagged := fixture(t)
	set, report, err = Full(context.Background(), FullOptions{
		Repositories:      []workspace.Repository{repository(tagged)},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
		GoBuildTags:       []string{"fixturetag"},
	})
	if err != nil {
		t.Fatalf("Full() with build tags error = %v", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoLoadErrors != 0 || report.GoLoadDiagnostics != 0 {
		t.Fatalf("full report = %+v, want a clean load once the tag is requested", report)
	}
	indexed := false
	for _, symbol := range set.Symbols {
		if symbol.Name == "Tagged" {
			indexed = true
		}
	}
	if !indexed {
		t.Fatalf("symbols = %d, want the tagged package indexed", len(set.Symbols))
	}
}

// A repository written for a newer Go than this build can type-check is not
// loaded, and the pass says so by name. It used to refuse the whole index, so
// one module of a registry of sixty took the other fifty-nine with it; a graph
// that lacks a repository is now one that declares the repository unread, which
// is what a module that does not load has always been.
func TestFullDeclaresARepositoryAboveTheSupportedLanguageVersionAndIndexesTheRest(t *testing.T) {
	current := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(current, "go.mod"), "module example.com/current\n\ngo 1.21\n")
	writeFullFixture(t, filepath.Join(current, "fixture.go"), "package fixture\n\nfunc Greeting() string { return \"hello\" }\n")
	future := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(future, "go.mod"), "module example.com/future\n\ngo 1.99.0\n")
	writeFullFixture(t, filepath.Join(future, "fixture.go"), "package fixture\n\nfunc Unreadable() string { return \"hello\" }\n")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "current", Path: current, RealPath: current, Languages: []string{"go"}},
			{Name: "future", Path: future, RealPath: future, Languages: []string{"go"}},
		},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the readable repository indexed", err)
	}
	names := make(map[string]bool)
	for _, symbol := range set.Symbols {
		names[symbol.Name] = true
	}
	if !names["Greeting"] || names["Unreadable"] {
		t.Fatalf("symbols = %v, want Greeting from the readable repository and nothing from the other", names)
	}
	if report.GoModulesNotLoaded != 1 || report.GoModules != 2 {
		t.Fatalf("GoModules = %d, not loaded = %d, want 2 and 1", report.GoModules, report.GoModulesNotLoaded)
	}
	wantRead := "future: example.com/future: MODULE_NOT_LOADED: requires go 1.99.0 and this build type-checks with go " + goworkspace.LanguageVersion()
	if len(report.GoModulesNotRead) != 1 || !strings.HasPrefix(report.GoModulesNotRead[0], wantRead) {
		t.Fatalf("GoModulesNotRead = %q, want one line starting %q", report.GoModulesNotRead, wantRead)
	}
	declared := 0
	for _, unresolved := range set.Unresolved {
		if unresolved.Reason == "MODULE_NOT_LOADED" && unresolved.RequestedPackage == "example.com/future" {
			declared++
		}
	}
	if declared != 1 {
		t.Fatalf("unresolved MODULE_NOT_LOADED rows for example.com/future = %d, want 1", declared)
	}
}

// With nothing else to read, the pass still finishes: the only Go repository is
// declared unread and the pass has no module to load.
func TestFullWithOnlyARepositoryAboveTheSupportedLanguageVersionStillFinishes(t *testing.T) {
	future := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(future, "go.mod"), "module example.com/future\n\ngo 1.99.0\n")
	writeFullFixture(t, filepath.Join(future, "fixture.go"), "package fixture\n")

	_, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "future", Path: future, RealPath: future, Languages: []string{"go"}},
		},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the pass to finish with the repository declared unread", err)
	}
	if report.GoModulesNotLoaded != 1 {
		t.Fatalf("not loaded = %d, want the one repository declared", report.GoModulesNotLoaded)
	}
}

// A repository indexed by several passes -- one per Go module, plus
// TypeScript -- must still declare each language once. The merge carries the
// languages of both sides, so a union appended on top of them multiplies every
// entry by the number of merged fact sets, and the count reaches the published
// snapshot.
func TestFullReportsEachRepositoryLanguageOnce(t *testing.T) {
	root := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(root, "go.mod"), "module example.com/multi\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(root, "fixture.go"), "package fixture\n\nfunc Greeting() string { return \"hello\" }\n")
	writeFullFixture(t, filepath.Join(root, "tools", "go.mod"), "module example.com/multi/tools\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(root, "tools", "tool.go"), "package tools\n\nfunc Name() string { return \"tool\" }\n")

	set, _, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{
			Name: "multi", Path: root, RealPath: root, Languages: []string{"go"},
		}},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if len(set.Repositories) != 1 {
		t.Fatalf("repositories = %#v, want one", set.Repositories)
	}
	seen := make(map[facts.Language]int)
	for _, language := range set.Repositories[0].Languages {
		seen[language]++
	}
	for language, count := range seen {
		if count != 1 {
			t.Fatalf("language %q declared %d times: %#v", language, count, set.Repositories[0].Languages)
		}
	}
}

// Two repositories that never name each other must not share a build list.
// One workspace resolves a single minimum version selection for everything it
// uses, so a dependency bumped in one repository changes the versions selected
// for the other, and a version neither downloaded breaks both loads at once.
// A repository that does require the other still resolves through one
// workspace, because that is what makes the cross-repository edge exact.
func TestFullIsolatesRepositoriesThatDoNotReachEachOther(t *testing.T) {
	independent := func(t *testing.T) []workspace.Repository {
		t.Helper()
		root := testsupport.TempDir(t)
		alone := filepath.Join(root, "alone")
		other := filepath.Join(root, "other")
		writeFullFixture(t, filepath.Join(alone, "go.mod"), "module example.com/alone\n\ngo 1.24\n")
		writeFullFixture(t, filepath.Join(alone, "alone.go"), "package alone\n\nfunc Alone() string { return \"alone\" }\n")
		writeFullFixture(t, filepath.Join(other, "go.mod"), "module example.com/other\n\ngo 1.24\n")
		writeFullFixture(t, filepath.Join(other, "other.go"), "package other\n\nfunc Other() string { return \"other\" }\n")
		return []workspace.Repository{
			{Name: "alone", Path: alone, RealPath: alone, Languages: []string{"go"}},
			{Name: "other", Path: other, RealPath: other, Languages: []string{"go"}},
		}
	}

	workFile := filepath.Join(testsupport.TempDir(t), "go.work")
	_, report, err := Full(context.Background(), FullOptions{
		Repositories: independent(t), SyntheticWorkFile: workFile,
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if report.GoModules != 2 || report.GoWorkspaces != 0 {
		t.Fatalf("report = %+v, want two modules and no shared workspace", report)
	}

	root := testsupport.TempDir(t)
	provider := filepath.Join(root, "provider")
	consumer := filepath.Join(root, "consumer")
	writeFullFixture(t, filepath.Join(provider, "go.mod"), "module example.com/provider\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(provider, "value.go"), "package provider\n\n// Value is the shared fact.\nconst Value = 41\n")
	writeFullFixture(t, filepath.Join(consumer, "go.mod"), "module example.com/consumer\n\ngo 1.24\n\nrequire example.com/provider v0.0.0\n")
	writeFullFixture(t, filepath.Join(consumer, "main.go"), "package consumer\n\nimport \"example.com/provider\"\n\n// Total reads the provider.\nfunc Total() int { return provider.Value }\n")

	shared := filepath.Join(testsupport.TempDir(t), "go.work")
	_, report, err = Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "provider", Path: provider, RealPath: provider, Languages: []string{"go"}},
			{Name: "consumer", Path: consumer, RealPath: consumer, Languages: []string{"go"}},
		},
		SyntheticWorkFile: shared,
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	if report.GoWorkspaces != 1 {
		t.Fatalf("workspaces = %d, want one shared workspace", report.GoWorkspaces)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("shared workspace %q: %v", shared, err)
	}
}

// The units run concurrently, so the published graph must not depend on the
// order they finished. Merging follows the order of the units, and the same
// corpus indexed twice has to produce byte-identical facts -- that equality is
// what makes the concurrency safe to ship.
func TestFullProducesTheSameFactsOnEveryRun(t *testing.T) {
	root := testsupport.TempDir(t)
	for index := range 6 {
		module := filepath.Join(root, fmt.Sprintf("svc-%d", index))
		writeFullFixture(t, filepath.Join(module, "go.mod"),
			fmt.Sprintf("module example.com/svc%d\n\ngo 1.24\n", index))
		writeFullFixture(t, filepath.Join(module, "a.go"),
			fmt.Sprintf("package svc%d\n\n// Value is a fact.\nfunc Value() int { return %d }\n", index, index))
	}
	repositories := make([]workspace.Repository, 0, 6)
	for index := range 6 {
		module := filepath.Join(root, fmt.Sprintf("svc-%d", index))
		repositories = append(repositories, workspace.Repository{
			Name: fmt.Sprintf("svc-%d", index), Path: module, RealPath: module, Languages: []string{"go"},
		})
	}

	encode := func(t *testing.T) string {
		t.Helper()
		set, _, err := Full(context.Background(), FullOptions{
			Repositories:      repositories,
			SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
		})
		if err != nil {
			t.Fatalf("Full() error = %v", err)
		}
		encoded, err := json.Marshal(set)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		return string(encoded)
	}
	first := encode(t)
	for range 3 {
		if again := encode(t); again != first {
			t.Fatal("two runs of the same corpus produced different facts")
		}
	}
}

// A budget of one is the sequential pass. It has to produce exactly what the
// concurrent one does, or the concurrency changed the graph.
func TestFullIsIndifferentToTheConcurrencyBudget(t *testing.T) {
	root := testsupport.TempDir(t)
	for index := range 4 {
		module := filepath.Join(root, fmt.Sprintf("svc-%d", index))
		writeFullFixture(t, filepath.Join(module, "go.mod"),
			fmt.Sprintf("module example.com/svc%d\n\ngo 1.24\n", index))
		writeFullFixture(t, filepath.Join(module, "a.go"),
			fmt.Sprintf("package svc%d\n\nfunc Value() int { return %d }\n", index, index))
	}
	repositories := make([]workspace.Repository, 0, 4)
	for index := range 4 {
		module := filepath.Join(root, fmt.Sprintf("svc-%d", index))
		repositories = append(repositories, workspace.Repository{
			Name: fmt.Sprintf("svc-%d", index), Path: module, RealPath: module, Languages: []string{"go"},
		})
	}

	encode := func(t *testing.T, loads int) string {
		t.Helper()
		set, _, err := Full(context.Background(), FullOptions{
			Repositories:      repositories,
			SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
			GoMaximumLoads:    loads,
		})
		if err != nil {
			t.Fatalf("Full(loads=%d) error = %v", loads, err)
		}
		encoded, err := json.Marshal(set)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		return string(encoded)
	}
	if encode(t, 1) != encode(t, 8) {
		t.Fatal("the concurrency budget changed the facts")
	}
}

// A module the loader cannot read must not decide whether every other
// repository gets a graph. Its facts are absent -- they would not be
// trustworthy -- and the reason is declared where a consumer can find it.
func TestFullIsolatesAModuleThatCannotLoad(t *testing.T) {
	root := testsupport.TempDir(t)
	healthy := filepath.Join(root, "healthy")
	writeFullFixture(t, filepath.Join(healthy, "go.mod"), "module example.com/healthy\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(healthy, "a.go"), "package healthy\n\nfunc Healthy() int { return 1 }\n")
	broken := filepath.Join(root, "broken")
	writeFullFixture(t, filepath.Join(broken, "go.mod"), "module example.com/broken\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(broken, "a.go"),
		"package broken\n\nimport \"example.com/absent/dependency\"\n\nfunc Broken() int { return dependency.Value }\n")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "healthy", Path: healthy, RealPath: healthy, Languages: []string{"go"}},
			{Name: "broken", Path: broken, RealPath: broken, Languages: []string{"go"}},
		},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the healthy repository indexed", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoModulesNotLoaded != 1 {
		t.Fatalf("modules not loaded = %d, want exactly the broken one", report.GoModulesNotLoaded)
	}
	// The count says one module is missing; the line says which and why,
	// and it is the only place a reader of the report can learn it.
	if len(report.GoModulesNotRead) != 1 {
		t.Fatalf("modules not read = %q, want exactly example.com/broken", report.GoModulesNotRead)
	}
	for _, want := range []string{"example.com/broken", "MODULE_NOT_LOADED", "absent/dependency"} {
		if strings.Contains(report.GoModulesNotRead[0], want) {
			continue
		}
		t.Fatalf("module not read = %q, want it to name %q", report.GoModulesNotRead[0], want)
	}

	declared := false
	for _, entry := range set.Unresolved {
		if entry.Reason == "MODULE_NOT_LOADED" && entry.RequestedPackage == "example.com/broken" {
			declared = true
			if !strings.Contains(entry.Detail, "absent/dependency") {
				t.Fatalf("detail = %q, want the observed diagnostic", entry.Detail)
			}
		}
	}
	if !declared {
		t.Fatalf("unresolved = %#v, want the module declared", set.Unresolved)
	}
	healthySymbols, brokenSymbols := 0, 0
	for _, symbol := range set.Symbols {
		switch symbol.Name {
		case "Healthy":
			healthySymbols++
		case "Broken":
			brokenSymbols++
		}
	}
	if healthySymbols != 1 {
		t.Fatal("the healthy repository lost its symbols to its neighbour")
	}
	if brokenSymbols != 0 {
		t.Fatal("a module that did not load contributed facts anyway")
	}
}

// A go.mod that names a module and holds no Go is not a failure, and used to
// be a fatal one: it took every repository down with it.
//
// Hugo names its themes with a go.mod, and so do several other tools. The
// directory is Go-shaped and contains no Go, which the loader reports as
// ErrNoPackages -- and a whole index refused to run because of one, in a
// repository that had the directory in its own exclusions.
//
// It is counted rather than published. MODULE_NOT_LOADED is for something
// missing that could be fetched; there is nothing to fetch here, and an
// unresolved reference no `go mod download` can clear is one somebody would
// keep trying to clear.
func TestFullSkipsAModuleThatHoldsNoGo(t *testing.T) {
	root := testsupport.TempDir(t)
	healthy := filepath.Join(root, "healthy")
	writeFullFixture(t, filepath.Join(healthy, "go.mod"), "module example.com/healthy\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(healthy, "a.go"), "package healthy\n\nfunc Healthy() int { return 1 }\n")
	// A Hugo site, in the shape Hugo actually writes it: a module directive
	// and no Go anywhere beneath.
	site := filepath.Join(root, "site")
	writeFullFixture(t, filepath.Join(site, "go.mod"), "module example.com/site\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(site, "config.toml"), "baseURL = \"https://example.com\"\n")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "healthy", Path: healthy, RealPath: healthy, Languages: []string{"go"}},
			{Name: "site", Path: site, RealPath: site, Languages: []string{"go"}},
		},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the Go-less module skipped rather than fatal", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.GoModulesNotLoaded != 1 {
		t.Fatalf("modules not loaded = %d, want the Go-less one counted", report.GoModulesNotLoaded)
	}
	if len(report.GoModulesNotRead) != 1 {
		t.Fatalf("modules not read = %q, want exactly example.com/site", report.GoModulesNotRead)
	}
	for _, want := range []string{"example.com/site", "NO_GO_PACKAGES"} {
		if strings.Contains(report.GoModulesNotRead[0], want) {
			continue
		}
		t.Fatalf("module not read = %q, want it to name %q", report.GoModulesNotRead[0], want)
	}
	// Counted, but not filed as something to go and fetch.
	for _, entry := range set.Unresolved {
		if entry.RequestedPackage == "example.com/site" {
			t.Fatalf("a module with no Go was published as unresolved: %#v", entry)
		}
	}
	healthySymbols := 0
	for _, symbol := range set.Symbols {
		if symbol.Name == "Healthy" {
			healthySymbols++
		}
	}
	if healthySymbols != 1 {
		t.Fatal("the healthy repository lost its symbols to a directory that is not Go")
	}
}

// An analyzer this machine does not have is a fact about the machine, not about
// the code, and it must not decide whether every other repository gets a graph.
//
// A Dart repository registered on a laptop without Dart failed the whole index:
// five repositories, four of which had nothing to do with Dart. It is the same
// judgement indexGoModule already makes about a module that will not load.
func TestFullSkipsARepositoryWhoseAnalyzerIsNotInstalled(t *testing.T) {
	root := testsupport.TempDir(t)
	healthy := filepath.Join(root, "healthy")
	writeFullFixture(t, filepath.Join(healthy, "go.mod"), "module example.com/healthy\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(healthy, "a.go"), "package healthy\n\nfunc Healthy() int { return 1 }\n")
	flutter := filepath.Join(root, "flutter")
	writeFullFixture(t, filepath.Join(flutter, "pubspec.yaml"), "name: example\n")
	writeFullFixture(t, filepath.Join(flutter, "lib", "main.dart"), "void main() {}\n")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{
			{Name: "healthy", Path: healthy, RealPath: healthy, Languages: []string{"go"}},
			{Name: "flutter", Path: flutter, RealPath: flutter, Languages: []string{"dart"}},
		},
		// A command that is not on any PATH, which is exactly what a laptop
		// without Dart looks like to the loader.
		DartAnalyzer:      "kivgraph-no-such-dart-analyzer",
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the Go repository indexed anyway", err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("full facts validation error = %v", err)
	}
	if report.DartRepositoriesNotLoaded != 1 {
		t.Fatalf("dart repositories not loaded = %d, want the one whose analyzer is absent",
			report.DartRepositoriesNotLoaded)
	}
	foundFailure := false
	for _, row := range set.Unresolved {
		if row.RepositoryKey == facts.RepositoryKey("flutter") && row.Language == facts.LanguageDart &&
			row.Reason == "ANALYZER_UNAVAILABLE" && row.FileKey == "" {
			foundFailure = true
		}
	}
	if !foundFailure {
		t.Fatalf("missing Dart analyzer not recorded: %+v", set.Unresolved)
	}
	healthySymbols := 0
	for _, symbol := range set.Symbols {
		if symbol.Name == "Healthy" {
			healthySymbols++
		}
	}
	if healthySymbols != 1 {
		t.Fatal("a missing Dart analyzer took an unrelated Go repository down with it")
	}
}

// A pass ends when its slowest unit ends, so the queue is drained longest
// first. The weight is a proxy over the files a unit will read, and the only
// thing that matters is that the heavy unit is not left for last.
func TestAnalysisQueueStartsWithTheHeaviestUnit(t *testing.T) {
	units := []analysisUnit{
		{repository: workspace.Repository{Name: "small"}, pkg: typeScriptPackageUnit{files: 3}},
		{repository: workspace.Repository{Name: "huge"}, pkg: typeScriptPackageUnit{files: 900}},
		{repository: workspace.Repository{Name: "medium"}, pkg: typeScriptPackageUnit{files: 40}},
	}
	if units[1].weight() <= units[2].weight() || units[2].weight() <= units[0].weight() {
		t.Fatalf("weights = %d/%d/%d, want the file counts to order the queue",
			units[0].weight(), units[1].weight(), units[2].weight())
	}

	var order []string
	_, _, _, _, err := analyse(context.Background(), FullOptions{
		TypeScriptMaximumWorkers: 1,
		Progress: func(event ProgressEvent) {
			if event.Started {
				order = append(order, event.Repository)
			}
		},
	}, units, analysisInputs{})
	// The units have no project, so the worker fails; the dispatch order is
	// still observable and is what this defends.
	if err == nil {
		t.Skip("the fixture units unexpectedly analysed")
	}
	if len(order) == 0 || order[0] != "huge" {
		t.Fatalf("dispatch order = %v, want the heaviest unit first", order)
	}
}

// A package name two manifests declare is an ambiguity, not a broken index:
// the pass completes, the name provides nothing, and the graph says so. The
// alternative -- what this used to do -- is that a fixture or a vendored copy
// anywhere in a repository makes every other repository unindexable.
func TestFullDeclaresAmbiguousTypeScriptPackages(t *testing.T) {
	root := testsupport.TempDir(t)
	for _, unit := range []struct{ directory, name string }{
		{"a", "@fixture/same"}, {"b", "@fixture/same"}, {"c", "@fixture/unique"},
	} {
		packageRoot := filepath.Join(root, unit.directory)
		writeFullFixture(t, filepath.Join(packageRoot, "package.json"), fmt.Sprintf(`{"name":"%s","version":"1.0.0"}`, unit.name))
		writeFullFixture(t, filepath.Join(packageRoot, "tsconfig.json"), `{"compilerOptions":{"strict":true}}`)
		writeFullFixture(t, filepath.Join(packageRoot, "src", "index.ts"), "export const value = 1;\n")
	}

	discovered, err := discoverTypeScriptPackages(context.Background(), []workspace.Repository{{
		Name: "repo", Path: root, RealPath: root, Languages: []string{"typescript"},
	}}, false)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v", err)
	}
	packages, conflicts := discovered.packages, discovered.conflicts
	if len(conflicts) != 1 || conflicts[0].conflict.Name != "@fixture/same" {
		t.Fatalf("conflicts = %#v, want the duplicated name", conflicts)
	}
	names := make([]string, 0, len(packages))
	for _, unit := range packages {
		names = append(names, unit.packageValue.Name)
	}
	if !equalStringSlices(names, []string{"@fixture/unique"}) {
		t.Fatalf("packages = %v, want only the unambiguous package", names)
	}

	set := ambiguousPackageFacts(conflicts[0])
	if err := set.Validate(); err != nil {
		t.Fatalf("ambiguity facts validation error = %v", err)
	}
	entry := set.Unresolved[0]
	if entry.Reason != "AMBIGUOUS_PACKAGE_PROVIDER" || entry.RequestedPackage != "@fixture/same" {
		t.Fatalf("unresolved = %#v, want the ambiguous name declared", entry)
	}
	if !strings.Contains(entry.Detail, "package.json") {
		t.Fatalf("detail = %q, want the observed manifests", entry.Detail)
	}
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestDiscoverTypeScriptPackagesUsesEachProjectAndSkipsUnconfiguredPackages(t *testing.T) {
	root := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages:\n  - packages/*\n")
	writeFullFixture(t, filepath.Join(root, "package.json"), `{"name":"@example/root"}`)
	packageNames := []struct {
		name      string
		directory string
	}{
		{name: "@example/a", directory: "a"},
		{name: "@example/b", directory: "b"},
	}
	for _, packageInfo := range packageNames {
		packageRoot := filepath.Join(root, "packages", packageInfo.directory)
		writeFullFixture(t, filepath.Join(packageRoot, "package.json"), fmt.Sprintf(`{"name":"%s"}`, packageInfo.name))
		writeFullFixture(t, filepath.Join(packageRoot, "tsconfig.json"), `{"compilerOptions":{"strict":true}}`)
	}

	discovered, err := discoverTypeScriptPackages(context.Background(), []workspace.Repository{{
		Name: "repo", Path: root, RealPath: root, Languages: []string{"typescript"},
	}}, false)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v", err)
	}
	packages := discovered.packages
	if len(discovered.conflicts) != 0 {
		t.Fatalf("conflicts = %#v, want none", discovered.conflicts)
	}
	if len(packages) != 2 {
		t.Fatalf("packages = %#v, want only configured package projects", packages)
	}
	for index, packageInfo := range packageNames {
		if packages[index].packageValue.Name != packageInfo.name {
			t.Fatalf("packages[%d].Name = %q, want %q", index, packages[index].packageValue.Name, packageInfo.name)
		}
		wantProject := filepath.Join(root, "packages", packageInfo.directory, "tsconfig.json")
		if packages[index].packageValue.ProjectPath != wantProject {
			t.Fatalf("packages[%d].ProjectPath = %q, want %q", index, packages[index].packageValue.ProjectPath, wantProject)
		}
	}
}

func TestFullRejectsGoIndexWithoutSyntheticWorkFile(t *testing.T) {
	root := testsupport.TempDir(t)
	set, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{
			Name:      "fixture",
			Path:      root,
			RealPath:  root,
			Languages: []string{"go"},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "synthetic Go work file is required") {
		t.Fatalf("Full() error = %v, want missing synthetic work file", err)
	}
	if len(set.Repositories) != 0 || report.GoRepositories != 1 {
		t.Fatalf("partial full result = set=%+v report=%+v", set, report)
	}
}

func TestFullRejectsUnsupportedLanguageBeforeIndexing(t *testing.T) {
	_, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{
			Name:      "fixture",
			Path:      "/does/not/matter",
			RealPath:  "/does/not/matter",
			Languages: []string{"brainfuck"},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), `unsupported language "brainfuck"`) {
		t.Fatalf("Full() error = %v, want unsupported language", err)
	}
	if report.GoRepositories != 0 || report.TypeScriptRepositories != 0 || report.RustRepositories != 0 {
		t.Fatalf("report after unsupported language = %+v, want no work", report)
	}
}

func writeFullFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create fixture directory %q: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write fixture %q: %v", path, err)
	}
}

// TestMergeSetsUnionsTheLanguagesOfEveryUnit keeps a repository that holds
// both languages from losing one of them. Each unit declares only the
// language it analysed, and the merge keeps the first record of a key: a
// repository whose Go module happened to be merged before its TypeScript
// package would otherwise be published as a Go-only repository.
func TestMergeSetsUnionsTheLanguagesOfEveryUnit(t *testing.T) {
	repository := func(key string, languages ...facts.Language) facts.Set {
		return facts.Set{Repositories: []facts.Repository{{
			Key: key, Name: key, RootPath: "/repos/" + key, Languages: languages,
		}}}
	}

	merged := mergeSets([]facts.Set{
		repository("mixed", facts.LanguageGo),
		repository("go-only", facts.LanguageGo),
		repository("mixed", facts.LanguageTypeScript),
		repository("mixed", facts.LanguageGo),
	}, nil)

	if len(merged.Repositories) != 2 {
		t.Fatalf("repositories = %d, want the duplicate keys merged", len(merged.Repositories))
	}
	byKey := make(map[string][]facts.Language, len(merged.Repositories))
	for _, entry := range merged.Repositories {
		byKey[entry.Key] = entry.Languages
	}
	want := map[string][]facts.Language{
		"go-only": {facts.LanguageGo},
		"mixed":   {facts.LanguageGo, facts.LanguageTypeScript},
	}
	for key, languages := range want {
		if fmt.Sprint(byKey[key]) != fmt.Sprint(languages) {
			t.Fatalf("%s languages = %v, want %v", key, byKey[key], languages)
		}
	}
}

// TestDiscoverTypeScriptPackagesNamesARepositoryWithoutPackages keeps a
// registry entry from suggesting coverage the graph never had. A repository of
// loose .mjs files declares no package, the pipeline discovers packages, and
// the pass used to report nothing at all about it.
func TestDiscoverTypeScriptPackagesNamesARepositoryWithoutPackages(t *testing.T) {
	loose := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(loose, "tool.mjs"), "export const tool = 1\n")

	named := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(named, "package.json"),
		`{"name":"@probe/named","version":"1.0.0","main":"src/index.ts","types":"src/index.ts"}`)
	writeFullFixture(t, filepath.Join(named, "tsconfig.json"), `{"compilerOptions":{"strict":true}}`)
	writeFullFixture(t, filepath.Join(named, "src", "index.ts"), "export const named = 1\n")

	discovered, err := discoverTypeScriptPackages(context.Background(), []workspace.Repository{
		{Name: "loose", Path: loose, RealPath: loose, Languages: []string{"javascript"}},
		{Name: "named", Path: named, RealPath: named, Languages: []string{"typescript"}},
	}, false)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v", err)
	}
	if len(discovered.packages) != 1 {
		t.Fatalf("packages = %d, want only the repository that declares one", len(discovered.packages))
	}
	if len(discovered.withoutPackages) != 1 || discovered.withoutPackages[0] != "loose" {
		t.Fatalf("withoutPackages = %v, want the repository that declares none named",
			discovered.withoutPackages)
	}
}

// unclaimedMonorepo is a workspace whose two packages each own only `src`, so
// `packages/core/tests` and the repository's own `scripts` belong to no
// TypeScript program. There is deliberately no root manifest: the enclosing
// package of `scripts/tool.ts` is then nothing at all, which is the case that
// has to be named rather than dropped.
func unclaimedMonorepo(t *testing.T) workspace.Repository {
	t.Helper()
	root := testsupport.TempDir(t)
	for _, name := range []string{"core", "util"} {
		packageRoot := filepath.Join(root, "packages", name)
		writeFullFixture(t, filepath.Join(packageRoot, "package.json"),
			fmt.Sprintf(`{"name":"@fixture/%s","version":"1.0.0"}`, name))
		writeFullFixture(t, filepath.Join(packageRoot, "tsconfig.json"),
			`{"compilerOptions":{"strict":true},"include":["src/**/*.ts"]}`)
		writeFullFixture(t, filepath.Join(packageRoot, "src", "index.ts"), "export const value = 1\n")
	}
	writeFullFixture(t, filepath.Join(root, "packages", "core", "tests", "index.test.ts"),
		"export const covered = 1\n")
	writeFullFixture(t, filepath.Join(root, "scripts", "tool.ts"), "export const tool = 1\n")
	return workspace.Repository{
		Name: "repo", Path: root, RealPath: root, Languages: []string{"typescript"},
	}
}

// TestDiscoverTypeScriptPackagesLeavesUnclaimedSourcesAloneByDefault is the
// half of the contract that says the key changes nothing when it is off: no
// unit carries a file, so no worker invocation carries an argument.
func TestDiscoverTypeScriptPackagesLeavesUnclaimedSourcesAloneByDefault(t *testing.T) {
	repository := unclaimedMonorepo(t)

	discovered, err := discoverTypeScriptPackages(
		context.Background(), []workspace.Repository{repository}, false,
	)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v", err)
	}
	for _, unit := range discovered.packages {
		if len(unit.unclaimed) != 0 {
			t.Fatalf("package %q carries %v with the key off",
				unit.packageValue.Name, unit.unclaimed)
		}
	}
	if len(discovered.unclaimedWithoutPackage) != 0 {
		t.Fatalf("unclaimedWithoutPackage = %v with the key off",
			discovered.unclaimedWithoutPackage)
	}
}

// TestDiscoverTypeScriptPackagesAttributesUnclaimedSourcesToTheEnclosingPackage
// defends the attribution: a file is analysed beside the project of the
// package that encloses it, so `packages/core/tests` belongs to `@fixture/core`
// and to nothing else, and a file no package encloses is named instead of
// being quietly attributed to whichever unit happened to come first.
func TestDiscoverTypeScriptPackagesAttributesUnclaimedSourcesToTheEnclosingPackage(t *testing.T) {
	repository := unclaimedMonorepo(t)

	discovered, err := discoverTypeScriptPackages(
		context.Background(), []workspace.Repository{repository}, true,
	)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v", err)
	}
	attributed := make(map[string][]string, len(discovered.packages))
	for _, unit := range discovered.packages {
		attributed[unit.packageValue.Name] = unit.unclaimed
	}
	want := map[string][]string{
		"@fixture/core": {
			filepath.Join(repository.RealPath, "packages", "core", "tests", "index.test.ts"),
		},
		"@fixture/util": nil,
	}
	if !reflect.DeepEqual(attributed, want) {
		t.Fatalf("attributed = %#v, want %#v", attributed, want)
	}
	orphans := []string{filepath.Join(repository.RealPath, "scripts", "tool.ts")}
	if !slices.Equal(discovered.unclaimedWithoutPackage, orphans) {
		t.Fatalf("unclaimedWithoutPackage = %v, want %v",
			discovered.unclaimedWithoutPackage, orphans)
	}
}

// A package that declares no project is read all the same, key or no key: its
// TypeScript is a unit of its own, through a project written for the pass.
// What the key decides is only what a declared project leaves out.
func TestDiscoverTypeScriptPackagesReadsAPackageThatDeclaresNoProject(t *testing.T) {
	repository := unclaimedMonorepo(t)
	root := repository.RealPath
	writeFullFixture(t, filepath.Join(root, "packages", "client", "package.json"),
		`{"name":"@fixture/client","version":"1.0.0"}`)
	writeFullFixture(t, filepath.Join(root, "packages", "client", "src", "index.ts"), "export const client = 1\n")
	// A manifest and nothing to read: not a unit, and not a failure.
	writeFullFixture(t, filepath.Join(root, "packages", "empty", "package.json"),
		`{"name":"@fixture/empty","version":"1.0.0"}`)

	for _, includeUnclaimed := range []bool{false, true} {
		discovered, err := discoverTypeScriptPackages(
			context.Background(), []workspace.Repository{repository}, includeUnclaimed,
		)
		if err != nil {
			t.Fatalf("discoverTypeScriptPackages(%t) error = %v", includeUnclaimed, err)
		}
		type read struct {
			projectless bool
			files       []string
		}
		got := make(map[string]read, len(discovered.packages))
		for _, unit := range discovered.packages {
			got[unit.packageValue.Name] = read{unit.projectless, unit.unclaimed}
		}
		want := map[string]read{
			"@fixture/client": {true, []string{filepath.Join(root, "packages", "client", "src", "index.ts")}},
			"@fixture/core":   {},
			"@fixture/util":   {},
		}
		if includeUnclaimed {
			want["@fixture/core"] = read{false, []string{filepath.Join(root, "packages", "core", "tests", "index.test.ts")}}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("with the key %t: read = %#v, want %#v", includeUnclaimed, got, want)
		}
		inferred := []string{"repo: @fixture/client: declares no project, so its 1 file(s) are read under compiler options Kivgraph chose"}
		if !slices.Equal(discovered.inferred, inferred) {
			t.Fatalf("inferred = %q, want %q", discovered.inferred, inferred)
		}
	}
}

// Telling which files no project claims resolves every project, and a
// project whose `extends` names a dependency nobody installed does not
// resolve. With the key off that is nobody's question: the packages that
// declare a project are read as before and the pass says what it skipped.
// With the key on it is the question asked, and it fails as it did.
func TestDiscoverTypeScriptPackagesSurvivesAProjectItCannotResolve(t *testing.T) {
	repository := unclaimedMonorepo(t)
	root := repository.RealPath
	writeFullFixture(t, filepath.Join(root, "site", "package.json"), `{"name":"@fixture/site","version":"1.0.0"}`)
	writeFullFixture(t, filepath.Join(root, "site", "tsconfig.json"), `{"extends":"not-installed/tsconfig"}`)
	writeFullFixture(t, filepath.Join(root, "site", "src", "index.ts"), "export const site = 1\n")
	writeFullFixture(t, filepath.Join(root, "packages", "client", "package.json"),
		`{"name":"@fixture/client","version":"1.0.0"}`)
	writeFullFixture(t, filepath.Join(root, "packages", "client", "src", "index.ts"), "export const client = 1\n")

	discovered, err := discoverTypeScriptPackages(context.Background(), []workspace.Repository{repository}, false)
	if err != nil {
		t.Fatalf("discoverTypeScriptPackages() error = %v, want the declared packages read", err)
	}
	names := make([]string, 0, len(discovered.packages))
	for _, unit := range discovered.packages {
		names = append(names, unit.packageValue.Name)
	}
	if want := []string{"@fixture/core", "@fixture/site", "@fixture/util"}; !slices.Equal(names, want) {
		t.Fatalf("packages = %q, want %q", names, want)
	}
	if len(discovered.inferred) != 1 || !strings.HasPrefix(discovered.inferred[0], "repo: a package that declares no project is not read") ||
		!strings.Contains(discovered.inferred[0], "not-installed/tsconfig") {
		t.Fatalf("inferred = %q, want the skipped packages and the reason named", discovered.inferred)
	}

	if _, err := discoverTypeScriptPackages(context.Background(), []workspace.Repository{repository}, true); err == nil ||
		!strings.Contains(err.Error(), "not-installed/tsconfig") {
		t.Fatalf("with the key on: error = %v, want the project that does not resolve", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := discoverTypeScriptPackages(cancelled, []workspace.Repository{repository}, false); err == nil {
		t.Fatal("a cancelled pass was reported as discovered")
	}
}

// The worker is told three different things about the packages around the one
// it reads, and each has its own argument: the package itself when the project
// is not its own, a package of the same repository by its root, a package of
// another by its project.
func TestTypeScriptFactsArgumentsNameEachProviderByWhatReachesIt(t *testing.T) {
	here := workspace.Repository{Name: "here", RealPath: filepath.Join("r", "here")}
	there := workspace.Repository{Name: "there", RealPath: filepath.Join("r", "there")}
	unit := func(repository workspace.Repository, name string, projectless bool, files ...string) typeScriptPackageUnit {
		value := workspace.TypeScriptPackage{Name: name, RootPath: filepath.Join(repository.RealPath, name)}
		if !projectless {
			value.ProjectPath = filepath.Join(value.RootPath, "tsconfig.json")
		}
		return typeScriptPackageUnit{repository: repository, packageValue: value, projectless: projectless, unclaimed: files}
	}
	declared := unit(here, "declared", false, "a.ts")
	undeclared := unit(here, "undeclared", true, "b.ts")
	providers := []typeScriptPackageUnit{
		declared, undeclared, unit(there, "built", false), unit(there, "source", true),
	}
	foreign := []string{
		"--provider", "there=" + there.RealPath,
		"--provider-project", "there=" + filepath.Join(there.RealPath, "built", "tsconfig.json"),
	}

	got := typeScriptFactsArguments(declared, providers, declared.packageValue.ProjectPath, "out.json")
	want := slices.Concat(
		[]string{
			"facts", "here", here.RealPath, "out.json", "--project", declared.packageValue.ProjectPath,
			"--sibling", undeclared.packageValue.RootPath,
		},
		foreign, []string{"--unclaimed", "a.ts"},
	)
	if !slices.Equal(got, want) {
		t.Fatalf("a package with a project:\n got %q\nwant %q", got, want)
	}

	got = typeScriptFactsArguments(undeclared, providers, "written.json", "out.json")
	want = slices.Concat(
		[]string{
			"facts", "here", here.RealPath, "out.json", "--project", "written.json",
			"--package-root", undeclared.packageValue.RootPath,
			"--sibling", declared.packageValue.RootPath,
		},
		foreign,
	)
	if !slices.Equal(got, want) {
		t.Fatalf("a package with no project:\n got %q\nwant %q", got, want)
	}
}

// The project written for a package that declares none names its files and
// nothing else, and leaves nothing behind.
func TestWriteProjectForNamesTheFilesOfThePackage(t *testing.T) {
	files := []string{filepath.Join("r", "a.ts"), filepath.Join("r", "b.tsx")}
	path, remove, err := writeProjectFor(typeScriptPackageUnit{unclaimed: files})
	if err != nil {
		t.Fatalf("writeProjectFor() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the written project: %v", err)
	}
	var project struct {
		Files   []string `json:"files"`
		Include []string `json:"include"`
	}
	if err := json.Unmarshal(data, &project); err != nil {
		t.Fatalf("the written project does not parse: %v", err)
	}
	if !slices.Equal(project.Files, files) || project.Include != nil {
		t.Fatalf("project = %+v, want exactly %q", project, files)
	}
	remove()
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the written project is still there: %v", err)
	}
}

// TestNonBlockingDiagnosticsRendersWhatTheLoaderSaid keeps "diagnostics=3"
// from being the whole story. The count used to be the only trace of a
// diagnostic the loader reported without blocking the pass.
func TestNonBlockingDiagnosticsRendersWhatTheLoaderSaid(t *testing.T) {
	errors := []goloader.PackageError{
		{PackageID: "a", PackagePath: "example.com/a", Position: "a.go:3:2", Message: "module lookup disabled", Kind: goloader.ListError},
		{PackageID: "b", PackagePath: "example.com/b", Message: "broken", Kind: goloader.TypeError},
	}
	blocking := []goloader.PackageError{errors[1]}

	rendered := nonBlockingDiagnostics(errors, blocking, "example.com/module")
	if len(rendered) != 1 {
		t.Fatalf("diagnostics = %v, want only the one that did not block", rendered)
	}
	for _, want := range []string{"example.com/a", "a.go:3:2", "LIST", "module lookup disabled"} {
		if !strings.Contains(rendered[0], want) {
			t.Fatalf("diagnostic = %q, want it to name %q", rendered[0], want)
		}
	}
	if nonBlockingDiagnostics(blocking, blocking, "example.com/module") != nil {
		t.Fatalf("a pass whose every diagnostic blocked must report none")
	}
}

// TestMergeSetsStampsProvenanceFromThePass is the guard for a stale
// indexed_commit. Provenance used to be copied into every unit's facts, which
// put it inside the cached fact set: a served entry replayed the commit of the
// pass that wrote it, so list_repositories reported a repository as moved
// while every symbol it held was current. First-wins made it worse than
// stale -- the published commit depended on which unit was merged first, so a
// pass where one unit hit the cache and another missed could publish either
// value.
func TestMergeSetsStampsProvenanceFromThePass(t *testing.T) {
	unit := func(key, staleCommit string, language facts.Language) facts.Set {
		return facts.Set{Repositories: []facts.Repository{{
			Key: facts.RepositoryKey(key), Name: key, RootPath: "/repos/" + key,
			Commit: staleCommit, Branch: "old", Dirty: true,
			Languages: []facts.Language{language},
		}}}
	}

	merged := mergeSets(
		[]facts.Set{
			// A cache hit replays the commit of the pass that wrote it, and a
			// miss carries whatever the unit saw. Neither may decide.
			unit("mixed", "cafe1111", facts.LanguageGo),
			unit("mixed", "beef2222", facts.LanguageTypeScript),
			unit("unregistered", "dead3333", facts.LanguageGo),
		},
		[]workspace.Repository{{
			Name: "mixed", Commit: "b746c53", Branch: "main", Dirty: false,
		}},
	)

	byKey := make(map[string]facts.Repository, len(merged.Repositories))
	for _, entry := range merged.Repositories {
		byKey[entry.Key] = entry
	}
	stamped, found := byKey[facts.RepositoryKey("mixed")]
	if !found {
		t.Fatal("the registered repository is missing from the merge")
	}
	if stamped.Commit != "b746c53" {
		t.Errorf("commit = %q, want the commit this pass read from git", stamped.Commit)
	}
	if stamped.Branch != "main" {
		t.Errorf("branch = %q, want main", stamped.Branch)
	}
	if stamped.Dirty {
		t.Error("dirty is set, but the pass read a clean tree")
	}

	// A repository the pass was not given keeps whatever the units said: the
	// merge invents no provenance it did not observe.
	untouched, found := byKey[facts.RepositoryKey("unregistered")]
	if !found {
		t.Fatal("the unregistered repository was dropped")
	}
	if untouched.Commit != "dead3333" {
		t.Errorf("unregistered commit = %q, want the value its unit carried", untouched.Commit)
	}
}

// A facts payload that cannot be decoded, or that decodes into a set the
// storage layer would refuse, is an error here rather than an empty set.
// DecodeFactsJSON is what a caller uses to read facts back between indexing
// and rebuilding, and an empty set accepted at that boundary would publish a
// generation that silently holds nothing.
func TestDecodeFactsJSONRefusesWhatItCannotStore(t *testing.T) {
	for _, testCase := range [...]struct {
		name string
		data string
		want string
	}{
		{name: "an empty document", data: "", want: "decode facts JSON"},
		{name: "a truncated object", data: `{"repositories":`, want: "decode facts JSON"},
		{name: "a document that is not an object", data: `["repositories"]`, want: "decode facts JSON"},
		{name: "a field of the wrong type", data: `{"symbols":42}`, want: "decode facts JSON"},
		{
			// Well-formed JSON that Validate refuses: a symbol whose
			// file nothing declares cannot be stored, and reporting it
			// as a decode success would move the failure to the load.
			name: "a symbol with no file",
			data: `{"repositories":[],"packages":[],"files":[],` +
				`"symbols":[{"stable_key":"k","file_key":"absent","name":"n"}],` +
				`"evidence":[],"edges":[],"unresolved":[]}`,
			want: "",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			set, err := DecodeFactsJSON([]byte(testCase.data))
			if err == nil {
				t.Fatalf("DecodeFactsJSON(%s) = %+v, want an error", testCase.data, set)
			}
			if testCase.want != "" && !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to name %q", err, testCase.want)
			}
			if !reflect.DeepEqual(set, facts.Set{}) {
				t.Fatalf("DecodeFactsJSON() = %+v alongside an error, want the zero set", set)
			}
		})
	}
}

// The round trip is the contract: what a pass encoded is what a rebuild
// reads, field for field.
func TestDecodeFactsJSONRoundTripsAValidSet(t *testing.T) {
	want := facts.Set{
		Repositories: []facts.Repository{},
		Packages:     []facts.Package{},
		Files:        []facts.File{},
		Symbols:      []facts.Symbol{},
		Evidence:     []facts.Evidence{},
		Edges:        []facts.Edge{},
		Unresolved:   []facts.UnresolvedReference{},
	}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	got, err := DecodeFactsJSON(encoded)
	if err != nil {
		t.Fatalf("DecodeFactsJSON() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DecodeFactsJSON() = %+v, want %+v", got, want)
	}
}

// Every synthetic workspace of one pass is named from the same base, and the
// index goes before the extension rather than after it: the go command
// selects a workspace by the .work suffix, so a file named go.work.2 is not
// one, and removeUnusedWorkFiles would leave it behind for the next pass to
// mistake for the workspace in force.
func TestSiblingWorkFileKeepsTheExtensionLast(t *testing.T) {
	for _, testCase := range [...]struct {
		base  string
		index int
		want  string
	}{
		{base: "/tmp/state/go.work", index: 0, want: "/tmp/state/go.0.work"},
		{base: "/tmp/state/go.work", index: 12, want: "/tmp/state/go.12.work"},
		{base: "go.work", index: 3, want: "go.3.work"},
		// A base with no extension has nowhere to put the index but the
		// end, and the result still has to be distinct per index.
		{base: "/tmp/state/gowork", index: 4, want: "/tmp/state/gowork.4"},
	} {
		if got := siblingWorkFile(testCase.base, testCase.index); got != testCase.want {
			t.Fatalf("siblingWorkFile(%q, %d) = %q, want %q",
				testCase.base, testCase.index, got, testCase.want)
		}
	}
}

// The names a TypeScript unit requested come from all three places a request
// can appear: an import that resolved, one that did not, and a package
// dependency. A name gathered from only some of them would leave the fact
// cache revalidating against a provider list that is missing entries, so a
// package that appeared later would never invalidate the entry.
func TestRequestedTypeScriptPackagesGathersEveryRequest(t *testing.T) {
	payload := facts.TypeScriptPayload{
		Imports: []facts.TypeScriptImport{
			{RequestedPackage: "@scope/resolved"},
			{RequestedPackage: "second-resolved"},
		},
		Unresolved: []facts.TypeScriptUnresolved{{RequestedPackage: "@scope/absent"}},
		Dependencies: []facts.TypeScriptDependency{
			{Package: "@scope/dependency"},
		},
	}
	got := requestedTypeScriptPackages(payload)
	want := []string{"@scope/resolved", "second-resolved", "@scope/absent", "@scope/dependency"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requestedTypeScriptPackages() = %#v, want %#v", got, want)
	}
	// An empty payload requests nothing, and that is an empty list rather
	// than a nil the caller would have to special-case.
	if empty := requestedTypeScriptPackages(facts.TypeScriptPayload{}); len(empty) != 0 {
		t.Fatalf("requestedTypeScriptPackages(empty) = %#v, want nothing", empty)
	}
}

// The worker is looked for beside this executable, which is how a
// distribution bundle finds the one it shipped. Anything that is not a
// runnable file there is not a candidate: a directory of the right name, or a
// file without an execute bit, would otherwise be handed to exec and fail
// later with an error that names neither.
func TestSiblingExecutableAcceptsOnlyARunnableFile(t *testing.T) {
	selfPath, err := os.Executable()
	if err != nil {
		t.Skipf("this platform cannot name the running executable: %v", err)
	}
	directory := filepath.Dir(selfPath)
	// The fixture is written under the name this platform stores a program
	// as, because that is half of what the function under test resolves: on
	// Windows a file called "kivgraph-sibling-runnable" is not a program and
	// the mode this writes it with says nothing about whether it is.
	runnable := "kivgraph-sibling-runnable"
	runnablePath := filepath.Join(directory, executable.Name(runnable))
	if err := os.WriteFile(runnablePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Skipf("the directory holding the test binary is not writable: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(runnablePath) })
	plain := "kivgraph-sibling-plain"
	if err := os.WriteFile(filepath.Join(directory, plain), []byte("not runnable\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(directory, plain)) })
	directoryName := "kivgraph-sibling-directory"
	if err := os.Mkdir(filepath.Join(directory, directoryName), 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(directory, directoryName)) })

	path, found := siblingExecutable(runnable)
	if !found || path != runnablePath {
		t.Fatalf("siblingExecutable(runnable) = %q, %v, want the sibling path and true", path, found)
	}
	for _, name := range [...]string{plain, directoryName, "kivgraph-sibling-absent"} {
		if path, found := siblingExecutable(name); found {
			t.Fatalf("siblingExecutable(%q) = %q, true, want false", name, path)
		}
	}
}

// A `package main` kept out of every build with an ignore constraint is the
// ordinary way a Go repository carries a generator beside the package it
// generates for. It is not a second package: the index completes and the real
// package contributes its symbols.
func TestFullIndexesAPackageBesideAnIgnoredGenerator(t *testing.T) {
	root := testsupport.TempDir(t)
	writeFullFixture(t, filepath.Join(root, "go.mod"), "module example.com/fullfixture\n\ngo 1.24\n")
	writeFullFixture(t, filepath.Join(root, "fixture.go"), "package fixture\n\nfunc Greeting() string { return \"hello\" }\n")
	writeFullFixture(t, filepath.Join(root, "gen.go"), "//go:build ignore\n\npackage main\n\nfunc main() {}\n")

	set, report, err := Full(context.Background(), FullOptions{
		Repositories:      []workspace.Repository{{Name: "fixture", Path: root, RealPath: root, Languages: []string{"go"}}},
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v, want the generator left alone", err)
	}
	if report.GoModulesNotLoaded != 0 || report.GoLoadErrors != 0 || report.GoLoadDiagnostics != 0 {
		t.Fatalf("full report = %+v, want a clean load", report)
	}
	found := false
	for _, symbol := range set.Symbols {
		found = found || symbol.Name == "Greeting"
	}
	if !found {
		t.Fatalf("symbols = %d, want Greeting indexed", len(set.Symbols))
	}
}

// A directory that is not one valid package -- two package names, a file that
// is not Go -- is the go command's to report. It must not stop the index for
// every other repository: the module that holds it is declared not loaded, with
// the reason go gave, and the rest of the pass completes.
func TestFullGoesOnWhenAGoModuleHoldsADirectoryThatIsNotOnePackage(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"two package names":     {"broken/a.go": "package a\n", "broken/b.go": "package b\n"},
		"a file that is not Go": {"broken/bad.go": "this is not go code\n"},
	} {
		t.Run(name, func(t *testing.T) {
			broken := testsupport.TempDir(t)
			writeFullFixture(t, filepath.Join(broken, "go.mod"), "module example.com/broken\n\ngo 1.24\n")
			writeFullFixture(t, filepath.Join(broken, "broken.go"), "package brokenroot\n")
			for file, contents := range files {
				writeFullFixture(t, filepath.Join(broken, file), contents)
			}
			healthy := testsupport.TempDir(t)
			writeFullFixture(t, filepath.Join(healthy, "go.mod"), "module example.com/healthy\n\ngo 1.24\n")
			writeFullFixture(t, filepath.Join(healthy, "healthy.go"), "package healthy\n\nfunc Greeting() string { return \"hello\" }\n")

			set, report, err := Full(context.Background(), FullOptions{
				Repositories: []workspace.Repository{
					{Name: "broken", Path: broken, RealPath: broken, Languages: []string{"go"}},
					{Name: "healthy", Path: healthy, RealPath: healthy, Languages: []string{"go"}},
				},
				SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
			})
			if err != nil {
				t.Fatalf("Full() error = %v, want the pass to complete", err)
			}
			if err := set.Validate(); err != nil {
				t.Fatalf("full facts validation error = %v", err)
			}
			if report.GoModulesNotLoaded != 1 {
				t.Fatalf("full report = %+v, want exactly the broken module declared not loaded", report)
			}
			declared := false
			for _, entry := range set.Unresolved {
				declared = declared || (entry.Reason == "MODULE_NOT_LOADED" && entry.RequestedPackage == "example.com/broken")
			}
			if !declared {
				t.Fatalf("unresolved = %#v, want the broken module declared", set.Unresolved)
			}
			found := false
			for _, symbol := range set.Symbols {
				found = found || symbol.Name == "Greeting"
			}
			if !found {
				t.Fatalf("symbols = %d, want the healthy repository indexed", len(set.Symbols))
			}
		})
	}
}

// The count existed and nothing printed it: a package that left the graph to a
// copy of its own manifest did so in a pass that said PASS and nothing else.
func TestFullNamesTheAmbiguousTypeScriptPackages(t *testing.T) {
	root := testsupport.TempDir(t)
	for _, directory := range []string{"a", "b"} {
		packageRoot := filepath.Join(root, directory)
		writeFullFixture(t, filepath.Join(packageRoot, "package.json"), `{"name":"@fixture/same","version":"1.0.0"}`)
		writeFullFixture(t, filepath.Join(packageRoot, "tsconfig.json"), `{"compilerOptions":{"strict":true}}`)
		writeFullFixture(t, filepath.Join(packageRoot, "src", "index.ts"), "export const value = 1;\n")
	}
	_, report, err := Full(context.Background(), FullOptions{
		Repositories: []workspace.Repository{{Name: "repo", Path: root, RealPath: root, Languages: []string{"typescript"}}},
		// Never started: no package is left to run it on.
		TypeScriptWorker:  "kivgraph-no-such-typescript-worker",
		WorkingDirectory:  root,
		SyntheticWorkFile: filepath.Join(testsupport.TempDir(t), "go.work"),
	})
	if err != nil {
		t.Fatalf("Full() error = %v", err)
	}
	want := []string{"repo: @fixture/same: declared by a/package.json, b/package.json, so none of them is indexed"}
	if report.TypeScriptAmbiguous != 1 || !equalStringSlices(report.TypeScriptAmbiguousPackages, want) {
		t.Errorf("ambiguous = %d, lines = %q, want %q", report.TypeScriptAmbiguous, report.TypeScriptAmbiguousPackages, want)
	}
}
