package stageimport

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The package must not name the live kernel, the live Stage or any network
// path: every write goes to in-process stores under a rehearsal root. This
// reads the package's own non-test sources.
func TestNoLivePathsInSource(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := regexp.MustCompile(`6931|6932|7872|7873|7874|"net/http"|"net"|net\.Dial|http\.(Get|Post|NewRequest)|` +
		`\.hermes/profiles|workspaces/cog/\.cog/ledger|kernel\.yaml|UserHomeDir|\.cog/bin`)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		n++
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if m := forbidden.FindString(line); m != "" {
				t.Errorf("%s:%d names %q", f, i+1, m)
			}
		}
	}
	if n < 6 {
		t.Fatalf("read %d source files; the glob is wrong", n)
	}
}
