// cli_doctor_hermesprofile.go: the parts of a Hermes profile, and of the .env
// files beside it, that doctor reads.
package engine

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// hermesProfile is the subset of a Hermes profile config.yaml doctor reads.
type hermesProfile struct {
	Name         string
	Path         string
	Providers    map[string]hermesProvider
	ModelBaseURL string // model.base_url
}

type hermesProvider struct {
	BaseURL string
}

func (p hermesProfile) label() string { return "~/.hermes/profiles/" + p.Name + "/config.yaml" }

// loadHermesProfiles parses every ~/.hermes/profiles/*/config.yaml under home.
func loadHermesProfiles(home string) []hermesProfile {
	if home == "" {
		return nil
	}
	var out []hermesProfile
	for _, path := range globQuiet(filepath.Join(home, ".hermes", "profiles", "*", "config.yaml")) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc struct {
			Providers map[string]struct {
				BaseURL string `yaml:"base_url"`
			} `yaml:"providers"`
			Model yaml.Node `yaml:"model"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			continue
		}
		p := hermesProfile{
			Name:      filepath.Base(filepath.Dir(path)),
			Path:      path,
			Providers: map[string]hermesProvider{},
		}
		for n, pr := range doc.Providers {
			p.Providers[n] = hermesProvider{BaseURL: pr.BaseURL}
		}
		if doc.Model.Kind == yaml.MappingNode { // a bare string is a model name with no base_url
			for i := 0; i+1 < len(doc.Model.Content); i += 2 {
				v := strings.TrimSpace(doc.Model.Content[i+1].Value)
				if doc.Model.Content[i].Value == "base_url" && v != "null" && v != "None" {
					p.ModelBaseURL = v
				}
			}
		}
		out = append(out, p)
	}
	return out
}

var dotenvLineRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)

// parseDotenvMap parses KEY=VALUE lines (comments and non-matching lines
// skipped, one layer of matching quotes stripped).
func parseDotenvMap(s string) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := dotenvLineRE.FindStringSubmatch(line); m != nil {
			v := strings.TrimSpace(m[2])
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				v = v[1 : len(v)-1]
			}
			out[m[1]] = v
		}
	}
	return out
}
