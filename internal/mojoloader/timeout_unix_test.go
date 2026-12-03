//go:build unix

package mojoloader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunServerStopsWhenParentDeadlineExpires(t *testing.T) {
	root := t.TempDir()
	dir := t.TempDir()
	server := filepath.Join(dir, "mojo-server")
	started := filepath.Join(dir, "started")
	script := fmt.Sprintf("#!/bin/sh\n: > %q\nexec sleep 60\n", started)
	if err := os.WriteFile(server, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runServer(ctx, server, root, func(c *client) error {
			return c.call("initialize", nil, nil)
		})
	}()
	startDeadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		} else if !os.IsNotExist(err) || time.Now().After(startDeadline) {
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("runServer() error = %v, want parent deadline", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("runServer did not stop promptly after the deadline")
	}
}
