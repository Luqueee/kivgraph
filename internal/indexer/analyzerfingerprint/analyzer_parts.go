// Package analyzerfingerprint records the parts of an analyzer fingerprint.
package analyzerfingerprint

import (
	"sort"
	"sync"
)

const partUnrecorded = "unrecorded"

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
