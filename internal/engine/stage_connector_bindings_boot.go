// stage_connector_bindings_boot.go — the server's connector binding table
// (connector_bindings.go), built once at boot (amendment two-tracks §6, §13
// "The binding table's construction on the Server").
//
// The table's key is the vaulted binding-HMAC key, vault item
// stage/refs-hmac-key: the key the vaulting pass and the export used to HMAC
// every CW- id (§5.4), so an imported row's id_hmac and the HMAC of the raw id
// a seat presents agree. The kernel reads vault items the way it reads its
// provider keys: kernel-vault-env.sh (the unit's ExecStartPre) renders the
// item into the 0600 EnvironmentFile, and the kernel reads the variable
// COGOS_STAGE_REFS_HMAC_KEY once, at the first server construction. The
// value's bytes are the key exactly as stored (the vaulting tool HMACs with
// key.encode(), the UTF-8 of the stored string), with surrounding whitespace
// trimmed. The variable is then removed from the process environment, so no
// child process (a managed Hermes session, a hook) inherits it.
//
// No key: the table stays nil, every binding answers Python's frozen "unknown
// binding ...; call attach_room first" (the empty state, stage_empty_backend.go),
// and one warning names the missing item. The value is never logged.
package engine

import (
	"log/slog"
	"os"
	"strings"
	"sync"
)

const (
	// StageRefsHMACKeyEnv carries the binding-HMAC key into the kernel.
	StageRefsHMACKeyEnv = "COGOS_STAGE_REFS_HMAC_KEY"
	// StageRefsHMACKeyVaultItem is the vault item the env var is rendered from.
	StageRefsHMACKeyVaultItem = "stage/refs-hmac-key"
)

var stageRefsHMACKey struct {
	once sync.Once
	key  []byte
}

// loadStageRefsHMACKey returns the binding-HMAC key from the environment,
// read once per process and then unset. nil when absent.
func loadStageRefsHMACKey() []byte {
	stageRefsHMACKey.once.Do(func() {
		v, ok := os.LookupEnv(StageRefsHMACKeyEnv)
		if !ok {
			return
		}
		_ = os.Unsetenv(StageRefsHMACKeyEnv)
		if v = strings.TrimSpace(v); v != "" {
			stageRefsHMACKey.key = []byte(v)
		}
	})
	if stageRefsHMACKey.key == nil {
		return nil
	}
	return append([]byte(nil), stageRefsHMACKey.key...)
}

// openServerConnectorBindings builds the server's table from key, replaying
// the connector-bindings ledger bucket strictly. It returns nil (every
// binding unknown) when there is no usable key, after one warning, and when
// the bucket cannot be replayed whole (a read or scan error, a line that does
// not parse, a malformed or unknown event), after one error naming the cause.
func openServerConnectorBindings(workspaceRoot string, key []byte) *ConnectorBindingStore {
	if len(key) == 0 {
		slog.Warn("serve: connector binding table not loaded: no binding-HMAC key; every connector binding answers \"unknown binding\"",
			"vault_item", StageRefsHMACKeyVaultItem, "env", StageRefsHMACKeyEnv)
		return nil
	}
	if _, err := NewConnectorBindingStore("", key); err != nil {
		slog.Warn("serve: connector binding table not loaded: the binding-HMAC key is unusable; every connector binding answers \"unknown binding\"",
			"vault_item", StageRefsHMACKeyVaultItem, "err", err)
		return nil
	}
	st, err := RebuildConnectorBindingStoreFromLedgerStrict(workspaceRoot, key)
	if err != nil {
		// Fail closed: a table replayed only in part could serve a binding a
		// skipped line retired. No table means every binding is unknown.
		slog.Error("serve: connector binding table not loaded: the connector-bindings ledger cannot be replayed whole; every connector binding answers \"unknown binding\" until it is repaired",
			"err", err)
		return nil
	}
	slog.Info("serve: connector binding table loaded", "bindings", st.Len())
	return st
}

// ConnectorBindings returns the server's connector binding table, nil when
// no binding-HMAC key was loaded. The importer's operator step imports into
// this one instance (in-process), and the native Stage resolver reads it.
func (s *Server) ConnectorBindings() *ConnectorBindingStore {
	if s == nil {
		return nil
	}
	return s.connectorBindings
}
