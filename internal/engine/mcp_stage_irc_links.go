// mcp_stage_irc_links.go — IRC seats opened by a share-store link.
//
// The OAuth door only ever acts for the owner, so a guest (a person or their
// agent) cannot hold an OAuth seat. An IRC seat key gives one IRC account to
// one link instead: a "connector" link on surface stage/irc/<account>, issued
// with POST /v1/stage/irc-keys (serve_stage_irc_keys.go) and used at
// /mcp-connector/<key>/mcp. It opens
// the IRC tools (stageIRCToolNames) as that account and nothing else: no room,
// no other tool, no page.
//
// Both halves are needed: a live link, and that account under link_seats in
// the COG_STAGE_IRC_CONFIG file. The store holds one live link per surface, so
// minting again replaces the account's key, and revoking the link closes the
// seat on its next request, neither needing a restart.
package engine

import (
	"errors"
	"regexp"
	"strings"

	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

const stageIRCSurfacePrefix = "stage/irc/"

var stageIRCAccountRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,23}$`)

type stageIRCLinkSeat struct {
	Account  string `json:"account"`
	Password string `json:"password"`
}

// stageIRCLinkAccount is the IRC account l opens, or ok=false when l is not an
// IRC seat key. A link that names the owner is never one.
func stageIRCLinkAccount(l *ShareLink) (string, bool) {
	if l == nil || l.LinkID == "" || l.Kind != ShareLinkKindConnector || !validActorID(l.Actor) || stageConnectorActorIsOwner(l.Actor) {
		return "", false
	}
	account, ok := strings.CutPrefix(l.Surface, stageIRCSurfacePrefix)
	return account, ok && stageIRCAccountRe.MatchString(account)
}

func isStageIRCLink(l *ShareLink) bool {
	_, ok := stageIRCLinkAccount(l)
	return ok
}

// loadStageIRCLinkSeats builds the link seats. An account may not repeat, or
// name an OAuth seat's, in any case (IRC names are case-insensitive), and no
// two accounts of the file share a password.
func loadStageIRCLinkSeats(config stageIRCConfig) (map[string]stageIRCSeat, error) {
	names := map[string]bool{"chaz": true, "cogdot": true}
	passwords := map[string]bool{config.Chaz.Password: true}
	if config.CogDot != nil {
		passwords[config.CogDot.Password] = true
	}
	links := map[string]stageIRCSeat{}
	for _, in := range config.LinkSeats {
		name := strings.ToLower(in.Account)
		if !stageIRCAccountRe.MatchString(in.Account) || names[name] || passwords[in.Password] {
			return nil, errors.New("invalid IRC link seat")
		}
		names[name], passwords[in.Password] = true, true
		client, err := ircrelay.NewClient(config.Address, config.ServerName, []byte(config.CACertPEM), in.Account, in.Password)
		if err != nil {
			return nil, err
		}
		links[in.Account] = stageIRCSeat{name: in.Account, client: client}
	}
	return links, nil
}

// authorizeLink is the seat the key door's own link opens. The door resolves
// the link again on every request, so a revoked one never gets here.
func (s *stageIRC) authorizeLink(key *stageKeyScope) (stageIRCSeat, bool) {
	seat, ok := s.links[key.IRC]
	if key.IRC == "" || !ok {
		return stageIRCSeat{}, false
	}
	seat.principal = key.Actor
	return seat, true
}
