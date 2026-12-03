// Package memory enforces the index process tree's memory budget.
package memory

// The budget covers the whole index process tree, not just the Go heap.
const maxIndexMemoryBytes = 2 << 30
