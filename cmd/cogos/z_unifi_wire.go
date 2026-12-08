// z_unifi_wire.go — wires the read-only UniFi gateway tools into the kernel
// daemon. Named so its init() runs after z_conversations_wire.go and chains on
// top of the MCP extensions registered there.
package main

import (
	"github.com/myrgic/cogos/internal/providers/all"
	"github.com/myrgic/cogos/internal/unifi"
)

var daemonUniFiProvider = unifi.NewProvider()

func init() {
	all.RegisterUniFi(daemonUniFiProvider)
}
