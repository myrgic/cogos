package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tool refuses to start without what it needs, before any read.
func TestRunRefusesIncompleteInvocations(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "review-shadow.json")
	if err := os.WriteFile(cfg, []byte(`{"api_key":"x","reviewers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no pr":          {"--config", cfg},
		"stray argument": {"--pr", "1", "--config", cfg, "extra"},
		"missing config": {"--pr", "1", "--config", filepath.Join(dir, "absent.json")},
		"key in config":  {"--pr", "1", "--config", cfg},
		"unknown flag":   {"--pr", "1", "--post"},
		"workflow flag":  {"--pr", "1", "--config", writeConfig(t, dir), "--workflow", "x.hcl"},
		"ci flag":        {"--pr", "1", "--config", writeConfig(t, dir), "--ci-workflow", "x.yml"},
		"bad config":     {"--pr", "1", "--config", writeConfig(t, dir), "--repo", "../x"},
	} {
		var out bytes.Buffer
		if err := run(context.Background(), args, &out); err == nil {
			t.Errorf("%s: ran", name)
		}
		if out.Len() != 0 {
			t.Errorf("%s: printed %q", name, out.String())
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("the tool wrote under %s: %d entries", dir, len(entries))
	}
}

func writeConfig(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "ok.json")
	cfg := `{"reviewers":{"blind_a":{"kind":"cli","class":"sonnet","model":"m","command":["x"]}}}`
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUsageNamesThePrototype(t *testing.T) {
	if !strings.Contains(usage, "PROTOTYPE") || !strings.Contains(usage, "posts nothing") {
		t.Fatal("usage does not say what the tool is")
	}
}
