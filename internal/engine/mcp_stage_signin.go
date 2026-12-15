// mcp_stage_signin.go — review_sign_ins on the scoped "stage" tool set: the
// owner approves or denies a pending Stage sign-in (an OAuth consent request)
// from his own connector session, through an MCP elicitation form.
//
// The model can raise the form; only the person can answer it. The tool takes
// no answer, decision, code or request id argument. For each pending sign-in
// it sends elicitation/create to the calling client, and the host shows that
// form to the person. What comes back is the JSON-RPC response to the
// server's own request, which the model does not author, and it is applied by
// Server.oauthConsentAnswerByGrant (serve_oauth_consent_elicit.go) under the
// paired page's rules: the approval must carry the user code shown on the
// device that is signing in (a wrong code is a deny), and the session's grant
// must be the owner's, from an admitted client, itself approved on a live
// paired device. The user code is never put in the form, the tool result or
// any log.
//
// Trust assumption, stated plainly: the client host shows the form to the
// person and never lets the model fill it in (MCP: clients MUST let the user
// review, change, decline or cancel). A host that let a model answer, on a
// device where the model can also read the signing-in screen, could approve.
// That is why the admitted clients are a short explicit list
// (oauth.elicitation_clients) and agent seats are never on it.
//
// Off (oauth.elicitation_consent false), or for a caller that may not answer,
// the tool says so and sends no form.
package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageSignInMaxPerCall bounds how many forms one call raises.
const stageSignInMaxPerCall = 3

// stageSignInFormTimeout bounds how long one form may wait for the person.
const stageSignInFormTimeout = 5 * time.Minute

// StageSignIn is one pending sign-in as the form shows it. No user code.
type StageSignIn struct {
	ID         string
	ClientHost string
	ClientName string
	Scope      []string
	ExpiresAt  time.Time
}

// StageSignInSource is review_sign_ins' view of the kernel's consent requests.
type StageSignInSource interface {
	// MayAnswer reports whether the session bound to grantID may answer.
	MayAnswer(grantID string) bool
	// Pending lists the pending sign-ins, oldest first.
	Pending() []StageSignIn
	// Answer applies the person's elicited answer: decision "approve" or
	// "deny", code as typed. It returns an outcome word.
	Answer(grantID, id, decision, code string) (string, error)
}

// stageServerSignIns is the production source.
type stageServerSignIns struct{ s *Server }

func (p stageServerSignIns) MayAnswer(grantID string) bool {
	_, ok := p.s.oauthElicitationApprover(grantID)
	return ok
}

func (p stageServerSignIns) Pending() []StageSignIn {
	cards := p.s.oauthSignInCards()
	out := make([]StageSignIn, 0, len(cards))
	for _, c := range cards {
		exp, _ := time.Parse(time.RFC3339, c.ExpiresAt)
		out = append(out, StageSignIn{ID: c.RequestID, ClientHost: c.ClientHost, ClientName: c.ClientName, Scope: c.Scope, ExpiresAt: exp})
	}
	return out
}

func (p stageServerSignIns) Answer(grantID, id, decision, code string) (string, error) {
	return p.s.oauthConsentAnswerByGrant(grantID, id, decision, code)
}

const stageReviewSignInsDescription = "Show Chaz a form, in this app, for each pending Stage sign-in (a new app " +
	"asking to connect to the Stage). Only Chaz's own entry in that form can approve: he types the code shown on " +
	"the device that is signing in. This tool takes no answer and cannot approve anything by itself. It works " +
	"only in Chaz's own Claude or ChatGPT connector, when the app can show forms."

// registerStageSignInTools adds review_sign_ins. Called from registerStageTools.
func (m *MCPServer) registerStageSignInTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:         "review_sign_ins",
		Title:        "Review pending sign-ins",
		Description:  stageReviewSignInsDescription,
		Annotations:  &mcp.ToolAnnotations{Title: "Review pending sign-ins", ReadOnlyHint: false, DestructiveHint: stageBool(false), OpenWorldHint: stageBool(false)},
		InputSchema:  &jsonschema.Schema{Type: "object", Title: "review_sign_insArguments", Properties: map[string]*jsonschema.Schema{}},
		OutputSchema: stageTextOutputSchema("review_sign_ins"),
	}, m.stageReviewSignIns)
}

// stageSignInCodeMax bounds what reaches the code comparison.
const stageSignInCodeMax = 64

// stageSignInFormSchema is the form: a decision and, to approve, the code.
func stageSignInFormSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision": map[string]any{
				"type":      "string",
				"title":     "Decision",
				"enum":      []string{oauthConsentDecisionApprove, oauthConsentDecisionDeny},
				"enumNames": []string{"Approve", "Deny"},
			},
			"code": map[string]any{
				"type":        "string",
				"title":       "Code shown on the signing-in device",
				"description": "Needed to approve. A wrong code counts as a deny.",
			},
		},
		"required": []string{"decision"},
	}
}

func stageSignInMessage(si StageSignIn) string {
	name := si.ClientName
	if name == "" {
		name = "an unnamed client"
	}
	return fmt.Sprintf("Stage sign-in request from %s (%s; the name is the client's own claim). "+
		"It asks for: %s. To approve, type the code shown on the device that is signing in. "+
		"If you did not just start a sign-in, choose Deny.", name, si.ClientHost, strings.Join(si.Scope, ", "))
}

func (m *MCPServer) stageReviewSignIns(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	text := m.stageReviewSignInsText(ctx, req)
	res, out, _ := stageTextResult(text)
	res.StructuredContent = out
	return res, nil
}

func (m *MCPServer) stageReviewSignInsText(ctx context.Context, req *mcp.CallToolRequest) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	src := w.b.SignIns
	sess, onDoor := stageOAuthGrantFromContext(ctx)
	if src == nil || !onDoor || !src.MayAnswer(sess.GrantID) {
		return "Sign-ins can't be answered from this connector session. Approve on the consent page of a paired screen."
	}
	var ss *mcp.ServerSession
	if req != nil {
		ss = req.Session
	}
	if !stageSessionCanElicit(ss) {
		return "This app can't show approval forms. Approve on the consent page of a paired screen."
	}
	pending := src.Pending()
	if len(pending) == 0 {
		return "No sign-ins are waiting."
	}
	more := 0
	if len(pending) > stageSignInMaxPerCall {
		more = len(pending) - stageSignInMaxPerCall
		pending = pending[:stageSignInMaxPerCall]
	}
	var lines []string
	for _, si := range pending {
		lines = append(lines, fmt.Sprintf("- %s (%s): %s", si.ClientName, si.ClientHost, m.stageAskSignIn(ctx, ss, src, sess.GrantID, si)))
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("%d more waiting; call again to review them.", more))
	}
	return "Sign-ins reviewed:\n" + strings.Join(lines, "\n")
}

// stageSessionCanElicit reports whether the client declared form elicitation
// (or elicitation with no modes, which the SDK reads as form).
func stageSessionCanElicit(ss *mcp.ServerSession) bool {
	if ss == nil {
		return false
	}
	ip := ss.InitializeParams()
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return false
	}
	e := ip.Capabilities.Elicitation
	return e.Form != nil || e.URL == nil
}

// stageAskSignIn raises one form and applies the answer. The returned phrase
// never contains the code.
func (m *MCPServer) stageAskSignIn(ctx context.Context, ss *mcp.ServerSession, src StageSignInSource, grantID string, si StageSignIn) string {
	wait := stageSignInFormTimeout
	if !si.ExpiresAt.IsZero() {
		if left := time.Until(si.ExpiresAt); left < wait {
			wait = left
		}
	}
	if wait <= 0 {
		return "expired before it could be shown"
	}
	fctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	res, err := ss.Elicit(fctx, &mcp.ElicitParams{Mode: "form", Message: stageSignInMessage(si), RequestedSchema: stageSignInFormSchema()})
	if err != nil {
		if fctx.Err() != nil {
			return "no answer in time; still pending"
		}
		return "the form could not be shown or its answer didn't fit the form; still pending"
	}
	switch res.Action {
	case "accept":
	case "decline":
		out, aerr := src.Answer(grantID, si.ID, oauthConsentDecisionDeny, "")
		return stageSignInOutcome(out, aerr)
	default: // cancel, or anything else: nothing decided
		return "dismissed; still pending"
	}
	decision, _ := res.Content["decision"].(string)
	code, _ := res.Content["code"].(string)
	if len(code) > stageSignInCodeMax {
		// No schema limit (the SDK would turn an over-long answer into an
		// error, so "still pending"); clip it here and let it fail as a
		// mismatch, which denies, like any other wrong code.
		code = code[:stageSignInCodeMax]
	}
	if decision != oauthConsentDecisionApprove && decision != oauthConsentDecisionDeny {
		return "no decision chosen; still pending"
	}
	out, aerr := src.Answer(grantID, si.ID, decision, code)
	return stageSignInOutcome(out, aerr)
}

func stageSignInOutcome(out string, err error) string {
	if err != nil {
		return "not applied: " + err.Error()
	}
	switch out {
	case OAuthSignInApproved:
		return "approved"
	case OAuthSignInDenied:
		return "denied"
	case OAuthSignInCodeMismatch:
		return "denied (the code did not match)"
	}
	return out
}
