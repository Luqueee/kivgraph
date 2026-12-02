//go:build unix

package mojoloader

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunServerStopsWhenParentDeadlineExpires(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(t.TempDir(), "mojo-server")
	if err := os.WriteFile(server, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := runServer(ctx, server, root, func(c *client) error {
		return c.call("initialize", nil, nil)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runServer() error = %v, want parent deadline", err)
	}
}
