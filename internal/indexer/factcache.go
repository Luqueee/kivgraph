package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Luqueee/kivgraph/internal/config"
	"github.com/Luqueee/kivgraph/internal/csharploader"
	"github.com/Luqueee/kivgraph/internal/facts"
	"github.com/Luqueee/kivgraph/internal/goworkspace"
	"github.com/Luqueee/kivgraph/internal/javaloader"
	"github.com/Luqueee/kivgraph/internal/mojoloader"
	"github.com/Luqueee/kivgraph/internal/pythonloader"
	"github.com/Luqueee/kivgraph/internal/sourceobservation"
	"github.com/Luqueee/kivgraph/internal/workspace"
)

// CacheMode selects what the fact cache does during a pass.
type CacheMode string

const (
	// CacheOff analyses every unit. No entry is read and none is written.
	CacheOff CacheMode = "off"
	// CacheOn serves a unit from its entry when every input it recorded
	// still has the same fingerprint.
	CacheOn CacheMode = "on"
	// CacheVerify analyses every unit and, when an entry would have been
	// served, compares it against what the analysis just produced. The
	// fresh facts are always the ones published: verification costs the
	// whole pass and buys the proof that the cache does not lie.
	CacheVerify CacheMode = "verify"
)

// ValidCacheMode reports whether mode is one this package implements.
func ValidCacheMode(mode CacheMode) bool {
	switch mode {
	case CacheOff, CacheOn, CacheVerify:
		return true
	default:
		return false
	}
}

// cacheEntryVersion is the format of a stored entry. An entry written by an
// older format is discarded rather than migrated.
//
// Version 2 dropped the repository's commit, branch and dirty flag from the
// stored fact set: provenance is stamped by the pass now, not by the unit. A
// version 1 entry still carries them, and under `fact_cache: verify` -- which
// compares the stored set against a fresh analysis byte for byte -- it would
// report a divergence that is only the format difference.
//
// Version 3 carries the targets the unit attributed to another repository
// without reading their declarations. The merge is what decides whether the
// provider published them, and it can only describe the ones it can name: a
// served entry without them left the pass unable to close an edge it had
// composed, which aborted a warm pass that a cold one had published.
//
// Version 5 removes the profile name from the unit identity, adds the
// effective provider context to it and records a content address for the
// local inputs. Entries are disposable derived state, so an older entry is
// discarded rather than interpreted as one of the new layers.
const cacheEntryVersion = 5

// cacheEntrySuffix is how the file of an entry ends. The JSON entries this
// cache used to write ended in `.json`; they cannot be read any more, and a pass
// removes them (see prune) instead of leaving them to age.
const cacheEntrySuffix = ".entry"

const legacyCacheEntrySuffix = ".json"

// ErrCacheDiverged reports that a cached entry did not match the facts the
// analysis produced for the same unit. It aborts the pass on purpose: a cache
// that answers with facts nobody can reproduce is worse than no cache, because
// the graph it publishes looks exactly like a correct one.
var ErrCacheDiverged = errors.New("fact cache diverged from the analysis")

// inputKind names how an input is fingerprinted, so an entry describes how to
// re-check itself instead of relying on the reader to remember.
type inputKind string

const (
	// inputTree is every source file under a directory, by path and content.
	inputTree inputKind = "tree"
	// inputFile is one file's content; absent is a fingerprint of its own.
	inputFile inputKind = "file"
	// inputProvider is the package that answers a name, and its content.
	// A name nobody provides fingerprints as absent, so a provider that
	// appears later invalidates the entry that resolved without it.
	inputProvider inputKind = "provider"
	// inputRegistry is the map of module paths to the repositories that
	// provide them: what decides whether a reference leaves the repository,
	// and which repository its edges name. Its name says which registry,
	// never what the registry said: an input whose recorded name carries
	// its own value compares against itself and can never invalidate
	// anything.
	inputRegistry inputKind = "registry"

	// goRegistryInput and rustRegistryInput name the two provider maps a
	// unit can depend on.
	goRegistryInput       = "go"
	rustRegistryInput     = "rust"
	semanticRegistryInput = "semantic"
)

// cacheInput is one thing a unit read, and what it looked like.
type cacheInput struct {
	Kind        inputKind `json:"kind"`
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
}

// CacheRefusalReason explains why a configured cache did not serve an entry.
// It is intentionally a small vocabulary: callers can aggregate it without
// parsing diagnostics, while the detail of a loader failure remains in the
// normal index report.
type CacheRefusalReason string

const (
	CacheRefusalNoEntry        CacheRefusalReason = "no_entry"
	CacheRefusalUnreadable     CacheRefusalReason = "unreadable_entry"
	CacheRefusalMalformed      CacheRefusalReason = "malformed_entry"
	CacheRefusalIncompatible   CacheRefusalReason = "incompatible_entry"
	CacheRefusalAnalyzer       CacheRefusalReason = "analyzer_changed"
	CacheRefusalLocalContent   CacheRefusalReason = "local_content_changed"
	CacheRefusalDependency     CacheRefusalReason = "dependency_changed"
	CacheRefusalRegistry       CacheRefusalReason = "registry_changed"
	CacheRefusalExternalInputs CacheRefusalReason = "untracked_external_inputs"
)

// cacheEntry is the facts of one unit together with every input that produced
// them. Nothing here is a timestamp: an entry is valid exactly while the
// fingerprints it recorded still describe the world.
type cacheEntry struct {
	Version  int    `json:"version"`
	Unit     string `json:"unit"`
	Analyzer string `json:"analyzer"`
	// AnalyzerParts is what each part of the analyzer looked like when the entry was
	// written. It says which part moved when the entry is refused, and decides
	// nothing: Analyzer does.
	AnalyzerParts map[string]string `json:"analyzer_parts,omitempty"`
	// LocalAddress is the content address of source and configuration inputs.
	// Provider and registry inputs are deliberately excluded: they belong to
	// the resolution context in Unit and must not turn a local fact into a
	// profile-owned value.
	LocalAddress string       `json:"local_address"`
	Inputs       []cacheInput `json:"inputs"`

	Set             facts.Set `json:"set"`
	NotLoaded       bool      `json:"not_loaded"`
	LoadDiagnostics int       `json:"load_diagnostics"`
	Definitions     int       `json:"definitions"`
	References      int       `json:"references"`
	Unresolved      int       `json:"unresolved"`
	Symbols         int       `json:"symbols"`
	Detail          string    `json:"detail"`
	// Diagnostics travel with the entry: a warm pass reports what the
	// loader said about this module just like the pass that read it, or
	// the warning disappears the second time a graph is built.
	Diagnostics []string `json:"diagnostics,omitempty"`
	Requested   []string `json:"requested,omitempty"`
	// Composed describes the cross-repository targets this unit named. It is a
	// fact of the analysis, so a served entry has to carry it or the merge
	// cannot tell a missing provider declaration from a graph it may publish.
	Composed map[string]composedTarget `json:"composed,omitempty"`
}

func (entry cacheEntry) result() analysisResult {
	return analysisResult{
		set:             entry.Set,
		notLoaded:       entry.NotLoaded,
		loadDiagnostics: entry.LoadDiagnostics,
		definitions:     entry.Definitions,
		references:      entry.References,
		unresolved:      entry.Unresolved,
		symbols:         entry.Symbols,
		detail:          entry.Detail,
		diagnostics:     entry.Diagnostics,
		requested:       entry.Requested,
		composed:        entry.Composed,
	}
}

// CacheReport counts what the cache did, for the pass to report.
type CacheReport struct {
	Mode     CacheMode
	Hits     int
	Misses   int
	Verified int
	// Refusals counts rejected entries after the addressed lookup. A normal
	// source or registry change selects a new address and is reported as
	// no_entry; the other values describe an entry found at that address but
	// rejected during validation.
	Refusals map[CacheRefusalReason]int
	// AnalyzerChanged counts, by part of the analyzer, the entries refused because
	// the analyzer changed: `binary`, `go`, `rust`, `typescript`... An entry that
	// differs in several parts counts in each. `unrecorded` is an entry that kept no
	// parts. See CacheReport.AnalyzerChangedNote.
	AnalyzerChanged map[string]int
}

// factCache reads and writes one entry per analysis unit.
//
// It is safe for concurrent use: the units run at the same time, and two of
// them routinely depend on the same directory tree.
type factCache struct {
	directory string
	staging   string
	mode      CacheMode
	analyzer  string
	// analyzerParts are the parts of analyzer when this process computed it, nil
	// when the value came from elsewhere.
	analyzerParts map[string]string

	trees *fingerprintMemo
	// goRegistry and rustRegistry are this pass's answer to "who provides
	// which module" and "who provides which crate".
	goRegistry         string
	rustRegistry       string
	semanticRegistry   string
	typeScriptRegistry string

	hits            atomic.Int64
	misses          atomic.Int64
	verified        atomic.Int64
	refusalMutex    sync.Mutex
	refusals        map[CacheRefusalReason]int
	analyzerChanges map[string]int
	pendingMutex    sync.Mutex
	pending         []pendingCacheEntry
	commitOnce      sync.Once
}

type pendingCacheEntry struct {
	staged string
	path   string
}

// newFactCache prepares the cache for a pass.
//
// A configured cache whose directory cannot be used fails the pass rather than
// disabling itself: running slower than asked, silently, is how a
// misconfiguration survives for months.
func newFactCache(options FullOptions) (*factCache, error) {
	mode := options.CacheMode
	if mode == "" {
		mode = CacheOff
	}
	if !ValidCacheMode(mode) {
		return nil, fmt.Errorf("fact cache: unknown mode %q, want off, on or verify", mode)
	}
	if mode == CacheOff {
		return &factCache{mode: CacheOff, trees: newFingerprintMemo()}, nil
	}
	directory := strings.TrimSpace(options.CacheDirectory)
	if directory == "" {
		return nil, fmt.Errorf("fact cache: mode %q needs a directory", mode)
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, fmt.Errorf("fact cache: prepare %q: %w", directory, err)
	}
	analyzer := strings.TrimSpace(options.AnalyzerFingerprint)
	if analyzer == "" {
		var err error
		if analyzer, err = AnalyzerFingerprint(options); err != nil {
			return nil, fmt.Errorf("fact cache: observe analyzer configuration: %w", err)
		}
	}
	staging, err := os.MkdirTemp(directory, ".staging-*")
	if err != nil {
		return nil, fmt.Errorf("fact cache: prepare staging directory: %w", err)
	}
	return &factCache{
		directory: directory,
		staging:   staging,
		mode:      mode,
		analyzer:  analyzer,
		trees:     newFingerprintMemo(),
		refusals:  make(map[CacheRefusalReason]int),

		analyzerParts:   analyzerPartsOf(analyzer),
		analyzerChanges: make(map[string]int),
	}, nil
}

func (cache *factCache) enabled() bool {
	return cache != nil && cache.mode != CacheOff && cache.directory != ""
}

func (cache *factCache) report() CacheReport {
	if cache == nil {
		return CacheReport{Mode: CacheOff}
	}
	cache.refusalMutex.Lock()
	refusals := make(map[CacheRefusalReason]int, len(cache.refusals))
	for reason, count := range cache.refusals {
		refusals[reason] = count
	}
	var analyzerChanged map[string]int
	if len(cache.analyzerChanges) != 0 {
		analyzerChanged = make(map[string]int, len(cache.analyzerChanges))
		for part, count := range cache.analyzerChanges {
			analyzerChanged[part] = count
		}
	}
	cache.refusalMutex.Unlock()
	return CacheReport{
		Mode:            cache.mode,
		Hits:            int(cache.hits.Load()),
		Misses:          int(cache.misses.Load()),
		Verified:        int(cache.verified.Load()),
		Refusals:        refusals,
		AnalyzerChanged: analyzerChanged,
	}
}

// noteAnalyzerChange records which parts of the analyzer a refused entry differs in.
func (cache *factCache) noteAnalyzerChange(entry cacheEntry) {
	changed := changedAnalyzerParts(entry.AnalyzerParts, cache.analyzerParts)
	cache.refusalMutex.Lock()
	for _, part := range changed {
		cache.analyzerChanges[part]++
	}
	cache.refusalMutex.Unlock()
}

func (cache *factCache) refuse(reason CacheRefusalReason) {
	if cache == nil || reason == "" {
		return
	}
	cache.refusalMutex.Lock()
	cache.refusals[reason]++
	cache.refusalMutex.Unlock()
}

// analyse answers one unit, from the cache when every input it recorded still
// matches, and from the analysis otherwise.
//
// In CacheVerify the analysis always runs and its facts are the ones returned;
// a stored entry that disagrees with them stops the pass.
func (cache *factCache) analyse(
	ctx context.Context,
	options FullOptions,
	unit analysisUnit,
	inputs analysisInputs,
) (analysisResult, error) {
	if !cache.enabled() {
		return analyseUnit(ctx, options, unit, inputs)
	}
	// shortcut: Mojo SDK packages and external import roots are not tracked;
	// allow cache lookup and admission only when those inputs can be fingerprinted.
	if unit.kind == unitSemantic && unit.language == facts.LanguageMojo {
		cache.refuse(CacheRefusalExternalInputs)
		cache.misses.Add(1)
		return analyseUnit(ctx, options, unit, inputs)
	}

	identity := cache.identity(unit)
	localAddress := cache.localAddress(unit, options, inputs)
	entry, found, refusal := cache.load(identity, localAddress)
	if !found {
		cache.refuse(refusal)
	} else {
		// Serving an entry is using it, and prune expires by this time: left
		// at the day it was written, a unit that never changes was analysed
		// again every thirty days. Best effort -- a cache that cannot be
		// touched still answers.
		now := time.Now()
		_ = os.Chtimes(cache.path(identity, localAddress), now, now)
	}
	if found && cache.mode == CacheOn {
		cache.hits.Add(1)
		return entry.result(), nil
	}

	result, err := analyseUnit(ctx, options, unit, inputs)
	if err != nil {
		return analysisResult{}, err
	}
	if found && cache.mode == CacheVerify {
		if err := sameFacts(entry.result(), result); err != nil {
			return analysisResult{}, fmt.Errorf("%w: unit %s: %w", ErrCacheDiverged, identity, err)
		}
		cache.verified.Add(1)
		return result, nil
	}
	cache.misses.Add(1)

	// A module the loader could not read is never stored. Whether it can be
	// read depends on the module cache, which no fingerprint of the source
	// describes: storing the failure would make "download the dependencies
	// and index again" a no-op.
	if result.notLoaded {
		return result, nil
	}
	// rust-analyzer can return a partial index after metadata fails. Filling
	// Cargo's registry cache should let the next pass finish that load.
	if unit.kind == unitRust && slices.ContainsFunc(result.diagnostics, func(diagnostic string) bool {
		return strings.Contains(diagnostic, "`cargo metadata` failed")
	}) {
		return result, nil
	}
	cache.store(identity, localAddress, unit, options, inputs, result)
	return result, nil
}

// load reads the entry for a unit and validates every input it recorded. A
// single mismatch is a miss; so is anything unreadable.
func (cache *factCache) load(identity, localAddress string) (cacheEntry, bool, CacheRefusalReason) {
	data, err := os.ReadFile(cache.path(identity, localAddress))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cacheEntry{}, false, CacheRefusalNoEntry
		}
		return cacheEntry{}, false, CacheRefusalUnreadable
	}
	entry, err := decodeCacheEntry(data)
	if err != nil {
		if errors.Is(err, errCacheEntryIncompatible) {
			return cacheEntry{}, false, CacheRefusalIncompatible
		}
		return cacheEntry{}, false, CacheRefusalMalformed
	}
	if entry.Version != cacheEntryVersion || entry.Unit != identity {
		return cacheEntry{}, false, CacheRefusalIncompatible
	}
	if entry.Analyzer != cache.analyzer {
		cache.noteAnalyzerChange(entry)
		return cacheEntry{}, false, CacheRefusalAnalyzer
	}
	if entry.LocalAddress != localAddress {
		return cacheEntry{}, false, CacheRefusalLocalContent
	}
	for _, input := range entry.Inputs {
		if cache.fingerprint(input.Kind, input.Name) != input.Fingerprint {
			switch input.Kind {
			case inputProvider:
				return cacheEntry{}, false, CacheRefusalDependency
			case inputRegistry:
				return cacheEntry{}, false, CacheRefusalRegistry
			default:
				return cacheEntry{}, false, CacheRefusalLocalContent
			}
		}
	}
	// The facts are not validated here, and that is the same bar a fresh
	// analysis meets: one unit's set is a fragment whose cross-repository
	// edges point at symbols another unit defines. What gets validated is
	// the merged graph, before anything is published.
	return entry, true, ""
}

// store stages the entry for a unit. The pass may still fail source
// verification before publication, so admitting facts to the shared cache
// here would let an unpublishable analysis poison a later pass.
func (cache *factCache) store(
	identity string,
	localAddress string,
	unit analysisUnit,
	options FullOptions,
	inputs analysisInputs,
	result analysisResult,
) {
	entry := cacheEntry{
		Version:         cacheEntryVersion,
		Unit:            identity,
		Analyzer:        cache.analyzer,
		AnalyzerParts:   cache.analyzerParts,
		LocalAddress:    localAddress,
		Inputs:          cache.describeInputs(unit, options, inputs, result),
		Set:             result.set,
		NotLoaded:       result.notLoaded,
		LoadDiagnostics: result.loadDiagnostics,
		Definitions:     result.definitions,
		References:      result.references,
		Unresolved:      result.unresolved,
		Symbols:         result.symbols,
		Detail:          result.detail,
		Diagnostics:     result.diagnostics,
		Requested:       requestedPackages(result),
		Composed:        result.composed,
	}
	data := encodeCacheEntry(entry)
	path := cache.path(identity, localAddress)
	staged := filepath.Join(cache.staging, filepath.Base(path))
	if !cache.write(staged, data) {
		return
	}
	cache.pendingMutex.Lock()
	cache.pending = append(cache.pending, pendingCacheEntry{
		staged: staged,
		path:   path,
	})
	cache.pendingMutex.Unlock()
}

// commit admits the entries produced by a pass after its caller has completed
// publication gates. A failure to write is not a failure of the pass: the
// graph is already correct, and the next pass just pays for the analysis again.
func (cache *factCache) commit() {
	if cache == nil || !cache.enabled() {
		return
	}
	cache.commitOnce.Do(func() {
		defer func() { _ = os.RemoveAll(cache.staging) }()
		cache.pendingMutex.Lock()
		pending := append([]pendingCacheEntry(nil), cache.pending...)
		cache.pending = nil
		cache.pendingMutex.Unlock()
		admitted := make(map[string]struct{}, len(pending))
		for _, entry := range pending {
			if err := os.Rename(entry.staged, entry.path); err != nil {
				_ = os.Remove(entry.staged)
				continue
			}
			admitted[entry.path] = struct{}{}
		}
		// Only a pass that wrote something can have left a unit with more entries
		// than it keeps, and reading the headers of every entry is not free.
		if len(admitted) != 0 {
			cache.retain(cacheEntriesKept, cacheEntriesPerUnitKept, admitted)
		}
	})
}

func (cache *factCache) discard() {
	if !cache.enabled() {
		return
	}
	cache.commitOnce.Do(func() {
		cache.pendingMutex.Lock()
		cache.pending = nil
		cache.pendingMutex.Unlock()
		_ = os.RemoveAll(cache.staging)
	})
}

func (cache *factCache) write(path string, data []byte) bool {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".entry-*.tmp")
	if err != nil {
		return false
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		_ = os.Remove(temporary.Name())
		return false
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(temporary.Name())
		return false
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		_ = os.Remove(temporary.Name())
		return false
	}
	return true
}

func (cache *factCache) path(identity, localAddress string) string {
	sum := sha256.Sum256([]byte(identity + "\x00local\x00" + localAddress))
	return filepath.Join(cache.directory, hex.EncodeToString(sum[:])+cacheEntrySuffix)
}

// prune drops entries nothing has used for a while. A cache is not a record
// of anything, and two workspaces indexed from the same home share a
// directory: expiring by age keeps them from evicting each other.
func (cache *factCache) prune(maximumAge time.Duration) {
	if !cache.enabled() {
		return
	}
	entries, err := os.ReadDir(cache.directory)
	if err != nil {
		return
	}
	deadline := time.Now().Add(-maximumAge)
	for _, entry := range entries {
		// An entry in the format this cache no longer writes can never be served,
		// and a directory of them is most of a gigabyte: it goes at once, not at
		// the end of the age it would otherwise be left to.
		if !entry.IsDir() && isLegacyCacheFileName(entry.Name()) {
			_ = os.Remove(filepath.Join(cache.directory, entry.Name()))
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(deadline) {
			continue
		}
		// The directory is whatever the configuration names, and it can hold
		// somebody else's files: only names this cache writes are its to expire.
		path := filepath.Join(cache.directory, entry.Name())
		switch {
		case entry.IsDir():
			if strings.HasPrefix(entry.Name(), ".staging-") {
				_ = os.RemoveAll(path)
			}
		case isCacheFileName(entry.Name()):
			_ = os.Remove(path)
		}
	}
}

// isCacheFileName reports whether name is an admitted entry, as path spells it,
// or the temporary file write leaves behind when it is interrupted.
func isCacheFileName(name string) bool {
	if strings.HasPrefix(name, ".entry-") && strings.HasSuffix(name, ".tmp") {
		return true
	}
	return hasDigestName(name, cacheEntrySuffix)
}

// isLegacyCacheFileName reports whether name is an entry of the JSON format.
func isLegacyCacheFileName(name string) bool {
	return hasDigestName(name, legacyCacheEntrySuffix)
}

// hasDigestName reports whether name is a lower case SHA-256 and suffix.
func hasDigestName(name, suffix string) bool {
	digest, found := strings.CutSuffix(name, suffix)
	if !found || len(digest) != hex.EncodedLen(sha256.Size) {
		return false
	}
	for _, character := range []byte(digest) {
		lowerHex := character >= '0' && character <= '9' || character >= 'a' && character <= 'f'
		if !lowerHex {
			return false
		}
	}
	return true
}

// unitIdentity names what the entry is about, never what it read.
//
// It had no branch for Rust, and the fallthrough was TypeScript: every Rust
// workspace was keyed `typescript\x00<repository>\x00` with an empty package
// name, because a Rust unit carries no TypeScript package. One workspace per
// repository hid it -- the identity was wrong but unique. Two workspaces in
// one repository shared an entry, and the second was served the first's facts.

func unitIdentity(unit analysisUnit) string {
	source := sourceIdentity(unit.repository)
	switch unit.kind {
	case unitGo:
		return "go\x00" + unit.repository.Name + "\x00" + source + "\x00" + unit.module.ModulePath + "\x00" + unit.module.RootPath
	case unitRust:
		return "rust\x00" + unit.repository.Name + "\x00" + source + "\x00" + unit.rust.workspace.RootPath
	case unitSemantic:
		return string(unit.language) + "\x00" + unit.repository.Name + "\x00" + source
	case unitTypeScript:
		packageValue := unit.pkg.packageValue
		return "typescript\x00" + unit.repository.Name + "\x00" + source + "\x00" + packageValue.Name + "\x00" + packageValue.ManifestPath
	default:
		// An entry keyed on a unit nobody can name would be served to
		// whatever collided with it next.
		return "unspecified\x00" + unit.repository.Name + "\x00" + source
	}
}

func sourceIdentity(repository workspace.Repository) string {
	root := repository.RealPath
	if root == "" {
		root = repository.Path
	}
	return string(repository.Worktree) + "\x00" + filepath.Clean(root)
}

func (cache *factCache) identity(unit analysisUnit) string {
	return unitIdentity(unit) + cacheResolutionSeparator + cache.registryContext(unit)
}

func (cache *factCache) registryContext(unit analysisUnit) string {
	switch unit.kind {
	case unitGo:
		return cache.goRegistry
	case unitRust:
		return cache.rustRegistry
	case unitSemantic:
		return cache.semanticRegistry
	case unitTypeScript:
		return cache.typeScriptRegistry
	default:
		return "none"
	}
}

// localAddress fingerprints the source and configuration inputs before a
// loader runs. Provider and registry inputs are intentionally left to the
// resolution context and to the full recorded-input validation in load.
func (cache *factCache) localAddress(
	unit analysisUnit,
	options FullOptions,
	inputs analysisInputs,
) string {
	values := make([]string, 0)
	for _, input := range cache.describeInputs(unit, options, inputs, analysisResult{}) {
		if input.Kind == inputProvider || input.Kind == inputRegistry {
			continue
		}
		values = append(values, string(input.Kind)+"\x00"+input.Name+"\x00"+input.Fingerprint)
	}
	sort.Strings(values)
	sum := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(sum[:])
}

// describeInputs lists everything the unit's facts depend on.
//
// The unit's own sources are walked rather than read from the last run: a file
// added to a package is an input the previous run never saw, and a recorded
// list of paths would not notice it.
func (cache *factCache) describeInputs(
	unit analysisUnit,
	options FullOptions,
	inputs analysisInputs,
	result analysisResult,
) []cacheInput {
	described := make([]cacheInput, 0, 8)
	add := func(kind inputKind, name string) {
		described = append(described, cacheInput{
			Kind: kind, Name: name, Fingerprint: cache.fingerprint(kind, name),
		})
	}
	manifestRoot := unit.repository.RealPath
	if manifestRoot == "" {
		manifestRoot = unit.repository.Path
	}
	for _, manifest := range unit.repository.Manifests {
		manifest = strings.TrimSpace(manifest)
		if manifest == "" {
			continue
		}
		if !filepath.IsAbs(manifest) && manifestRoot != "" {
			manifest = filepath.Join(manifestRoot, manifest)
		}
		add(inputFile, filepath.Clean(manifest))
	}

	if unit.kind == unitGo {
		// Every module of the workspace group, not only this one: modules
		// share a synthetic workspace exactly when one reaches the other,
		// so a sibling's source is this module's type information.
		for _, module := range goWorkspaceGroup(unit, inputs) {
			add(inputTree, module.RootPath)
		}
		if unit.workFile != "" {
			add(inputFile, unit.workFile)
		}
		add(inputRegistry, goRegistryInput)
		return described
	}
	if unit.kind == unitRust {
		// The whole workspace is the unit: the analyzer loads it as one, and
		// a sibling crate's source is this crate's type information.
		add(inputTree, unit.rust.workspace.RootPath)
		add(inputFile, unit.rust.workspace.ManifestPath)
		if unit.rust.workspace.LockPath != "" {
			add(inputFile, unit.rust.workspace.LockPath)
		}
		for _, crate := range unit.rust.crates {
			add(inputFile, crate.ManifestPath)
		}
		// The crate registry is what decides whether a use leaves this
		// repository, so a repository registered later turns an unresolved
		// reference into an edge and this entry has to be recomputed.
		add(inputRegistry, rustRegistryInput)
		return described
	}
	if unit.kind == unitSemantic {
		root := unit.repository.RealPath
		if root == "" {
			root = unit.repository.Path
		}
		add(inputTree, root)
		for _, manifest := range config.BuildConfigurationPaths(root) {
			add(inputFile, manifest)
		}
		if unit.language == facts.LanguageDart && strings.TrimSpace(options.DartPackageConfig) != "" && options.DartPackageConfig != "auto" {
			packageConfig := options.DartPackageConfig
			if !filepath.IsAbs(packageConfig) {
				packageConfig = filepath.Join(root, packageConfig)
			}
			add(inputFile, packageConfig)
		}
		if unit.language == facts.LanguageDart {
			for _, provider := range dartProviderRoots(unit, options, result.composed) {
				add(inputTree, provider)
			}
		}
		add(inputRegistry, semanticRegistryInput)
		return described
	}

	packageValue := unit.pkg.packageValue
	for _, root := range packageValue.SourceRoots {
		add(inputTree, root)
	}
	// An unclaimed file is outside every source root the package declares --
	// that is what made it unclaimed -- so nothing above fingerprints it and
	// editing one would be served from a stale entry.
	for _, source := range unit.pkg.unclaimed {
		add(inputFile, source)
	}
	for _, path := range []string{packageValue.ManifestPath, packageValue.ProjectPath} {
		if strings.TrimSpace(path) != "" {
			add(inputFile, path)
		}
	}
	for _, lockfile := range lockfilePaths(unit.repository.RealPath) {
		add(inputFile, lockfile)
	}
	for _, name := range requestedPackages(result) {
		add(inputProvider, name)
	}
	return described
}

// fingerprint answers what an input looks like right now. Anything missing,
// unreadable or unknown fingerprints as absent, which never matches a
// fingerprint taken from something that was there.
func (cache *factCache) fingerprint(kind inputKind, name string) string {
	switch kind {
	case inputTree:
		return cache.trees.tree(name)
	case inputFile:
		return cache.trees.file(name)
	case inputProvider:
		return cache.trees.provider(name)
	case inputRegistry:
		switch name {
		case goRegistryInput:
			return cache.goRegistry
		case rustRegistryInput:
			return cache.rustRegistry
		case semanticRegistryInput:
			return cache.semanticRegistry
		default:
			return "absent"
		}
	default:
		return ""
	}
}

// goWorkspaceGroup answers the modules that share this unit's synthetic
// workspace, including the unit's own. A module loaded on its own is its own
// group.
func goWorkspaceGroup(unit analysisUnit, inputs analysisInputs) []goworkspace.Module {
	if unit.workFile == "" {
		return []goworkspace.Module{unit.module}
	}
	group := make([]goworkspace.Module, 0, 2)
	for _, module := range inputs.goModules {
		if inputs.workFiles[module.ModulePath] == unit.workFile {
			group = append(group, module)
		}
	}
	if len(group) == 0 {
		return []goworkspace.Module{unit.module}
	}
	sort.Slice(group, func(left, right int) bool { return group[left].RootPath < group[right].RootPath })
	return group
}

// withRegistry records this pass's provider maps, so an entry taken while one
// repository provided a module or a crate is not served once another one does.
func (cache *factCache) withRegistry(inputs analysisInputs, repositories []workspace.Repository) {
	if cache == nil {
		return
	}
	sum := sha256.Sum256([]byte(goRegistryName(inputs)))
	cache.goRegistry = hex.EncodeToString(sum[:])
	crateSum := sha256.Sum256([]byte(crateRegistryName(inputs)))
	cache.rustRegistry = hex.EncodeToString(crateSum[:])
	semanticSum := sha256.Sum256([]byte(semanticRegistryName(cache.trees, repositories)))
	cache.semanticRegistry = hex.EncodeToString(semanticSum[:])
	typeScriptSum := sha256.Sum256([]byte(typeScriptRegistryName(inputs.typeScriptPackages)))
	cache.typeScriptRegistry = hex.EncodeToString(typeScriptSum[:])
}

func typeScriptRegistryName(packages []typeScriptPackageUnit) string {
	entries := make([]string, 0, len(packages))
	for _, packageUnit := range packages {
		packageValue := packageUnit.packageValue
		entries = append(entries, strings.Join([]string{
			packageUnit.repository.Name,
			string(packageUnit.repository.Worktree),
			packageValue.Name,
			packageValue.Version,
			packageValue.RootPath,
			packageValue.ManifestPath,
			packageValue.ProjectPath,
		}, "="))
	}
	sort.Strings(entries)
	return strings.Join(entries, "\x00")
}

// pythonProducerFingerprint identifies the Python producer this pass would
// actually run, or says there is none.
//
// The producer is resolved by the loader that runs it rather than named here.
// Fingerprinting `python-worker/index.py` by hand left the exact adapter
// unwatched: editing it changed no key, so a rebuild reused the facts of the
// previous producer and published a generation the current code would not
// produce. That is the defect `e0d8d52` fixed and this keeps fixed.
//
// Absent is a stable fact, and this used to be a timestamp. The Python worker
// is a file this repository ships, so it was reasoned that failing to find it
// meant something was broken -- but ProducerFile also returns nothing when
// `python3` is simply not on the machine, which is ordinary. The whole
// analyzer fingerprint is one value for the pass, so that timestamp switched
// the fact cache off for **every** language on any machine without Python.
// The Java and C# indexers had the same defect and were fixed first; this is
// the same rule, and the reason `binary` below keeps its timestamp is that an
// unreadable identity is not the same thing as an absent tool.
//
// A Python repository on a machine with no Python is isolated by
// analyzerNotInstalled and its facts are never stored, so `absent` cannot
// serve anything wrongly.
func pythonProducerFingerprint(options FullOptions) string {
	producer := pythonloader.ProducerFile(options.PythonIndexer, options.PythonAnalyzer,
		options.PythonAnalyzerMode, options.PythonPath, options.WorkingDirectory)
	if producer == "" {
		return "absent"
	}
	return fileFingerprint(producer)
}

// javaIndexerFingerprint identifies the Java producer, or says there is none.
//
// It is a function of its own so a test can measure it. The property that
// matters -- that it does not change between two reads -- cannot be observed
// through the whole analyzer fingerprint, because other contributors to that
// hash have their own reasons to be unstable on a machine that is missing
// something else. Asserting on the sum made the test fail on macOS for the
// Python worker's absence, which is a different question.
func javaIndexerFingerprint(options FullOptions) string {
	resolved, err := exec.LookPath(javaIndexerExecutable(options))
	if err != nil {
		return "absent"
	}
	return fileFingerprint(resolved)
}

// javaIndexerExecutable resolves the same first field the loader runs, so the
// fingerprint is keyed on the file the pass would actually execute. Two
// resolution rules is how a cache ends up keyed on a file nobody runs.
func javaIndexerExecutable(options FullOptions) string {
	fields := strings.Fields(strings.TrimSpace(options.JavaIndexerCommand))
	if len(fields) == 0 {
		return javaloader.DefaultCommand
	}
	return fields[0]
}

// cSharpIndexerFingerprint identifies the C# producer, or says there is none.
// Absent is a stable fact for the reason it is for scip-java: a third-party
// tool most machines do not have, and a timestamp would turn the whole
// analyzer fingerprint into a value that never repeats, which switches the
// fact cache off for every language at once.
func cSharpIndexerFingerprint(options FullOptions) string {
	resolved, err := exec.LookPath(cSharpIndexerExecutable(options))
	if err != nil {
		return "absent"
	}
	return fileFingerprint(resolved)
}

// cSharpIndexerExecutable resolves the same first field the loader runs.
func cSharpIndexerExecutable(options FullOptions) string {
	fields := strings.Fields(strings.TrimSpace(options.CSharpIndexerCommand))
	if len(fields) == 0 {
		return csharploader.DefaultCommand
	}
	return fields[0]
}

// semanticRegistryLanguages are the spellings a registry entry may use for a
// language that resolves cross-repository targets after the merge. A language
// missing here leaves the semantic registry unchanged when a repository is
// registered, so an unresolved reference would never become the edge it should.
var semanticRegistryLanguages = map[string]bool{
	string(facts.LanguagePython): true, "py": true,
	string(facts.LanguageDart):   true,
	string(facts.LanguageJava):   true,
	string(facts.LanguageCSharp): true, "cs": true,
}

// semanticRegistryName names which semantic repositories are registered and what is
// in them: each one by name, root and the digest of its tree.
//
// The digest is what stops a consumer from being served facts that its provider has
// outgrown, and it is not an over-approximation that can be trimmed. The Dart loader
// is handed every registered repository as a provider and reads the files of the one
// a reference lands in, so the facts of a consumer name symbols of the provider: when
// the provider renames one, the consumer's entry, whose own sources did not change,
// is wrong. Without the digest it was served, measured: `references=8` and the old
// symbol after the rename, where the analysis gives `7` and the new one. A consumer
// whose reference was unresolved when its entry was taken depends on the provider
// too, though no composed target names it.
//
// The Python worker, the Java and the C# loaders are given no provider and the
// Python AST worker reads nothing outside its root, so their units do not need the
// other repositories; but the Python with pyright, Java and C# builds can read a
// sibling through the environment -- an editable install, a project reference, an
// included build -- which nothing here can see. Which is why one registry stands for
// all of them, at the cost of analysing every semantic repository again when any of
// them changes.
//
// Only repositories that declare a semantic language are in it, and the Dart loader
// looks at all of them: a Dart unit also takes the trees of the registered
// repositories its package config reaches among its own inputs, whatever language
// they were registered under (dartProviderRoots).
func semanticRegistryName(trees *fingerprintMemo, repositories []workspace.Repository) string {
	entries := make([]string, 0)
	for _, repository := range repositories {
		semantic := false
		for _, language := range repository.Languages {
			if semanticRegistryLanguages[strings.ToLower(strings.TrimSpace(language))] {
				semantic = true
				break
			}
		}
		if !semantic {
			continue
		}
		root := repository.RealPath
		if root == "" {
			root = repository.Path
		}
		entries = append(entries, repository.Name+"="+root+"@"+trees.tree(root))
	}
	sort.Strings(entries)
	return strings.Join(entries, "\x00")
}

// crateRegistryName renders which repository provides which crate, at which
// version. A version is part of the answer: a consumer compiled against one
// version is not attributed to a repository that declares another.
func crateRegistryName(inputs analysisInputs) string {
	if inputs.crateRegistry == nil {
		return ""
	}
	names := make([]string, 0, 16)
	for _, crate := range inputs.crateRegistry.CrateNames() {
		for _, provider := range inputs.crateRegistry.Providers(crate) {
			names = append(names, crate+"@"+provider.Version+"="+provider.Repository+"@"+provider.ManifestPath)
		}
	}
	return strings.Join(names, "\x00")
}

// goRegistryName renders which repository provides which module path. It is
// the answer to "does this reference leave the repository", so a repository
// registered later turns an unresolved reference into an edge and every Go
// entry taken without it has to be recomputed.
func goRegistryName(inputs analysisInputs) string {
	if inputs.moduleRegistry == nil {
		return ""
	}
	paths := inputs.moduleRegistry.ModulePaths()
	names := make([]string, 0, len(paths))
	for _, modulePath := range paths {
		for _, provider := range inputs.moduleRegistry.Providers(modulePath) {
			names = append(names, modulePath+"="+provider.Repository+"@"+provider.ManifestPath)
		}
	}
	return strings.Join(names, "\x00")
}

// requestedPackages names every package the unit asked about, resolved or
// not. An unresolved request matters as much as a resolved one: the package
// that answers it may exist by the next pass, and the entry taken without it
// would keep reporting the reference as unresolved forever.
func requestedPackages(result analysisResult) []string {
	seen := make(map[string]struct{}, len(result.requested))
	names := make([]string, 0, len(result.requested))
	for _, name := range result.requested {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		names = append(names, trimmed)
	}
	sort.Strings(names)
	return names
}

// lockfilePaths names every lockfile that could describe what this repository
// installed, from its own root up to the filesystem root.
//
// node_modules is deliberately not hashed -- it is hundreds of thousands of
// files that are a function of the lockfile -- so the lockfile is the entry's
// only evidence that the installed dependencies are still the ones the pass
// analysed. A workspace keeps that file above its packages: pnpm writes one
// pnpm-lock.yaml at the workspace root, and a registered repository is a
// directory underneath it. Looking only in the repository's own root finds
// nothing there, every candidate fingerprints as absent, and the control is
// inert exactly where it is needed most.
//
// The whole chain is recorded, not just the first hit: an entry records the
// name of what to re-measure, so a lockfile that appears closer to the
// repository later has to invalidate it too.
func lockfilePaths(root string) []string {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return nil
	}
	names := []string{"pnpm-lock.yaml", "package-lock.json", "yarn.lock"}
	paths := make([]string, 0, len(names)*8)
	for directory := filepath.Clean(trimmed); ; {
		for _, name := range names {
			paths = append(paths, filepath.Join(directory, name))
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
		directory = parent
	}
	return paths
}

// AnalyzerFingerprint identifies what produces the facts, so an entry written
// by one build of Kivgraph is never served to another.
//
// The executable's own content is the identity, not its release string: a
// development build changes the normaliser without changing a version number,
// and an entry from before that change describes a graph this binary would
// not produce. An unavailable identity fails closed instead of being replaced
// with a timestamp: a full pass observes it before and after analysis.
func AnalyzerFingerprint(options FullOptions) (string, error) {
	fingerprint, _, err := observeAnalyzer(options)
	return fingerprint, err
}

// observeAnalyzer is AnalyzerFingerprint that also answers the parts the value is
// made of, and remembers them for the fact cache that is handed the value.
func observeAnalyzer(options FullOptions) (string, map[string]string, error) {
	// Asked while everything else is hashed: it starts a process, and is read last.
	dartAnalyzer := make(chan string, 1)
	go func() { dartAnalyzer <- dartAnalyzerFingerprint(options) }()
	hash := newAnalyzerBuilder()
	hash.part(analyzerPartResolver)
	hash.printf("entry=%d\x00", cacheEntryVersion)
	hash.printf("resolver=%s\x00", strings.TrimSpace(options.ResolverVersion))
	hash.part(analyzerPartGo)
	cgo := "default"
	if options.GoCGOEnabled != nil {
		cgo = fmt.Sprintf("%t", *options.GoCGOEnabled)
	}
	hash.printf("tests=%t\x00network=%t\x00goos=%s\x00goarch=%s\x00cgo=%s\x00", options.IncludeTests, options.GoAllowNetwork, strings.TrimSpace(options.GoOS), strings.TrimSpace(options.GoARCH), cgo)
	tags := append([]string(nil), options.GoBuildTags...)
	sort.Strings(tags)
	hash.printf("tags=%s\x00", strings.Join(tags, ","))
	hash.part(analyzerPartTypeScript)
	// A pass with unclaimed sources on reads files a pass with it off never
	// looked at, so an entry from one analyser is not the other's.
	hash.printf("worker=%s\x00ts-unclaimed=%t\x00",
		strings.TrimSpace(options.TypeScriptWorker), options.TypeScriptIncludeUnclaimedSources)
	hash.part(analyzerPartPython)
	hash.printf("python=%s\x00python-analyzer=%s\x00python-mode=%s\x00python-path=%s\x00python-tests=%t\x00python-generated=%t\x00python-external=%t\x00", strings.TrimSpace(options.PythonIndexer), strings.TrimSpace(options.PythonAnalyzer), strings.TrimSpace(options.PythonAnalyzerMode), strings.TrimSpace(options.PythonPath), options.PythonIncludeTests, options.PythonIncludeGenerated, options.PythonIncludeExternal)
	hash.part(analyzerPartDart)
	hash.printf("dart=%s\x00dart-sdk=%s\x00dart-generated=%t\x00dart-tests=%t\x00dart-external=%t\x00dart-sdk-index=%t\x00dart-package-config=%s\x00dart-wait=%t\x00dart-time=%s\x00", strings.TrimSpace(options.DartAnalyzer), strings.TrimSpace(options.DartSDKPath), options.DartIncludeGenerated, options.DartIncludeTests, options.DartIncludeExternal, options.DartIncludeSDK, strings.TrimSpace(options.DartPackageConfig), options.DartWaitForAnalysis, options.DartMaximumAnalysisTime)
	hash.part(analyzerPartJava)
	hash.printf("java=%s\x00java-build-tool=%s\x00java-tests=%t\x00java-generated=%t\x00java-target=%s\x00",
		strings.TrimSpace(options.JavaIndexerCommand), strings.TrimSpace(options.JavaBuildTool),
		options.JavaIncludeTests, options.JavaIncludeGenerated,
		strings.TrimSpace(options.JavaTargetDirectory))
	// The Java producer is an executable this repository does not ship, so
	// what identifies it is the binary the PATH resolves today. A scip-java
	// upgraded in place emits a different index from the same sources, and an
	// entry written by the old one describes a graph this pass would not
	// produce.
	//
	// Absent is a **stable** fact and not an unknown one, which is the opposite
	// of the rule two lines below for the Python worker. The difference is that
	// the Python producer is a file this repository ships, so failing to
	// resolve it means something is wrong; scip-java is a third-party tool most
	// machines do not have, and a repository that declares no Java never asks
	// for it. Writing a timestamp here made the whole analyzer fingerprint
	// change on every call, so no entry of any language could ever be served --
	// the fact cache was off, silently, on every machine without scip-java.
	// A Java repository on such a machine is isolated by analyzerNotInstalled
	// and its facts are never stored, so there is nothing to serve wrongly.
	hash.printf("java-indexer=%s\x00", javaIndexerFingerprint(options))
	hash.part(analyzerPartCSharp)
	hash.printf("csharp=%s\x00csharp-project=%s\x00csharp-tests=%t\x00csharp-generated=%t\x00csharp-restore=%t\x00csharp-target=%s\x00",
		strings.TrimSpace(options.CSharpIndexerCommand), strings.TrimSpace(options.CSharpProject),
		options.CSharpIncludeTests, options.CSharpIncludeGenerated, options.CSharpSkipRestore,
		strings.TrimSpace(options.CSharpTargetDirectory))
	hash.printf("csharp-indexer=%s\x00", cSharpIndexerFingerprint(options))
	if len(repositoriesForLanguage(options.Repositories, string(facts.LanguageMojo))) != 0 {
		hash.part(analyzerPartMojo)
		command := strings.TrimSpace(options.MojoAnalyzerCommand)
		resolved, err := mojoloader.ResolveCommand(command)
		fingerprint := "absent"
		if err == nil {
			fingerprint = fileFingerprint(resolved)
		}
		hash.printf("mojo=%s\x00mojo-analyzer=%s\x00", command, fingerprint)
	}
	hash.part(analyzerPartPython)
	hash.printf("python-worker=%s\x00", pythonProducerFingerprint(options))
	hash.part(analyzerPartBinary)
	executable, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("resolve Kivgraph executable: %w", err)
	}
	binaryDigest, err := sourceobservation.FileDigest(context.Background(), executable)
	if err != nil {
		return "", nil, fmt.Errorf("digest Kivgraph executable: %w", err)
	}
	hash.printf("binary=%s\x00", binaryDigest)
	hash.part(analyzerPartGo)
	goEnvironment, err := goEnvironmentFingerprint()
	if err != nil {
		return "", nil, err
	}
	hash.printf("goenv=%s\x00", goEnvironment)
	hash.part(analyzerPartRust)
	hash.printf("rust=%s\x00", rustAnalysisFingerprint(options))
	hash.part(analyzerPartTypeScript)
	hash.printf("tsworker=%s\x00", typeScriptWorkerFingerprint(options))
	hash.part(analyzerPartDart)
	hash.printf("dart-analyzer=%s\x00", <-dartAnalyzer)
	fingerprint, parts := hash.fingerprint(), hash.summary()
	rememberAnalyzerParts(fingerprint, parts)
	return fingerprint, parts, nil
}

// analyzerFingerprint keeps the fact-cache test helpers compact. Production
// callers use AnalyzerFingerprint so an unreadable analyzer identity aborts
// rather than silently producing a reusable cache key.
func analyzerFingerprint(options FullOptions) string {
	fingerprint, err := AnalyzerFingerprint(options)
	if err != nil {
		return "unavailable"
	}
	return fingerprint
}

// probeDirectory is where the fingerprint asks a toolchain what it is. The go
// command switches to the toolchain a go.mod or go.work names, and rustup's
// proxies to the one a rust-toolchain.toml names, both from the working
// directory: asked from wherever the process happens to have started, the
// answer described that directory's pin and not the machine's toolchain, and
// `go env` in a directory that wants a newer Go downloaded it. A directory that
// pins nothing gives the default one, whatever started the process. Each
// repository's own pin is not asked: a change of it is a change of go.mod,
// go.work or rust-toolchain, which the tree of the unit already records.
//
// When the temporary directory is not usable the answer falls back to the
// process's own, which is what every probe did before.
func probeDirectory() string {
	directory := os.TempDir()
	if !filepath.IsAbs(directory) {
		return ""
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return ""
	}
	return directory
}

// goEnvironmentFingerprint identifies the go command this pass will run.
//
// go/types travels linked inside this binary, but the standard library it
// checks against is source under GOROOT, and which versions the build list
// selects is the go command's answer, not this binary's. A toolchain upgrade
// changes both without changing a byte of Kivgraph.
// An absent toolchain and a broken one are not the same answer, and this is
// the contributor where the difference costs the most. Kivgraph is published
// as a binary: a user who indexes a Java or a TypeScript repository has no
// reason to install Go, and a timestamp here switched their fact cache off
// entirely, for every language, on every pass. `go` missing from the PATH is a
// determinate fact that repeats, so it fingerprints as `absent`.
//
// A `go` that is present and fails is an observation error: a pass cannot
// truthfully record the analyzer configuration it actually used.
func goEnvironmentFingerprint() (string, error) {
	if _, err := exec.LookPath("go"); err != nil {
		return "absent", nil
	}
	command := exec.Command("go", "env",
		"GOVERSION", "GOROOT", "GOFLAGS", "GOMODCACHE", "GOPATH", "GOPRIVATE")
	command.Dir = probeDirectory()
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("read Go environment: %w", err)
	}
	return strings.Join(strings.Fields(string(output)), "\x00"), nil
}

// typeScriptWorkerFingerprint identifies the worker that produces TypeScript
// facts. Its command line is not enough: the same command runs whatever the
// last `pnpm build` left in dist.
func typeScriptWorkerFingerprint(options FullOptions) string {
	command, arguments, err := factsCommand(options, nil)
	if err != nil {
		return "unavailable"
	}
	resolved := command
	if path, err := exec.LookPath(command); err == nil {
		resolved = path
	}
	fingerprint := fileFingerprint(resolved)
	// node runs a script: the script is the analyser, not the runtime.
	for _, argument := range arguments {
		if strings.HasSuffix(argument, ".js") || strings.HasSuffix(argument, ".mjs") {
			fingerprint += "\x00" + fileFingerprint(argument)
			// The script imports the rest of the worker, and a build that
			// changes only those leaves its own bytes alone.
			fingerprint += "\x00" + workerModulesFingerprint(filepath.Dir(argument))
			// And the engine the modules import, which lives outside the build.
			fingerprint += "\x00" + workerEngineFingerprint(filepath.Dir(argument))
		}
	}
	return fingerprint
}

// workerBuildDirectory is where `tsc` writes the worker, in a checkout and in a
// bundle alike.
const workerBuildDirectory = "dist"

// workerModulesFingerprint hashes every module of a worker build by relative path
// and content, so that a change to any of them is a different analyser.
//
// Only a build output directory is a module tree. The script of a worker
// configured somewhere else keeps being identified by its own bytes: its
// directory can be anything, a home directory included, and walking it on every
// observation would cost more than the cache saves.
//
// Declarations, source maps and compiled tests are left out: the analysis never
// loads them, and being wrong in that direction costs one analysis on every
// rebuild of someone who edits a test.
func workerModulesFingerprint(directory string) string {
	if filepath.Base(directory) != workerBuildDirectory {
		return "entry-only"
	}
	return hashTree(directory, isWorkerModule)
}

// workerEngineFingerprint identifies the TypeScript engine a worker build loads.
// It is not part of the build: the modules import the `typescript` package, which
// starts the native executable of the platform package that sits beside it, and
// a `pnpm install` that changes either leaves every byte of dist alone. Measured:
// the engine swapped in place under the same command answered the next pass from
// the cache, for a repository the new engine fails to load.
//
// The package is found the way node finds it, by walking up from the build
// directory. Every package under the sibling `@typescript` directory is hashed,
// whole: the executable reads the default library files beside it, and which
// platform node runs on is not something this side should guess. Declarations
// and source maps of the `typescript` package itself are left out, as they are
// for the build.
//
// As for the build, only a `dist` directory has an engine to look for.
func workerEngineFingerprint(directory string) string {
	if filepath.Base(directory) != workerBuildDirectory {
		return "entry-only"
	}
	// A relative path stops the walk at the current directory, and the same
	// worker found through an absolute one reaches an engine above it: the
	// watchers observe with a relative path and a pass with an absolute one.
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return "unreadable"
	}
	engine, found := resolveEnginePackage(filepath.Dir(absolute))
	if !found {
		return "absent"
	}
	parts := []string{hashTree(engine, isEngineModule)}
	platforms := filepath.Join(filepath.Dir(engine), "@typescript")
	entries, err := os.ReadDir(platforms)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		parts = append(parts, "absent")
	case err != nil:
		parts = append(parts, "unreadable")
	}
	for _, entry := range entries {
		// pnpm links each platform package; the content is what counts.
		real, err := filepath.EvalSymlinks(filepath.Join(platforms, entry.Name()))
		if err != nil {
			parts = append(parts, entry.Name()+"\x00unreadable")
			continue
		}
		parts = append(parts, entry.Name()+"\x00"+hashTree(real, nil))
	}
	return strings.Join(parts, "\x00")
}

// resolveEnginePackage finds the `typescript` package a module under directory
// imports, with links resolved: a pnpm checkout links it into a store whose
// sibling directories are what the platform package lives in.
func resolveEnginePackage(directory string) (string, bool) {
	for {
		candidate, err := filepath.EvalSymlinks(filepath.Join(directory, "node_modules", "typescript"))
		if err == nil {
			if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
				return candidate, true
			}
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return "", false
		}
		directory = parent
	}
}

// isEngineModule reports whether a file of the `typescript` package is something
// the worker can run, as opposed to a declaration or a source map.
func isEngineModule(name string) bool {
	return !strings.HasSuffix(name, ".map") && !strings.HasSuffix(name, ".d.ts") &&
		!strings.HasSuffix(name, ".d.cts") && !strings.HasSuffix(name, ".d.mts")
}

// hashTree hashes the regular files below directory that include accepts, or all
// of them when it is nil, by relative path and content. A directory that is not
// there is `absent` and one that cannot be read is `unreadable`: each is a fact
// of its own and neither is the hash of nothing.
func hashTree(directory string, include func(name string) bool) string {
	hash := sha256.New()
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() || (include != nil && !include(entry.Name())) {
			return nil
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(hash, "%s\x00%d\x00", filepath.ToSlash(relative), len(content)); err != nil {
			return err
		}
		_, err = hash.Write(content)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return "absent"
	}
	if err != nil {
		return "unreadable"
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// isWorkerModule reports whether a file of a worker build is JavaScript the
// worker can load, and not a compiled test.
func isWorkerModule(name string) bool {
	for _, extension := range []string{".js", ".mjs", ".cjs"} {
		if strings.HasSuffix(name, extension) {
			return !strings.HasSuffix(strings.TrimSuffix(name, extension), ".test")
		}
	}
	return false
}

// fingerprintMemo computes each directory tree and file once per pass. Units
// run concurrently and a provider package is an input of every consumer that
// names it.
type fingerprintMemo struct {
	mutex     sync.Mutex
	entries   map[string]*memoEntry
	providers map[string]string
}

type memoEntry struct {
	once  sync.Once
	value string
}

func newFingerprintMemo() *fingerprintMemo {
	return &fingerprintMemo{entries: make(map[string]*memoEntry)}
}

// withProviders records which package name is answered by which package tree,
// so a consumer's entry can depend on the provider rather than on every
// package in the workspace.
func (memo *fingerprintMemo) withProviders(packages []typeScriptPackageUnit) {
	providers := make(map[string]string, len(packages))
	for _, unit := range packages {
		providers[unit.packageValue.Name] = unit.packageValue.RootPath
	}
	memo.mutex.Lock()
	memo.providers = providers
	memo.mutex.Unlock()
}

func (memo *fingerprintMemo) provider(name string) string {
	memo.mutex.Lock()
	root, exists := memo.providers[name]
	memo.mutex.Unlock()
	if !exists {
		return "absent"
	}
	return memo.tree(root)
}

func (memo *fingerprintMemo) tree(root string) string {
	return memo.compute("tree\x00"+root, func() string { return treeFingerprint(root) })
}

func (memo *fingerprintMemo) file(path string) string {
	return memo.compute("file\x00"+path, func() string { return fileFingerprint(path) })
}

func (memo *fingerprintMemo) compute(key string, produce func() string) string {
	memo.mutex.Lock()
	entry, exists := memo.entries[key]
	if !exists {
		entry = &memoEntry{}
		memo.entries[key] = entry
	}
	memo.mutex.Unlock()
	entry.once.Do(func() { entry.value = produce() })
	return entry.value
}

// treeFingerprint hashes every source file under root by path and content.
//
// The walk deliberately over-approximates: a file the loader would exclude by
// build tag is hashed anyway, because deciding otherwise means reproducing the
// loader's own rules here, and being wrong in that direction serves facts
// nobody can reproduce. Being wrong the other way costs one analysis.
//
// node_modules is the exception. It is an input, but it is also hundreds of
// thousands of files that are a function of the lockfile, which is hashed
// instead: a hand-edited node_modules does not invalidate an entry.
func treeFingerprint(root string) string {
	digest, err := sourceobservation.TreeDigest(context.Background(), root)
	if err == nil {
		return digest
	}
	if errors.Is(err, sourceobservation.ErrAbsent) {
		return "absent"
	}
	return "unreadable"
}

func fileFingerprint(path string) string {
	digest, err := sourceobservation.FileDigest(context.Background(), path)
	if err == nil {
		return digest
	}
	if errors.Is(err, sourceobservation.ErrAbsent) {
		return "absent"
	}
	return "unreadable"
}

// isFingerprintedSource is what a unit can read: the languages this indexer
// analyses, plus the manifests that decide how they are built. It shares the
// source-observation policy so the fact cache and a published generation do
// not disagree about which changed inputs require fresh facts.
func isFingerprintedSource(name string) bool {
	return sourceobservation.IsAnalyzedSource(name)
}

// sameFacts reports what differs between a stored entry and a fresh analysis.
// The comparison is over the encoded facts, which is what gets published, and
// it names the first difference rather than dumping two graphs.
func sameFacts(cached, fresh analysisResult) error {
	if cached.notLoaded != fresh.notLoaded {
		return fmt.Errorf("not-loaded is %t, analysis says %t", cached.notLoaded, fresh.notLoaded)
	}
	cachedEncoded, err := json.Marshal(cached.set)
	if err != nil {
		return fmt.Errorf("encode cached facts: %w", err)
	}
	freshEncoded, err := json.Marshal(fresh.set)
	if err != nil {
		return fmt.Errorf("encode analysed facts: %w", err)
	}
	if string(cachedEncoded) == string(freshEncoded) {
		return nil
	}
	return fmt.Errorf("facts differ: cached %s, analysed %s",
		factsShape(cached.set), factsShape(fresh.set))
}

func factsShape(set facts.Set) string {
	return fmt.Sprintf("%d symbols/%d edges/%d unresolved/%d evidence",
		len(set.Symbols), len(set.Edges), len(set.Unresolved), len(set.Evidence))
}
