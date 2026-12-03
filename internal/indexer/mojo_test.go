package indexer

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/mojoloader"
	"github.com/Luqueee/kivgraph/internal/testsupport"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestMojoMissingAnalyzer(t *testing.T) {
	root := testsupport.TempDir(t)
	if err := os.WriteFile(filepath.Join(root, "main.mojo"), []byte("def main():\n    pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var finished ProgressEvent
	set, report, err := Full(t.Context(), FullOptions{
		Repositories:        []workspace.Repository{{Name: "mojo-test", Path: root, RealPath: root, Languages: []string{"mojo"}}},
		MojoAnalyzerCommand: filepath.Join(root, "missing-analyzer"),
		Progress: func(event ProgressEvent) {
			if event.Phase == PhaseMojo && !event.Started {
				finished = event
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.MojoRepositories != 1 || report.MojoRepositoriesNotLoaded != 1 || len(set.Files) != 0 {
		t.Fatalf("missing analyzer: repositories=%d, not loaded=%d, indexed files=%d", report.MojoRepositories, report.MojoRepositoriesNotLoaded, len(set.Files))
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("missing analyzer facts invalid: %v", err)
	}
	if len(set.Unresolved) != 1 {
		t.Fatalf("missing analyzer unresolved = %+v, want one repository failure", set.Unresolved)
	}
	row := set.Unresolved[0]
	if row.RepositoryKey != facts.RepositoryKey("mojo-test") || row.Language != facts.LanguageMojo ||
		row.Reason != "ANALYZER_UNAVAILABLE" || row.FileKey != "" || row.RequestedPackage != "mojo-test" || row.Detail == "" {
		t.Fatalf("missing analyzer unresolved = %+v", row)
	}
	if len(report.SemanticNotRead) != 1 || !strings.Contains(report.SemanticNotRead[0], "ANALYZER_UNAVAILABLE") {
		t.Fatalf("missing analyzer report = %v", report.SemanticNotRead)
	}
	if finished.Repository != "mojo-test" || !strings.Contains(finished.Detail, "analyzer not installed") {
		t.Fatalf("finished progress = %#v, want the missing analyzer diagnostic", finished)
	}
}

func TestMojoIndexBypassesFactCache(t *testing.T) {
	command, err := mojoloader.ResolveCommand("")
	if err != nil {
		t.Skipf("Mojo SDK not installed: %v", err)
	}
	root, cacheDir := testsupport.TempDir(t), testsupport.TempDir(t)
	for name, text := range map[string]string{
		"provider.mojo": "def pick(x: Int) -> Int:\n    return x\n\ndef pick(x: String) -> String:\n    return x\n",
		"consumer.mojo": "from provider import pick as choose\n\ndef main():\n    print(\"🔥\", choose(7))\n",
		"ignored.mojo":  "def ignored():\n    pass\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options := FullOptions{
		Repositories: []workspace.Repository{{
			Name: "mojo-test", Path: root, RealPath: root, Languages: []string{"mojo"}, Exclusions: []string{"ignored.mojo"},
		}},
		MojoAnalyzerCommand: command,
		CacheMode:           CacheOn,
		CacheDirectory:      cacheDir,
		AnalyzerFingerprint: "mojo-cache-test",
	}
	var first facts.Set
	for pass := range 2 {
		set, report, err := Full(t.Context(), options)
		if err != nil {
			t.Fatal(err)
		}
		if report.MojoRepositories != 1 || report.MojoRepositoriesNotLoaded != 0 || report.MojoReferences == 0 || len(set.Files) != 2 {
			t.Fatalf("Mojo index: repositories=%d, not loaded=%d, references=%d, files=%v; diagnostics=%v", report.MojoRepositories, report.MojoRepositoriesNotLoaded, report.MojoReferences, set.Files, report.SemanticNotRead)
		}
		if report.Cache.Hits != 0 || report.Cache.Misses != 1 || report.Cache.Refusals[CacheRefusalExternalInputs] != 1 {
			t.Fatalf("pass %d: cache = %#v, want one bypass", pass, report.Cache)
		}
		if pass == 0 {
			first = set
		} else if !reflect.DeepEqual(set, first) {
			t.Fatal("indexing unchanged Mojo source returned different facts")
		}
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if isCacheFileName(entry.Name()) {
			t.Fatalf("Mojo facts were admitted to the cache: %s", entry.Name())
		}
	}
	byKey := make(map[string]facts.Symbol, len(first.Symbols))
	for _, symbol := range first.Symbols {
		byKey[symbol.Key] = symbol
	}
	found := false
	for _, edge := range first.Edges {
		target := byKey[edge.TargetKey]
		if edge.Kind != facts.CallsDirect || byKey[edge.SourceKey].Name != "main" || target.Name != "pick" {
			continue
		}
		if edge.Confidence != facts.Candidate || target.Start.Line != 1 {
			t.Fatalf("main calls the wrong overload or lacks candidate evidence: edge=%+v target=%+v", edge, target)
		}
		found = true
	}
	if !found {
		t.Fatal("missing candidate cross-file call from main to the aliased pick overload")
	}
}
