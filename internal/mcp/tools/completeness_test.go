package tools

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/hotsnapshot"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

func TestMojoDiagnosticsUncertaintyBoundsReferences(t *testing.T) {
	repository := workspace.Repository{Name: "mojo-app", Path: "/repos/mojo-app"}
	payload := facts.SemanticPayload{
		Version: 1, Language: facts.LanguageMojo, Authoritative: true,
		Files:   []facts.SemanticFile{{Path: "main.mojo"}},
		Symbols: []facts.SemanticSymbol{{ID: "main", File: "main.mojo", Name: "main", QualifiedName: "main", Kind: "function", Signature: "def main()", StartLine: 1, EndLine: 1}},
	}
	set, err := facts.NormalizeSemantic(context.Background(), repository, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Symbols) != 1 || len(set.Unresolved) != 1 {
		t.Fatalf("unexpected normalized facts: symbols=%+v unresolved=%+v", set.Symbols, set.Unresolved)
	}
	symbol, missing := set.Symbols[0], set.Unresolved[0]
	if missing.FileKey != "" {
		t.Fatalf("diagnostic uncertainty is file-scoped: %+v", missing)
	}
	snapshot, err := hotsnapshot.BuildGraphSnapshot(hotsnapshot.LadybugSnapshotRows{
		Repositories: []hotsnapshot.RepositoryRow{{Key: set.Repositories[0].Key, Name: repository.Name, Languages: "mojo"}},
		Packages: []hotsnapshot.PackageRow{{Key: set.Packages[0].Key, RepositoryKey: set.Repositories[0].Key,
			Language: "mojo", Name: set.Packages[0].Name}},
		Files: []hotsnapshot.FileRow{{Key: set.Files[0].Key, RepositoryKey: set.Repositories[0].Key,
			PackageKey: set.Packages[0].Key, Path: "main.mojo", Language: "mojo"}},
		Symbols: []hotsnapshot.SymbolRow{{StableKey: hotsnapshot.StableKey(symbol.Key), CanonicalIdentity: symbol.CanonicalIdentity,
			FileKey: symbol.FileKey, Language: "mojo", Name: symbol.Name, QualifiedName: symbol.QualifiedName,
			Kind: symbol.Kind, StartLine: 1, EndLine: 1}},
		Unresolved: []hotsnapshot.UnresolvedReferenceRow{{Key: "diagnostics", RepositoryKey: missing.RepositoryKey, FileKey: missing.FileKey,
			Language: string(missing.Language), RequestedPackage: missing.RequestedPackage, Reason: missing.Reason, Detail: missing.Detail}},
	}, 1, time.Unix(1_700_000_000, 0).UTC(), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, response, err := findReferences(context.Background(), nil,
		FindReferencesInput{StableKey: symbol.Key, Direction: FindReferencesDirectionIncoming}, hotsnapshot.NewSnapshotStore(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if response.Completeness == nil || response.Completeness.Verdict != VerdictLowerBound {
		t.Fatalf("Mojo reference completeness = %#v, want LOWER_BOUND", response.Completeness)
	}
}

// TestBlastRadiusVerdictTurnsOnOneRecordedFailure is the guard the whole
// contract rests on. A verdict that never moves is decoration: the same query
// against the same graph must answer COMPLETE with nothing recorded, and
// LOWER_BOUND once a single failure that could belong to it exists.
func TestBlastRadiusVerdictTurnsOnOneRecordedFailure(t *testing.T) {
	clean := completenessSnapshot(t, 51)
	_, response, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, clean)
	if err != nil {
		t.Fatalf("get_blast_radius error = %v", err)
	}
	if response.Completeness == nil || response.Completeness.Verdict != VerdictComplete {
		t.Fatalf("clean graph verdict = %#v, want %s", response.Completeness, VerdictComplete)
	}
	if response.Coverage.UnresolvedRelated != 0 {
		t.Fatalf("clean graph unresolved_related = %d, want 0", response.Coverage.UnresolvedRelated)
	}

	// One failed reference that asked for a member of the same name.
	blinded := completenessSnapshot(t, 52, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-core", RepositoryKey: "repo-app", FileKey: "file-app",
		Language: "go", RequestedPackage: "example.com/vendor", RequestedSymbol: "Client.Core",
		Reason: "MODULE_PROVIDER_NOT_FOUND", Detail: "no registered repository provides this module",
		StartLine: 328, StartColumn: 13,
	})
	_, response, err = getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, blinded)
	if err != nil {
		t.Fatalf("get_blast_radius error = %v", err)
	}
	if response.Completeness == nil || response.Completeness.Verdict != VerdictLowerBound {
		t.Fatalf("blinded verdict = %#v, want %s", response.Completeness, VerdictLowerBound)
	}
	if response.Coverage.UnresolvedRelated != 1 {
		t.Fatalf("blinded unresolved_related = %d, want 1", response.Coverage.UnresolvedRelated)
	}
	spots := response.Completeness.BlindSpots
	if len(spots) != 1 {
		t.Fatalf("blind spots = %#v, want exactly the recorded one", spots)
	}
	// The coordinates are the point: an agent must be able to go and look.
	if spots[0].FilePath != "app.go" || spots[0].StartLine != 328 {
		t.Fatalf("blind spot location = %#v, want app.go:328", spots[0])
	}
	if spots[0].Reason != "MODULE_PROVIDER_NOT_FOUND" || spots[0].RequestedSymbol != "Client.Core" {
		t.Fatalf("blind spot evidence = %#v", spots[0])
	}
	if response.Completeness.Fallback == nil || response.Completeness.Fallback.Pattern != `\bCore\b` {
		t.Fatalf("fallback = %#v, want the bounded search that closes the gap", response.Completeness.Fallback)
	}
}

// TestFindReferencesNeverCallsARecordedMissAnAbsence is the guard on the claim
// this tool is bought for. `Caller` is referenced by nothing in this graph, so
// the incoming answer is empty either way -- but with a failure on record that
// asked for that very name, an empty list is a minimum, and the sentence that
// calls it "an absence rather than a miss" would be false.
func TestFindReferencesNeverCallsARecordedMissAnAbsence(t *testing.T) {
	clean := completenessSnapshot(t, 61)
	_, response, err := findReferences(context.Background(), nil,
		FindReferencesInput{StableKey: "sym-caller", Direction: FindReferencesDirectionIncoming}, clean)
	if err != nil {
		t.Fatalf("find_references error = %v", err)
	}
	if response.Total != 0 {
		t.Fatalf("clean graph total = %d, want an empty answer", response.Total)
	}
	if response.Completeness == nil || response.Completeness.Verdict != VerdictComplete {
		t.Fatalf("clean graph verdict = %#v, want %s", response.Completeness, VerdictComplete)
	}
	if !strings.Contains(response.Guidance, "absence rather than a miss") {
		t.Fatalf("clean guidance = %q, want the absence claim the graph supports", response.Guidance)
	}

	blinded := completenessSnapshot(t, 62, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-caller", RepositoryKey: "repo-app", FileKey: "file-app",
		Language: "go", RequestedPackage: "example.com/vendor", RequestedSymbol: "Caller",
		Reason: "TARGET_NOT_INDEXED", Detail: "the definition landed on no declaration",
		StartLine: 12, StartColumn: 4,
	})
	_, response, err = findReferences(context.Background(), nil,
		FindReferencesInput{StableKey: "sym-caller", Direction: FindReferencesDirectionIncoming}, blinded)
	if err != nil {
		t.Fatalf("find_references error = %v", err)
	}
	if response.Completeness == nil || response.Completeness.Verdict != VerdictLowerBound {
		t.Fatalf("blinded verdict = %#v, want %s", response.Completeness, VerdictLowerBound)
	}
	if response.Coverage.UnresolvedRelated != 1 {
		t.Fatalf("blinded unresolved_related = %d, want the recorded failure counted", response.Coverage.UnresolvedRelated)
	}
	if strings.Contains(response.Guidance, "absence rather than a miss") {
		t.Fatalf("blinded guidance = %q, which calls a recorded miss an absence", response.Guidance)
	}
	if !strings.Contains(response.Guidance, "blind_spots") {
		t.Fatalf("blinded guidance = %q, want it to name where to look", response.Guidance)
	}
	// The coordinates are the point: an agent must be able to go and look.
	spots := response.Completeness.BlindSpots
	if len(spots) != 1 || spots[0].FilePath != "app.go" || spots[0].StartLine != 12 {
		t.Fatalf("blind spots = %#v, want app.go:12", spots)
	}
}

// TestInvisibleScopesReportThePackageOnceNotEveryFailureInside closes
// LUQUE-2229. A scope is a package, so enumerating it once per failure inside it
// repeats one fact and charges every answer for the repetition: on this
// repository 165 failures of 5 packages filled the list of 20, reported 145 more
// and cost 91-98 % of every response. Grouping keeps the whole claim -- the
// count says how much is behind each row -- and stops truncating it.
func TestInvisibleScopesReportThePackageOnceNotEveryFailureInside(t *testing.T) {
	rows := make([]hotsnapshot.UnresolvedReferenceRow, 0, 4)
	for index := 0; index < 3; index++ {
		rows = append(rows, hotsnapshot.UnresolvedReferenceRow{
			Key: fmt.Sprintf("unresolved-cgo-%d", index), RepositoryKey: "repo-core", Language: "go",
			RequestedPackage: "example.com/core/procstat", RequestedSymbol: fmt.Sprintf("_Cfunc_probe_%d", index),
			Reason: "DECLARATION_OUTSIDE_REPOSITORY", StartLine: uint32(10 + index),
			Detail: "declared in a Go build cache entry: the package is built from generated or cgo sources",
		})
	}
	rows = append(rows, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-excluded", RepositoryKey: "repo-core", Language: "go",
		RequestedPackage: "example.com/core/benchmarks", Reason: "PACKAGE_NOT_BUILDABLE",
		Detail: "build constraints exclude all Go files in /repo-core/benchmarks",
	})
	store := completenessSnapshot(t, 54, rows...)

	_, response, err := findReferences(context.Background(), nil,
		FindReferencesInput{Name: "Core", Repo: "core"}, store)
	if err != nil {
		t.Fatalf("find_references error = %v", err)
	}
	scopes := response.Completeness.InvisibleScopes
	if len(scopes) != 2 {
		t.Fatalf("invisible scopes = %#v, want one row per package", scopes)
	}
	if response.Completeness.MoreInvisibleScopes != 0 {
		t.Fatalf("more_invisible_scopes = %d, want the whole truth in the answer",
			response.Completeness.MoreInvisibleScopes)
	}
	byPackage := map[string]BlindSpot{}
	for _, scope := range scopes {
		byPackage[scope.RequestedPackage] = scope
	}
	cgo, found := byPackage["example.com/core/procstat"]
	if !found {
		t.Fatalf("invisible scopes = %#v, want the cgo package", scopes)
	}
	if cgo.Occurrences != 3 {
		t.Fatalf("occurrences = %d, want the three failures behind the row", cgo.Occurrences)
	}
	// The symbol and the line belong to one of the three, so reporting either
	// reads as if that one mattered. The count is what a reader can act on.
	if cgo.RequestedSymbol != "" || cgo.StartLine != 0 {
		t.Fatalf("grouped scope = %#v, want no single failure's position", cgo)
	}
	if excluded := byPackage["example.com/core/benchmarks"]; excluded.Occurrences != 1 {
		t.Fatalf("single-failure scope = %#v, want one occurrence", excluded)
	}
	// A detail that names no directory must not become a path to sweep: the
	// fallback is a recovery action, and "a Go build cache entry: ..." is prose.
	fallback := response.Completeness.Fallback
	if fallback == nil || len(fallback.Paths) != 1 || fallback.Paths[0] != "/repo-core/benchmarks" {
		t.Fatalf("fallback paths = %#v, want only the directory a detail named", fallback)
	}
}

// TestCompletenessSeparatesAFailedReferenceFromAnUnreadableScope keeps the two
// apart: one bounds an answer about a symbol, the other bounds every answer
// about the repository. The snapshot tells them apart by whether the failure
// names a file, not by matching reason strings.
func TestCompletenessSeparatesAFailedReferenceFromAnUnreadableScope(t *testing.T) {
	store := completenessSnapshot(t, 53, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-scope", RepositoryKey: "repo-core", Language: "go",
		RequestedPackage: "example.com/core/benchmarks", Reason: "PACKAGE_NOT_BUILDABLE",
		Detail: "build constraints exclude all Go files in /repo-core/benchmarks",
	})
	_, response, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, store)
	if err != nil {
		t.Fatalf("get_blast_radius error = %v", err)
	}
	if response.Completeness.Verdict != VerdictLowerBound {
		t.Fatalf("verdict = %q, want %s", response.Completeness.Verdict, VerdictLowerBound)
	}
	if len(response.Completeness.BlindSpots) != 0 {
		t.Fatalf("a scope failure must not be reported as a failed reference: %#v", response.Completeness.BlindSpots)
	}
	scopes := response.Completeness.InvisibleScopes
	if len(scopes) != 1 || scopes[0].Reason != "PACKAGE_NOT_BUILDABLE" || scopes[0].FilePath != "" {
		t.Fatalf("invisible scopes = %#v", scopes)
	}
	// And it must not be counted as one either. The four coverage counters are
	// disjoint counts of what touches the query; a scope failure is why the
	// answer may be short, not a record that names the symbol. Summing it here
	// made find_symbol answer 29 related records for a name nothing referenced.
	if response.Coverage.UnresolvedRelated != 0 {
		t.Fatalf("unresolved_related = %d, want 0: a scope names no symbol",
			response.Coverage.UnresolvedRelated)
	}
	// The directory the loader named is what the fallback has to search.
	if response.Completeness.Fallback == nil ||
		len(response.Completeness.Fallback.Paths) != 1 ||
		response.Completeness.Fallback.Paths[0] != "/repo-core/benchmarks" {
		t.Fatalf("fallback paths = %#v, want the excluded directory", response.Completeness.Fallback)
	}
}

// TestFindSymbolReportsWhatItCouldNotResolve is the empty-result case: zero
// hits and zero doubt is a claim that the name does not exist.
func TestFindSymbolReportsWhatItCouldNotResolve(t *testing.T) {
	store := completenessSnapshot(t, 54, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-connection", RepositoryKey: "repo-app", FileKey: "file-app",
		Language: "go", RequestedPackage: "example.com/vendor", RequestedSymbol: "Connection.Close",
		Reason: "MODULE_PROVIDER_NOT_FOUND", Detail: "no registered repository provides this module",
		StartLine: 12,
	})
	_, response, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Close"}, store)
	if err != nil {
		t.Fatalf("find_symbol error = %v", err)
	}
	if response.Total != 0 {
		t.Fatalf("total = %d, want no exact match", response.Total)
	}
	if response.Coverage.UnresolvedRelated != 1 {
		t.Fatalf("unresolved_related = %d, want the recorded failure counted", response.Coverage.UnresolvedRelated)
	}

	// A near miss is not a match: Closer is a different name.
	_, other, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Closer"}, store)
	if err != nil {
		t.Fatalf("find_symbol error = %v", err)
	}
	if other.Coverage.UnresolvedRelated != 0 {
		t.Fatalf("unresolved_related for a different name = %d, want 0", other.Coverage.UnresolvedRelated)
	}
}

// TestFindSymbolScopesTheVerdictToTheRepositoryAsked is what keeps the verdict
// from becoming a constant. A search of the whole graph is bounded by every
// unreadable package in it; one narrowed to a repository is bounded only by
// that repository's. Without the scope, a single bad package anywhere would
// print LOWER_BOUND on every lookup in the corpus, and a verdict that never
// says COMPLETE carries no information at all.
func TestFindSymbolScopesTheVerdictToTheRepositoryAsked(t *testing.T) {
	store := completenessSnapshot(t, 55, hotsnapshot.UnresolvedReferenceRow{
		Key: "unresolved-scope", RepositoryKey: "repo-core", Language: "go",
		RequestedPackage: "example.com/core/hidden", Reason: "PACKAGE_NOT_BUILDABLE",
		Detail: "build constraints exclude all Go files in /repo-core/hidden",
	})

	_, wide, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Absent"}, store)
	if err != nil {
		t.Fatalf("find_symbol error = %v", err)
	}
	if wide.Completeness.Verdict != VerdictLowerBound {
		t.Fatalf("unscoped verdict = %q, want %s", wide.Completeness.Verdict, VerdictLowerBound)
	}

	// repo-app has nothing the index could not read, so the same empty answer
	// asked of it is an absence and not a minimum.
	_, narrow, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Absent", Repo: "app"}, store)
	if err != nil {
		t.Fatalf("find_symbol error = %v", err)
	}
	if narrow.Completeness.Verdict != VerdictComplete {
		t.Fatalf("scoped verdict = %q, want %s: the blind spot belongs to another repository", narrow.Completeness.Verdict, VerdictComplete)
	}
	if len(narrow.Completeness.InvisibleScopes) != 0 {
		t.Fatalf("scoped answer inherited another repository's scopes: %#v", narrow.Completeness.InvisibleScopes)
	}
}

func TestRegexpQuoteWordEscapesWhatANameMayContain(t *testing.T) {
	if got := regexpQuoteWord("Set.Merge"); got != `Set\.Merge` {
		t.Fatalf("regexpQuoteWord() = %q", got)
	}
	if got := regexpQuoteWord("Plain"); got != "Plain" {
		t.Fatalf("regexpQuoteWord() = %q", got)
	}
}

func TestScopeDirectoryReadsTheLoaderDetail(t *testing.T) {
	detail := "build constraints exclude all Go files in /repo/benchmarks/x"
	if got := scopeDirectory(detail); got != "/repo/benchmarks/x" {
		t.Fatalf("scopeDirectory() = %q", got)
	}
	if got := scopeDirectory("nothing to read here"); got != "" {
		t.Fatalf("scopeDirectory() = %q, want empty", got)
	}
	if got := scopeDirectory(""); got != "" {
		t.Fatalf("scopeDirectory() = %q, want empty", got)
	}
	if strings.TrimSpace(scopeDirectory("in ")) != "" {
		t.Fatalf("scopeDirectory() must not invent a directory")
	}
}

// TestRootSelectorAcceptsAQualifiedName lets an agent that read a diff or a
// stack trace ask directly, instead of running a search to turn a name it
// already has into a key.
func TestRootSelectorAcceptsAQualifiedName(t *testing.T) {
	store := completenessSnapshot(t, 55)
	_, byName, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{QualifiedName: "core.Core"}, store)
	if err != nil {
		t.Fatalf("get_blast_radius by qualified name error = %v", err)
	}
	_, byKey, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, store)
	if err != nil {
		t.Fatalf("get_blast_radius by stable key error = %v", err)
	}
	if byName.Results.RootKey != byKey.Results.RootKey || byName.Total != byKey.Total {
		t.Fatalf("qualified name answered differently: %#v vs %#v", byName.Results, byKey.Results)
	}

	_, trace, err := traceDependencies(context.Background(), nil, TraceDependenciesInput{QualifiedName: "app.Caller"}, store)
	if err != nil {
		t.Fatalf("trace_dependencies by qualified name error = %v", err)
	}
	if trace.Results.RootKey != "sym-caller" {
		t.Fatalf("trace root = %q, want sym-caller", trace.Results.RootKey)
	}

	// Neither selector, and both at once, are both mistakes worth naming.
	if _, _, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{}, store); ErrorCode(err) != CodeInvalidArgument {
		t.Fatalf("no selector error code = %q, want %q", ErrorCode(err), CodeInvalidArgument)
	}
	if _, _, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{
		StableKey: "sym-core", QualifiedName: "core.Core",
	}, store); ErrorCode(err) != CodeInvalidArgument {
		t.Fatalf("both selectors error code = %q, want %q", ErrorCode(err), CodeInvalidArgument)
	}
	if _, _, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{
		QualifiedName: "core.Ghost",
	}, store); ErrorCode(err) != CodeSymbolNotFound {
		t.Fatalf("unknown qualified name error code = %q, want %q", ErrorCode(err), CodeSymbolNotFound)
	}
}

// completenessSnapshot is one caller in repo-app reaching one symbol in
// repo-core, plus whatever failures the case needs.
func completenessSnapshot(t *testing.T, id uint64, unresolved ...hotsnapshot.UnresolvedReferenceRow) *hotsnapshot.SnapshotStore {
	t.Helper()
	snapshot, err := hotsnapshot.BuildGraphSnapshot(
		hotsnapshot.LadybugSnapshotRows{
			Repositories: []hotsnapshot.RepositoryRow{
				{Key: "repo-app", Name: "app", Languages: "go"},
				{Key: "repo-core", Name: "core", Languages: "go"},
			},
			Packages: []hotsnapshot.PackageRow{
				{Key: "pkg-app", RepositoryKey: "repo-app", Language: "go", Name: "app", ModulePath: "example.com/app"},
				{Key: "pkg-core", RepositoryKey: "repo-core", Language: "go", Name: "core", ModulePath: "example.com/core"},
			},
			Files: []hotsnapshot.FileRow{
				{Key: "file-app", RepositoryKey: "repo-app", PackageKey: "pkg-app", Path: "app.go", Language: "go"},
				{Key: "file-core", RepositoryKey: "repo-core", PackageKey: "pkg-core", Path: "core.go", Language: "go"},
			},
			Symbols: []hotsnapshot.SymbolRow{
				{
					StableKey: "sym-caller", CanonicalIdentity: "go:app.Caller", FileKey: "file-app",
					Language: "go", Name: "Caller", QualifiedName: "app.Caller", Kind: "func",
					Exported: true, StartLine: 1, EndLine: 5,
				},
				{
					StableKey: "sym-core", CanonicalIdentity: "go:core.Core", FileKey: "file-core",
					Language: "go", Name: "Core", QualifiedName: "core.Core", Kind: "func",
					Exported: true, StartLine: 1, EndLine: 9,
				},
			},
			Edges: []hotsnapshot.EdgeRow{{
				SourceKey: "sym-caller", TargetKey: "sym-core",
				Kind: facts.CodeCallsDirect, Confidence: facts.CodeExactTypechecked, Provenance: facts.CodeGoTypesUse,
				EvidenceKey: "evidence-call", EvidenceKind: "types",
				EvidenceSourceFileKey: "file-app", EvidenceTargetFileKey: "file-core",
			}},
			Unresolved: unresolved,
		},
		id,
		time.Unix(1_700_000_000+int64(id), 0).UTC(),
		1,
	)
	if err != nil {
		t.Fatalf("BuildGraphSnapshot() error = %v", err)
	}
	return hotsnapshot.NewSnapshotStore(snapshot)
}

// A failure is a reference some language's analyzer could not follow, so it can
// only have been looking for a declaration of that language. Read without it,
// an unresolved `Core` in a Rust file bounded every answer about the Go `Core`:
// on real code `Command` in cobra answered LOWER_BOUND whenever a Rust
// repository was indexed beside it, and COMPLETE alone.
func TestAFailureInAnotherLanguageDoesNotBoundTheAnswer(t *testing.T) {
	failure := func(language string) hotsnapshot.UnresolvedReferenceRow {
		return hotsnapshot.UnresolvedReferenceRow{
			Key: "unresolved-core-" + language, RepositoryKey: "repo-app", FileKey: "file-app",
			Language: language, RequestedPackage: "std::process", RequestedSymbol: "Core",
			Reason: "TARGET_NOT_INDEXED", StartLine: 7, StartColumn: 3,
		}
	}
	verdicts := func(t *testing.T, store *hotsnapshot.SnapshotStore) map[string]string {
		t.Helper()
		out := map[string]string{}
		_, references, err := findReferences(context.Background(), nil,
			FindReferencesInput{StableKey: "sym-core", Direction: FindReferencesDirectionIncoming}, store)
		if err != nil {
			t.Fatalf("find_references: %v", err)
		}
		out["find_references"] = fmt.Sprintf("%s/%d", references.Completeness.Verdict, references.Coverage.UnresolvedRelated)
		_, radius, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, store)
		if err != nil {
			t.Fatalf("get_blast_radius: %v", err)
		}
		out["get_blast_radius"] = fmt.Sprintf("%s/%d", radius.Completeness.Verdict, radius.Coverage.UnresolvedRelated)
		_, consumers, err := findCrossRepoConsumers(context.Background(), nil,
			FindCrossRepoConsumersInput{StableKey: "sym-core"}, store)
		if err != nil {
			t.Fatalf("find_cross_repo_consumers: %v", err)
		}
		out["find_cross_repo_consumers"] = consumers.Completeness.Verdict
		return out
	}

	for name, test := range map[string]struct {
		language string
		want     map[string]string
	}{
		"another language": {"rust", map[string]string{
			"find_references": "COMPLETE/0", "get_blast_radius": "COMPLETE/0", "find_cross_repo_consumers": "COMPLETE",
		}},
		"the declaration's language": {"go", map[string]string{
			"find_references": "LOWER_BOUND/1", "get_blast_radius": "LOWER_BOUND/1", "find_cross_repo_consumers": "LOWER_BOUND",
		}},
		// It cannot be ruled out, so it still bounds.
		"no language recorded": {"", map[string]string{
			"find_references": "LOWER_BOUND/1", "get_blast_radius": "LOWER_BOUND/1", "find_cross_repo_consumers": "LOWER_BOUND",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			got := verdicts(t, completenessSnapshot(t, 71, failure(test.language)))
			for tool, want := range test.want {
				if got[tool] != want {
					t.Errorf("%s = %s, want %s", tool, got[tool], want)
				}
			}
		})
	}

	// A search by name is not about one declaration: a `Core` nobody could
	// resolve, in any language, is a `Core` this graph may not hold.
	_, symbols, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Core"},
		completenessSnapshot(t, 72, failure("rust")))
	if err != nil {
		t.Fatalf("find_symbol: %v", err)
	}
	if symbols.Completeness == nil || symbols.Completeness.Verdict != VerdictLowerBound {
		t.Errorf("find_symbol by name = %#v, want the failure in another language to bound it", symbols.Completeness)
	}
}

// The same rule for a scope: a package nobody registered in one language is
// not where a use of a declaration of another was lost. Without it every
// answer in a repository of two languages was a lower bound for good -- on
// real code a Rust declaration, because of npm packages.
func TestAScopeInAnotherLanguageDoesNotBoundTheAnswer(t *testing.T) {
	scopesOf := func(language, reason string) []hotsnapshot.UnresolvedReferenceRow {
		var rows []hotsnapshot.UnresolvedReferenceRow
		for _, repository := range [...]string{"repo-app", "repo-core"} {
			rows = append(rows, hotsnapshot.UnresolvedReferenceRow{
				Key: "scope-" + repository + "-" + language, RepositoryKey: repository,
				Language: language, RequestedPackage: "@scope/pkg", Reason: reason,
			})
		}
		return rows
	}
	scopes := func(language string) []hotsnapshot.UnresolvedReferenceRow {
		return scopesOf(language, "REPOSITORY_NOT_LOADED")
	}
	verdicts := func(t *testing.T, store *hotsnapshot.SnapshotStore) map[string]string {
		t.Helper()
		out := map[string]string{}
		_, references, err := findReferences(context.Background(), nil,
			FindReferencesInput{StableKey: "sym-core", Direction: FindReferencesDirectionIncoming}, store)
		if err != nil {
			t.Fatalf("find_references: %v", err)
		}
		out["find_references"] = references.Completeness.Verdict
		_, radius, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-core"}, store)
		if err != nil {
			t.Fatalf("get_blast_radius: %v", err)
		}
		out["get_blast_radius"] = radius.Completeness.Verdict
		_, trace, err := traceDependencies(context.Background(), nil, TraceDependenciesInput{StableKey: "sym-caller"}, store)
		if err != nil {
			t.Fatalf("trace_dependencies: %v", err)
		}
		out["trace_dependencies"] = trace.Completeness.Verdict
		_, outline, err := getFileOutline(context.Background(), nil,
			GetFileOutlineInput{Repository: "core", Path: "core.go"}, store)
		if err != nil {
			t.Fatalf("get_file_outline: %v", err)
		}
		out["outline of the file"] = VerdictComplete
		if outline.Completeness != nil {
			out["outline of the file"] = outline.Completeness.Verdict
		}
		return out
	}
	all := func(verdict string) map[string]string {
		return map[string]string{
			"find_references": verdict, "get_blast_radius": verdict, "trace_dependencies": verdict,
			"outline of the file": verdict,
		}
	}
	// Not covered here: the outline of a directory, which keeps every scope
	// because what is missing under it can be in any language. This fixture
	// has no directory.
	for name, test := range map[string]struct {
		language string
		want     map[string]string
	}{
		"another language":           {"typescript", all(VerdictComplete)},
		"the declaration's language": {"go", all(VerdictLowerBound)},
		"no language recorded":       {"", all(VerdictLowerBound)},
	} {
		t.Run(name, func(t *testing.T) {
			got := verdicts(t, completenessSnapshot(t, 81, scopes(test.language)...))
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("verdicts = %v, want %v", got, test.want)
			}
		})
	}

	// A dependency nobody registered is a scope too, and what it says was not
	// read is the dependency: `vitest`, imported once, made a lower bound of
	// every answer in a repository. It bounds none about a declaration, in the
	// declaration's own language either.
	for _, reason := range [...]string{"PACKAGE_PROVIDER_NOT_FOUND", "MODULE_PROVIDER_NOT_FOUND", "CRATE_PROVIDER_NOT_FOUND"} {
		got := verdicts(t, completenessSnapshot(t, 83, scopesOf("go", reason)...))
		if !reflect.DeepEqual(got, all(VerdictComplete)) {
			t.Errorf("%s as a scope: verdicts = %v, want every one COMPLETE", reason, got)
		}
	}

	// A search by name is still bounded by a scope of any language.
	_, symbols, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "Core"},
		completenessSnapshot(t, 82, scopes("typescript")...))
	if err != nil {
		t.Fatalf("find_symbol: %v", err)
	}
	if symbols.Completeness == nil || symbols.Completeness.Verdict != VerdictLowerBound {
		t.Errorf("find_symbol by name = %#v, want the scope to bound it", symbols.Completeness)
	}
}

// A package whose implementation relations are incomplete -- it imports a
// class of a sibling, say -- read everything else. Recorded as a scope, it
// made a lower bound of every TypeScript answer in the repository: who calls
// a function, what a file declares. It bounds the answers such a relation
// could be part of and no other.
func TestImplementationCoverageBoundsOnlyWhatAnImplementationCouldAnswer(t *testing.T) {
	symbol := func(key, name, kind string) hotsnapshot.SymbolRow {
		return hotsnapshot.SymbolRow{
			StableKey: hotsnapshot.StableKey(key), CanonicalIdentity: "ts:" + name, FileKey: "file-lib",
			Language: "typescript", Name: name, QualifiedName: name, Kind: kind,
			Exported: true, StartLine: 1, EndLine: 3,
		}
	}
	snapshot, err := hotsnapshot.BuildGraphSnapshot(hotsnapshot.LadybugSnapshotRows{
		Repositories: []hotsnapshot.RepositoryRow{{Key: "repo", Name: "web", Languages: "typescript"}},
		Packages:     []hotsnapshot.PackageRow{{Key: "pkg", RepositoryKey: "repo", Language: "typescript", Name: "@w/lib"}},
		Files: []hotsnapshot.FileRow{
			{Key: "file-lib", RepositoryKey: "repo", PackageKey: "pkg", Path: "src/lib.ts", Language: "typescript"},
		},
		Symbols: []hotsnapshot.SymbolRow{
			symbol("sym-function", "createApi", "function"),
			symbol("sym-class", "ApiError", "class"),
			symbol("sym-interface", "Model", "interface"),
			symbol("sym-method", "send", "method"),
			// A kind nobody listed keeps the bound.
			symbol("sym-unknown", "later", "decorator"),
		},
		Unresolved: []hotsnapshot.UnresolvedReferenceRow{{
			Key: "coverage", RepositoryKey: "repo", Language: "typescript",
			RequestedPackage: "@w/app", Reason: hotsnapshot.ImplementationCoverageReason,
			Detail: "Imported targets that are not an interface or a type alias are excluded.",
		}},
	}, 91, time.Unix(1_700_000_091, 0).UTC(), 1)
	if err != nil {
		t.Fatalf("BuildGraphSnapshot() error = %v", err)
	}
	store := hotsnapshot.NewSnapshotStore(snapshot)

	verdict := func(completeness *Completeness) string {
		if completeness == nil {
			return VerdictComplete
		}
		return completeness.Verdict
	}
	for key, want := range map[string]string{
		"sym-function": VerdictComplete, "sym-class": VerdictLowerBound, "sym-interface": VerdictLowerBound,
		"sym-method": VerdictLowerBound, "sym-unknown": VerdictLowerBound,
	} {
		_, references, err := findReferences(context.Background(), nil,
			FindReferencesInput{StableKey: key, Direction: FindReferencesDirectionIncoming}, store)
		if err != nil {
			t.Fatalf("find_references %s: %v", key, err)
		}
		if got := verdict(references.Completeness); got != want {
			t.Errorf("find_references %s = %s, want %s", key, got, want)
		}
		_, consumers, err := findCrossRepoConsumers(context.Background(), nil,
			FindCrossRepoConsumersInput{StableKey: key}, store)
		if err != nil {
			t.Fatalf("find_cross_repo_consumers %s: %v", key, err)
		}
		if got := verdict(consumers.Completeness); got != want {
			t.Errorf("find_cross_repo_consumers %s = %s, want %s", key, got, want)
		}
	}

	// Asked for implementations, the kind does not excuse the question; and a
	// walk crosses any relation, so both stay bounded for a function too.
	_, implementations, err := findImplementations(context.Background(), nil,
		FindImplementationsInput{StableKey: "sym-function"}, store)
	if err != nil {
		t.Fatalf("find_implementations: %v", err)
	}
	// By its reason: this fixture's generation predates implementation
	// analysis, which bounds the answer on its own.
	if implementations.Completeness == nil || !slices.ContainsFunc(implementations.Completeness.InvisibleScopes,
		func(spot BlindSpot) bool { return spot.Reason == hotsnapshot.ImplementationCoverageReason }) {
		t.Errorf("find_implementations = %#v, want the coverage scope named", implementations.Completeness)
	}
	_, radius, err := getBlastRadius(context.Background(), nil, GetBlastRadiusInput{StableKey: "sym-function"}, store)
	if err != nil {
		t.Fatalf("get_blast_radius: %v", err)
	}
	if got := verdict(radius.Completeness); got != VerdictLowerBound {
		t.Errorf("get_blast_radius = %s, want %s", got, VerdictLowerBound)
	}
	_, trace, err := traceDependencies(context.Background(), nil, TraceDependenciesInput{StableKey: "sym-function"}, store)
	if err != nil {
		t.Fatalf("trace_dependencies: %v", err)
	}
	if got := verdict(trace.Completeness); got != VerdictLowerBound {
		t.Errorf("trace_dependencies = %s, want %s", got, VerdictLowerBound)
	}

	// Where a name is declared and what a file declares are not relations.
	_, symbols, err := findSymbol(context.Background(), nil, FindSymbolInput{Name: "ApiError"}, store)
	if err != nil {
		t.Fatalf("find_symbol: %v", err)
	}
	if got := verdict(symbols.Completeness); got != VerdictComplete {
		t.Errorf("find_symbol = %s, want %s", got, VerdictComplete)
	}
	for _, path := range [...]string{"src/lib.ts", "src"} {
		_, outline, err := getFileOutline(context.Background(), nil,
			GetFileOutlineInput{Repository: "web", Path: path}, store)
		if err != nil {
			t.Fatalf("get_file_outline %s: %v", path, err)
		}
		if got := verdict(outline.Completeness); got != VerdictComplete {
			t.Errorf("get_file_outline %s = %s, want %s", path, got, VerdictComplete)
		}
	}
}
