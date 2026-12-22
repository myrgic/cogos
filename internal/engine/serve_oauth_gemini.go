package engine

import (
	"net/url"
	"regexp"
	"strings"
)

const (
	oauthGeminiMetadataHost   = "accountlinking.google.com"
	oauthGeminiClientPrefix   = "https://" + oauthGeminiMetadataHost + "/clientidmetadata/user_bound_provider/user_bound_custom-mcp-"
	oauthGeminiCallbackPrefix = "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-"
	oauthGeminiSeat           = "cog-gemini"
	oauthGeminiStateMax       = 4096
)

var oauthGeminiIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type OAuthGeminiConfig struct {
	ClientID    string `yaml:"client_id"`
	RedirectURI string `yaml:"redirect_uri"`
}

func (g OAuthGeminiConfig) valid() bool {
	id, ok := strings.CutPrefix(g.ClientID, oauthGeminiClientPrefix)
	return ok && oauthGeminiIdentifier.MatchString(id) && g.RedirectURI == oauthGeminiCallbackPrefix+id
}

func (g OAuthGeminiConfig) matches(clientID, redirect string) bool {
	return g.valid() && clientID == g.ClientID && redirect == g.RedirectURI
}

// Reserve Google's CIMD origin and redirect origin on this authorization
// server; a generic OAuth allowlist entry must not bypass the exact pair.
func oauthGeminiOrigin(raw string, metadata bool) bool {
	host := "oauth-redirect.googleusercontent.com"
	if metadata {
		host = oauthGeminiMetadataHost
	}
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), host)
}
