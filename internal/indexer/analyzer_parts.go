package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"sort"
	"strings"
)

const (
	analyzerPartResolver   = "resolver"
	analyzerPartBinary     = "binary"
	analyzerPartGo         = "go"
	analyzerPartTypeScript = "typescript"
	analyzerPartPython     = "python"
	analyzerPartDart       = "dart"
	analyzerPartJava       = "java"
	analyzerPartCSharp     = "csharp"
	analyzerPartMojo       = "mojo"
	analyzerPartRust       = "rust"
	analyzerPartDigits     = 16
)

// analyzerBuilder hashes each input for the whole fingerprint and its selected part.
type analyzerBuilder struct {
	whole   hash.Hash
	parts   map[string]hash.Hash
	current hash.Hash
}

func newAnalyzerBuilder() *analyzerBuilder {
	return &analyzerBuilder{whole: sha256.New(), parts: make(map[string]hash.Hash)}
}

func (builder *analyzerBuilder) part(name string) {
	digest, found := builder.parts[name]
	if !found {
		digest = sha256.New()
		builder.parts[name] = digest
	}
	builder.current = digest
}

func (builder *analyzerBuilder) printf(format string, arguments ...any) {
	line := fmt.Sprintf(format, arguments...)
	_, _ = io.WriteString(builder.whole, line)
	_, _ = io.WriteString(builder.current, line)
}

func (builder *analyzerBuilder) fingerprint() string {
	return hex.EncodeToString(builder.whole.Sum(nil))
}

func (builder *analyzerBuilder) summary() map[string]string {
	parts := make(map[string]string, len(builder.parts))
	for name, digest := range builder.parts {
		parts[name] = hex.EncodeToString(digest.Sum(nil))[:analyzerPartDigits]
	}
	return parts
}

// AnalyzerChangedNote renders which parts of the analyzer refused how many
// entries, as `binary:39,rust:12`, and is empty when none was refused.
func (report CacheReport) AnalyzerChangedNote() string {
	if len(report.AnalyzerChanged) == 0 {
		return ""
	}
	names := make([]string, 0, len(report.AnalyzerChanged))
	for name := range report.AnalyzerChanged {
		names = append(names, name)
	}
	sort.Strings(names)
	notes := make([]string, 0, len(names))
	for _, name := range names {
		notes = append(notes, fmt.Sprintf("%s:%d", name, report.AnalyzerChanged[name]))
	}
	return strings.Join(notes, ",")
}
