// z_plugins_wire.go — installs the user-configured plugins (bitwarden) and
// serves the providers declared for them. Named so its init() runs after
// z_conversations_wire.go and chains on top of the MCP extensions set there.
package main

import (
	"github.com/myrgic/cogos/internal/plugin"
	"github.com/myrgic/cogos/internal/providers/all"
)

var daemonPluginHost = plugin.NewHost(all.LocalNodeName())

func init() {
	all.RegisterPlugins(daemonPluginHost)
}
