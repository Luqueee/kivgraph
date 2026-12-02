package indexer

import (
	"fmt"
	"sort"
	"strings"
)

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
