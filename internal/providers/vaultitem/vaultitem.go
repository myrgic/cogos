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
// python3 <root>/scripts/cog-vault.py get <item>.
func CLI(root string) Reader {
	script := filepath.Join(root, ScriptPath)
	return func(ctx context.Context, item string) (string, error) {
		if !validName.MatchString(item) {
			return "", fmt.Errorf("vault item %q is not a valid item name", item)
		}
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "python3", script, "get", item)
		cmd.Dir = root
		var stdout limitedBuffer
		stdout.limit = maxValue
		var stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			// The CLI's stderr names the item and the failure, never a value.
			return "", fmt.Errorf("vault item %q: %s", item, firstLine(stderr.String(), err))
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

func firstLine(stderr string, err error) string {
	line := strings.TrimSpace(strings.SplitN(stderr, "\n", 2)[0])
	if line == "" {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Sprintf("vault CLI exited %d", ee.ExitCode())
		}
		return err.Error()
	}
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.over = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}
