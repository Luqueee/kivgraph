// Package analyzerfingerprint records the parts of an analyzer fingerprint.
package analyzerfingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"sort"
	"sync"
)

// The parts are a diagnosis only; the fingerprint hashes the same bytes in the
// same order regardless of which part they belong to.
const (
	PartResolver   = "resolver"
	PartBinary     = "binary"
	PartGo         = "go"
	PartTypeScript = "typescript"
	PartPython     = "python"
	PartDart       = "dart"
	PartJava       = "java"
	PartCSharp     = "csharp"
	PartMojo       = "mojo"
	PartRust       = "rust"

	partUnrecorded = "unrecorded"
	partDigits     = 16
)

// Builder hashes each input for the whole fingerprint and its selected part.
type Builder struct {
	whole   hash.Hash
	parts   map[string]hash.Hash
	current hash.Hash
}

func NewBuilder() *Builder {
	return &Builder{whole: sha256.New(), parts: make(map[string]hash.Hash)}
}

// Part selects the part for subsequent writes; a part can be selected again.
func (builder *Builder) Part(name string) {
	digest, found := builder.parts[name]
	if !found {
		digest = sha256.New()
		builder.parts[name] = digest
	}
	builder.current = digest
}

func (builder *Builder) Printf(format string, arguments ...any) {
	line := fmt.Sprintf(format, arguments...)
	_, _ = io.WriteString(builder.whole, line)
	_, _ = io.WriteString(builder.current, line)
}

func (builder *Builder) Fingerprint() string {
	return hex.EncodeToString(builder.whole.Sum(nil))
}

func (builder *Builder) Summary() map[string]string {
	parts := make(map[string]string, len(builder.parts))
	for name, digest := range builder.parts {
		parts[name] = hex.EncodeToString(digest.Sum(nil))[:partDigits]
	}
	return parts
}

// recentAnalyzerParts remembers parts by fingerprint, without recomputing them.
var recentAnalyzerParts struct {
	sync.Mutex
	order   []string
	byValue map[string]map[string]string
}

const recentAnalyzerPartsKept = 8

func Remember(fingerprint string, parts map[string]string) {
	recentAnalyzerParts.Lock()
	defer recentAnalyzerParts.Unlock()
	if recentAnalyzerParts.byValue == nil {
		recentAnalyzerParts.byValue = make(map[string]map[string]string)
	}
	if _, known := recentAnalyzerParts.byValue[fingerprint]; !known {
		recentAnalyzerParts.order = append(recentAnalyzerParts.order, fingerprint)
		if len(recentAnalyzerParts.order) > recentAnalyzerPartsKept {
			delete(recentAnalyzerParts.byValue, recentAnalyzerParts.order[0])
			recentAnalyzerParts.order = recentAnalyzerParts.order[1:]
		}
	}
	recentAnalyzerParts.byValue[fingerprint] = parts
}

// PartsOf returns the parts of a fingerprint this process computed, or nil.
func PartsOf(fingerprint string) map[string]string {
	recentAnalyzerParts.Lock()
	defer recentAnalyzerParts.Unlock()
	return recentAnalyzerParts.byValue[fingerprint]
}

// Changed names differing parts, or unrecorded when the difference is unknown.
func Changed(recorded, current map[string]string) []string {
	if len(recorded) == 0 || len(current) == 0 {
		return []string{partUnrecorded}
	}
	changed := make([]string, 0)
	for name, value := range current {
		if recorded[name] != value {
			changed = append(changed, name)
		}
	}
	for name := range recorded {
		if _, still := current[name]; !still {
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		// The values differ and no part does: nothing a part can name.
		return []string{partUnrecorded}
	}
	sort.Strings(changed)
	return changed
}
