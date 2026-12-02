package analyzerfingerprint

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"
)

func TestBuilderKeepsWholeAndRevisitedPartBytes(t *testing.T) {
	builder := NewBuilder()
	builder.Part("go")
	builder.Printf("first=%s\x00", "one")
	builder.Part("rust")
	builder.Printf("second=%d\x00", 2)
	builder.Part("go")
	builder.Printf("third=%t\x00", true)

	whole := sha256.Sum256([]byte("first=one\x00second=2\x00third=true\x00"))
	goPart := sha256.Sum256([]byte("first=one\x00third=true\x00"))
	rustPart := sha256.Sum256([]byte("second=2\x00"))
	if got, want := builder.Fingerprint(), fmt.Sprintf("%x", whole); got != want {
		t.Fatalf("fingerprint = %q, want %q", got, want)
	}
	want := map[string]string{"go": fmt.Sprintf("%x", goPart)[:16], "rust": fmt.Sprintf("%x", rustPart)[:16]}
	if got := builder.Summary(); !maps.Equal(got, want) {
		t.Fatalf("parts = %v, want %v", got, want)
	}
}

func TestChangedAnalyzerPartsSaysNothingItCannotKnow(t *testing.T) {
	parts := map[string]string{"go": "a", "rust": "b"}
	for name, test := range map[string]struct {
		recorded, current map[string]string
		want              []string
	}{
		"an entry written before the parts were kept": {nil, parts, []string{"unrecorded"}},
		"a value that was not computed here":          {parts, nil, []string{"unrecorded"}},
		"neither side has parts":                      {nil, nil, []string{"unrecorded"}},
		// The values differed or the cache would not be here, so two equal parts
		// are a gap in the record and not a reason to say nothing.
		"equal parts under different values": {parts, maps.Clone(parts), []string{"unrecorded"}},
		"a part the entry never had":         {map[string]string{"go": "a"}, parts, []string{"rust"}},
		"a part the pass no longer has":      {parts, map[string]string{"go": "a"}, []string{"rust"}},
		"a part with another value":          {parts, map[string]string{"go": "a", "rust": "c"}, []string{"rust"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Changed(test.recorded, test.current); !slices.Equal(got, test.want) {
				t.Fatalf("changedAnalyzerParts() = %q, want %q", got, test.want)
			}
		})
	}
}

// The memory of parts is by value and bounded: a process that computes the
// fingerprint again and again, a watcher, does not collect them.
func TestRememberedAnalyzerPartsAreBounded(t *testing.T) {
	first := "bounded-fingerprint-0"
	for index := range recentAnalyzerPartsKept + 1 {
		Remember(fmt.Sprintf("bounded-fingerprint-%d", index), map[string]string{"go": fmt.Sprint(index)})
	}
	if PartsOf(first) != nil {
		t.Fatal("the oldest fingerprint is still remembered past the bound")
	}
	last := fmt.Sprintf("bounded-fingerprint-%d", recentAnalyzerPartsKept)
	if got := PartsOf(last); got["go"] != fmt.Sprint(recentAnalyzerPartsKept) {
		t.Fatalf("the newest fingerprint is not remembered: %v", got)
	}
	if PartsOf("never computed here") != nil {
		t.Fatal("parts were invented for a fingerprint nobody computed")
	}
}
