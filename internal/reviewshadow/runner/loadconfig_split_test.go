package runner

// GLUE for the split of #881 (piece 1 of 5), removed by piece 4b. This is
// TestLoadConfigChecksTheFile from credentials_test.go less its cases for
// the grant_env and claude_oauth_token_from_env options, which do not
// exist until piece 4b; piece 4b deletes this file and adds the whole test.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Every config must be this user's, writable by no one else, not a link,
// and in a directory only this user can write (unix), credential option
// or not.
func TestLoadConfigChecksTheFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("owner and mode are not checked on Windows")
	}
	dir := t.TempDir()
	write := func(dir, name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	plain := fmt.Sprintf(`{"reviewers": {"blind_b": {"kind": "http", "class": "local", "model": "local", "endpoint": %q}}}`, "http://127.0.0.1:6931/v1/chat/completions")
	for mode, ok := range map[os.FileMode]bool{0o600: true, 0o644: true, 0o400: true, 0o620: false, 0o602: false, 0o666: false} {
		for kind, body := range map[string]string{"plain": plain} {
			_, err := LoadConfig(write(dir, fmt.Sprintf("%s-%o.json", kind, mode), body, mode))
			if (err == nil) != ok {
				t.Errorf("%s, mode %o: %v", kind, mode, err)
			}
		}
	}
	// A link is refused even when its target would pass.
	target := write(dir, "target.json", plain, 0o600)
	if _, err := LoadConfig(target); err != nil {
		t.Fatalf("target: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("link: %v", err)
	}
	// Not a regular file.
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
	// The directory holding it: group- or world-writable is refused, sticky
	// or not; 0755 and 0700 are fine.
	for mode, ok := range map[os.FileMode]bool{0o700: true, 0o755: true, 0o770: false, 0o757: false, 0o777 | os.ModeSticky: false} {
		sub := filepath.Join(dir, fmt.Sprintf("d%o", mode))
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		p := write(sub, "c.json", plain, 0o600)
		if err := os.Chmod(sub, mode); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		if (err == nil) != ok {
			t.Errorf("directory mode %v: %v", mode, err)
		}
		if !ok && err != nil && !strings.Contains(err.Error(), "directory") {
			t.Errorf("directory mode %v: %v", mode, err)
		}
	}
	// A directory above that others can write, not sticky, is refused.
	open := filepath.Join(dir, "open")
	inner := filepath.Join(open, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	p := write(inner, "c.json", plain, 0o600)
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "above it") {
		t.Errorf("writable ancestor: %v", err)
	}
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err != nil {
		t.Errorf("sticky ancestor: %v", err)
	}
	// Owned by someone else: only root can make such a file here.
	if os.Getuid() == 0 {
		p := write(dir, "other.json", plain, 0o600)
		if err := os.Chown(p, 65534, -1); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Errorf("owned by another user: %v", err)
		}
		// Its directory, or one above that, owned by another user (who
		// could chmod it and swap the file) is refused too.
		for _, depth := range []int{0, 1} {
			top := filepath.Join(dir, fmt.Sprintf("other-dir-%d", depth))
			holder := top
			if depth == 1 {
				holder = filepath.Join(top, "inner")
			}
			if err := os.MkdirAll(holder, 0o755); err != nil {
				t.Fatal(err)
			}
			p := write(holder, "c.json", plain, 0o600)
			if err := os.Chown(top, 65534, -1); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "neither this user nor root") {
				t.Errorf("directory owned by another user, depth %d: %v", depth, err)
			}
		}
	}
}
