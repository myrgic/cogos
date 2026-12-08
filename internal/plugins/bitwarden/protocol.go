// Package bitwarden is the kernel side of the "bitwarden" plugin: user-level
// vaults (a self-hosted Vaultwarden or a hosted Bitwarden account) that Cog may
// use on a person's behalf but never unlocks by itself. Each vault is a
// provider declared in a namespace (see internal/plugin) and served by its own
// broker process, cog-vaultd (internal/plugins/bitwarden/broker,
// cmd/cog-vaultd). The broker runs as the vault's OS user, holds the unlocked
// `bw` session in its own memory, and is the only thing that runs `bw` against
// that vault. The kernel talks to it over a Unix socket with the protocol in
// this file.
//
// # The invariant
//
// No message in this protocol carries a secret value. There is no operation
// that returns a password, a TOTP code, a note or a custom field value. What
// crosses the socket is metadata (names, URIs, field names, dates) and
// fingerprints. Values move only from the broker into a sink the vault's owner
// declared in the broker's own config (a command's environment or stdin, an
// exact file path). A caller picks a sink by name; it cannot describe one.
//
// This is distinct from a node's system vault (the vaultwarden service Cog
// unlocks unattended). Nothing here reads or writes that vault except through
// a deposit sink the owner declares and approves per use.
package bitwarden

import "time"

// Op names. The set is closed: the broker refuses anything else.
const (
	OpStatus        = "status"
	OpRequestUnlock = "request_unlock"
	OpLock          = "lock"
	OpSync          = "sync"
	OpSearch        = "search"
	OpDescribe      = "describe"
	OpInject        = "inject"
	OpEnsure        = "ensure"
	OpDeposit       = "deposit"
)

// Request is one call to a broker. One request per connection, JSON, newline
// terminated.
type Request struct {
	Op     string `json:"op"`
	Caller string `json:"caller,omitempty"`

	// search
	Query string `json:"query,omitempty"`

	// describe, inject, deposit: an item name (exact, in the exposed
	// folder) or an id_hash from search/describe.
	Item string `json:"item,omitempty"`

	// inject, deposit: which value of the item. "password" (default),
	// "username", "totp", "notes", or "field:<name>".
	Field string `json:"field,omitempty"`

	// inject: the name of a sink declared in the broker config.
	Sink string `json:"sink,omitempty"`

	// inject, deposit, ensure: an approval the owner granted for exactly
	// this item and sink. Single use.
	ApprovalID string `json:"approval_id,omitempty"`

	// ensure
	Name   string `json:"name,omitempty"`
	URI    string `json:"uri,omitempty"`
	Length int    `json:"length,omitempty"`
}

// Response is the broker's answer. Result is one of the *Result types below,
// decoded by the caller according to Op.
type Response struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// Lock states as reported by `bw status`, plus "unavailable" when the broker
// cannot run bw or reach its server.
const (
	StateUnauthenticated = "unauthenticated"
	StateLocked          = "locked"
	StateUnlocked        = "unlocked"
	StateUnavailable     = "unavailable"
)

// StatusResult describes a vault without touching any item.
type StatusResult struct {
	Vault         string     `json:"vault"`
	Owner         string     `json:"owner,omitempty"`
	ServerKind    string     `json:"server_kind"` // "self-hosted" or "hosted"
	Server        string     `json:"server"`
	State         string     `json:"state"`
	Unattended    bool       `json:"unattended"`
	ExposedFolder string     `json:"exposed_folder"`
	ItemCount     *int       `json:"item_count,omitempty"`
	LastSync      *time.Time `json:"last_sync,omitempty"`
	IdleLockIn    string     `json:"idle_lock_in,omitempty"`
	HardLockIn    string     `json:"hard_lock_in,omitempty"`
	Sinks         []string   `json:"sinks"`
	DepositSink   string     `json:"deposit_sink,omitempty"`
	Pending       []Approval `json:"pending_approvals,omitempty"`
	Error         string     `json:"error,omitempty"`
}

// UnlockResult answers request_unlock. URL is the one-time unlock page on
// the broker's LAN listener; it is shown to the person, never a password
// prompt in chat.
type UnlockResult struct {
	State     string    `json:"state"` // "already_unlocked" or "pending"
	URL       string    `json:"url,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Notified  bool      `json:"notified"`
}

// ItemMeta is everything about an item that may leave the broker.
type ItemMeta struct {
	Name         string    `json:"name"`
	IDHash       string    `json:"id_hash"`
	Type         string    `json:"type"`
	URIs         []string  `json:"uris,omitempty"`
	HasUsername  bool      `json:"has_username"`
	HasPassword  bool      `json:"has_password"`
	HasTOTP      bool      `json:"has_totp"`
	HasNotes     bool      `json:"has_notes"`
	FieldNames   []string  `json:"field_names,omitempty"`
	ValueHash    string    `json:"value_hash,omitempty"` // keyed fingerprint of the password
	RevisionDate time.Time `json:"revision_date"`
	Policy       string    `json:"policy"`
}

// SearchResult answers search.
type SearchResult struct {
	Items     []ItemMeta `json:"items"`
	Truncated bool       `json:"truncated,omitempty"`
}

// Approval is a pending or granted per-use approval. It names what would
// move and where, never the value.
type Approval struct {
	ID         string    `json:"id"`
	Op         string    `json:"op"`
	Item       string    `json:"item"`
	ItemIDHash string    `json:"item_id_hash,omitempty"`
	Field      string    `json:"field,omitempty"`
	Sink       string    `json:"sink,omitempty"`
	Detail     string    `json:"detail,omitempty"` // ensure: the bound length and URI
	Caller     string    `json:"caller,omitempty"`
	URL        string    `json:"url,omitempty"` // approve page; approving needs the master password
	ExpiresAt  time.Time `json:"expires_at"`
	Granted    bool      `json:"granted"`
}

// SinkResult answers inject and deposit. When the item's policy is "ask" and
// no granted approval was passed, Status is "approval_required" and Approval
// says where the person approves it.
type SinkResult struct {
	Status     string    `json:"status"` // "delivered" or "approval_required"
	Item       string    `json:"item"`
	ItemIDHash string    `json:"item_id_hash"`
	Field      string    `json:"field"`
	Sink       string    `json:"sink"`
	SinkKind   string    `json:"sink_kind,omitempty"`
	Length     int       `json:"length,omitempty"`     // not reported for totp
	ValueHash  string    `json:"value_hash,omitempty"` // not reported for totp
	ExitCode   *int      `json:"exit_code,omitempty"`
	Policy     string    `json:"policy"`
	Approval   *Approval `json:"approval,omitempty"`
}

// EnsureResult answers ensure.
type EnsureResult struct {
	Status   string    `json:"status"` // "created", "already_present" or "approval_required"
	Item     *ItemMeta `json:"item,omitempty"`
	Length   int       `json:"length,omitempty"`
	Approval *Approval `json:"approval,omitempty"`
}

// SyncResult answers sync.
type SyncResult struct {
	ItemCount int       `json:"item_count"`
	SyncedAt  time.Time `json:"synced_at"`
}

// LockResult answers lock.
type LockResult struct {
	State string `json:"state"`
}
