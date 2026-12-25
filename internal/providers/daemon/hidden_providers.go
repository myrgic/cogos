package daemon

import (
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"
)

// routableKeyPattern matches the providers config key that hides a provider
// from routing (engine ProviderConfig.Routable).
var routableKeyPattern = regexp.MustCompile(`(?i)\broutable\b`)

// hiddenProviderNames reads providers.yaml then providers.local.yaml and
// returns the providers whose last explicit routable value is false. A
// provider with routable: false is never part of operations, so the daemon
// readers neither keep its model loaded nor report it in kernel health.
// untrusted is true when a file that mentions routable does not parse: the
// caller then reports no entries, since any of them might be hidden.
func hiddenProviderNames(root string) (hidden map[string]bool, untrusted bool) {
	type entry struct {
		Routable *bool `yaml:"routable"`
	}
	var file struct {
		Providers map[string]entry `yaml:"providers"`
	}
	hidden = map[string]bool{}
	for _, filename := range []string{"providers.yaml", "providers.local.yaml"} {
		data, err := os.ReadFile(filepath.Join(root, ".cog", "config", filename))
		if err != nil {
			continue
		}
		file.Providers = nil
		if err := yaml.Unmarshal(data, &file); err != nil {
			if routableKeyPattern.Match(data) {
				return nil, true
			}
			continue
		}
		for name, e := range file.Providers {
			if e.Routable != nil {
				hidden[name] = !*e.Routable
			}
		}
	}
	return hidden, false
}
