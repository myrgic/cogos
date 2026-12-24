// Package vaultitem lets a kernel plane read its own secrets from the node
// vault at startup, through the node's vault CLI (scripts/cog-vault.py), so a
// new plane needs no new line in the node's env-render script.
//
// The vault stays the holder (the kernel uses a secret through it and never
// writes one). The CLI unlocks from the node identity, so no token is held
// here. Which items a plane may read is fixed in that plane's code by Check,
// not by its yaml: a yaml can name an item only inside the plane's prefix.
//
// Values are read into the kernel's memory only. They never appear in argv,
// in a log line, in an error or in a record.
package vaultitem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Reader returns the secret held by one named vault item.
type Reader func(ctx context.Context, item string) (string, error)

// ScriptPath is the vault CLI, relative to the workspace root.
const ScriptPath = "scripts/cog-vault.py"

const (
	readTimeout = 20 * time.Second
	maxValue    = 64 << 10
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,127}$`)

// Check reports whether item is a well-formed name inside prefix. Each plane
// calls it with a prefix fixed in its own code.
func Check(item, prefix string) error {
	switch {
	case !validName.MatchString(item):
		return fmt.Errorf("vault item %q is not a valid item name", item)
	case strings.Contains(item, ".."):
		return fmt.Errorf("vault item %q is not a valid item name", item)
	case !strings.HasPrefix(item, prefix):
		return fmt.Errorf("vault item %q is outside this plane's items (%s*)", item, prefix)
	}
	return nil
}

// CLI returns a Reader that runs the vault CLI from the workspace root:
// python3 <root>/scripts/cog-vault.py get <item>. It reads only items inside
// prefix, whatever its caller passes, so the allowlist holds even for a
// caller that never went through LoadConfig.
//
// The read is detached from the caller's cancellation (a client that hangs
// up mid-read does not fail it) but bounded by its own timeout.
func CLI(root, prefix string) Reader {
	script := filepath.Join(root, ScriptPath)
	return func(ctx context.Context, item string) (string, error) {
		if err := Check(item, prefix); err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "python3", script, "get", item)
		cmd.Dir = root
		// A child that keeps the pipes open cannot hold Run past the timeout.
		cmd.WaitDelay = 2 * time.Second
		var stdout limitedBuffer
		stdout.limit = maxValue
		var stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			return "", fmt.Errorf("vault item %q: %s", item, classify(stderr.String(), err))
		}
		if stdout.over {
			return "", fmt.Errorf("vault item %q: value larger than %d bytes", item, maxValue)
		}
		v := strings.TrimSpace(stdout.String())
		if v == "" {
			return "", fmt.Errorf("vault item %q: empty value", item)
		}
		return v, nil
	}
}

// classify maps the CLI's failure to a fixed message. The CLI's own stderr
// is never passed on, so nothing it prints can reach a log or a record.
func classify(stderr string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "vault CLI timed out"
	case strings.Contains(stderr, "not found"):
		return "item not found"
	case strings.Contains(stderr, "has no password/notes"):
		return "item has no secret field"
	case strings.Contains(stderr, "identity-key derivation failed"):
		return "vault unlock failed"
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() < 0 {
			return "vault CLI was stopped"
		}
		return fmt.Sprintf("vault CLI exited %d", ee.ExitCode())
	}
	var pe *exec.Error
	if errors.As(err, &pe) {
		return "vault CLI could not start"
	}
	return "vault CLI failed"
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.over || b.Len()+len(p) > b.limit {
		// Drop what was kept, so no partial value outlives the read.
		b.over = true
		b.Reset()
		return len(p), nil
	}
	return b.Buffer.Write(p)
}
