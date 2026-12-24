// stage_import_wire.go — registers the Stage importer's operator routes
// (POST/GET /v1/stage/import..., internal/engine/stageimportop) on the main
// listener. The importer imports engine, so the routes are added from here
// through engine.RegisterHTTPExtensions rather than from inside engine. The
// routes are loopback-only and need an admin grant; registering them runs
// nothing.
package main

import "github.com/myrgic/cogos/internal/engine/stageimportop"

func init() {
	stageimportop.Register()
}
