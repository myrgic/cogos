//go:build linux || darwin

package engine

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Item 6: opening a FIFO for reading blocks until a writer appears, so a
// FIFO in the workspace stalled the Go walk of cog_grep_files, and
// cog_read_file on one hung the call.
func TestContentReads_FIFONeverBlocks(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	writeProbeFile(t, filepath.Join(root, "docs", "a.md"), "needle\n")
	fifo := filepath.Join(root, "docs", "pipe.md")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	mustSymlink(t, fifo, filepath.Join(root, "docs", "pipe-link.md"))

	within := func(name string, f func() string) string {
		t.Helper()
		done := make(chan string, 1)
		go func() { done <- f() }()
		select {
		case out := <-done:
			return out
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: blocked on the FIFO", name)
			return ""
		}
	}
	for _, rg := range []bool{true, false} {
		m := guardTestServer(t, root)
		m.grepWithoutRipgrep = !rg
		text := within("grep", func() string {
			return toolOut(m.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "needle", Path: "docs", Res: "full"}))
		})
		if !strings.Contains(text, "docs/a.md") {
			t.Errorf("grep rg=%v: %.200q, want docs/a.md", rg, text)
		}
	}
	m := guardTestServer(t, root)
	for _, p := range []string{"docs/pipe.md", "docs/pipe-link.md"} {
		text := within(p, func() string {
			return toolOut(m.toolReadFile(context.Background(), stampedRequest(ScopeWrite), readFileInput{Path: p, Res: "full"}))
		})
		if !strings.Contains(text, "not a regular file") {
			t.Errorf("cog_read_file %s: %.200q, want not a regular file", p, text)
		}
	}
}

// A FIFO as the search root itself, or a symlink to one: ripgrep opens an
// explicit path whatever its type, so the root must be a directory or a
// regular file. Not parallel: shortens the ripgrep deadline so a regression
// fails fast instead of hanging.
func TestToolGrepFiles_FIFOSearchRootRefused(t *testing.T) {
	root := makeWorkspace(t)
	fifo := filepath.Join(root, "docs", "pipe")
	writeProbeFile(t, filepath.Join(root, "docs", "a.md"), "needle\n")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	mustSymlink(t, fifo, filepath.Join(root, "pipe-link"))
	prev := grepRipgrepTimeout
	grepRipgrepTimeout = 3 * time.Second
	t.Cleanup(func() { grepRipgrepTimeout = prev })
	for _, rg := range []bool{true, false} {
		m := guardTestServer(t, root)
		m.grepWithoutRipgrep = !rg
		for _, p := range []string{"docs/pipe", "pipe-link"} {
			start := time.Now()
			text := toolOut(m.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "needle", Path: p, Res: "full"}))
			if !strings.Contains(text, "not a regular file") {
				t.Errorf("grep rg=%v root %s: %.200q, want not a regular file", rg, p, text)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("grep rg=%v root %s took %v", rg, p, d)
			}
		}
	}
}
