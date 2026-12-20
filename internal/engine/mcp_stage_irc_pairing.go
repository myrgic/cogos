package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
)

const stageIRCPairingReceiptEnv = "COG_STAGE_IRC_PAIRING_RECEIPT"

// stageIRCPairingReceipt reports only the authenticated caller's own grant
// fingerprint, for the operator to match against their local grant inventory.
// A receipt is neither a credential nor authority to use IRC. It does not
// alter the exact-grant check in stageIRC.authorize.
func stageIRCPairingReceipt(ctx context.Context) (pyObj, bool) {
	if os.Getenv(stageIRCPairingReceiptEnv) != "1" {
		return nil, false
	}
	grant, ok := stageOAuthGrantFromContext(ctx)
	if !ok || !oauthGrantIDRe.MatchString(grant.GrantID) {
		return nil, false
	}
	var seat string
	switch grant.ClientID {
	case stageOAuthStageWebClient:
		seat = "Chaz"
	case stageOAuthDotClient:
		seat = "CogDot"
	default:
		return nil, false
	}
	// Purpose separation avoids creating a general-purpose cross-feature ID.
	sum := sha256.Sum256([]byte("cogos-stage-irc-pairing/v1\x00" + grant.GrantID))
	return pyObj{{"seat", seat}, {"grant_fingerprint", hex.EncodeToString(sum[:])}}, true
}
