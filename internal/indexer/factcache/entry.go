// Package factcache encodes and decodes cached analysis facts.
package factcache

import "github.com/Luqueee/kivgraph/internal/facts"

// InputKind names how an input is fingerprinted.
type InputKind string

// Input records one thing a unit read and what it looked like.
type Input struct {
	Kind        InputKind `json:"kind"`
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
}

// Entry contains one unit's facts and the inputs that produced them.
type Entry struct {
	Version       int               `json:"version"`
	Unit          string            `json:"unit"`
	Analyzer      string            `json:"analyzer"`
	AnalyzerParts map[string]string `json:"analyzer_parts,omitempty"`
	LocalAddress  string            `json:"local_address"`
	Inputs        []Input           `json:"inputs"`

	Set             facts.Set                 `json:"set"`
	NotLoaded       bool                      `json:"not_loaded"`
	LoadDiagnostics int                       `json:"load_diagnostics"`
	Definitions     int                       `json:"definitions"`
	References      int                       `json:"references"`
	Unresolved      int                       `json:"unresolved"`
	Symbols         int                       `json:"symbols"`
	Detail          string                    `json:"detail"`
	Diagnostics     []string                  `json:"diagnostics,omitempty"`
	Requested       []string                  `json:"requested,omitempty"`
	Composed        map[string]ComposedTarget `json:"composed,omitempty"`
}

// ComposedTarget describes a provider target named without reading its declaration.
type ComposedTarget struct {
	Repository string
	Package    string
	Symbol     string
}
