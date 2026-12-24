package approval

import (
	"context"
	"encoding/json"

	"github.com/myrgic/cogos/internal/acprpc"
)

// MethodRequestPermission is the ACP agent-to-client method a Broker answers.
const MethodRequestPermission = "session/request_permission"

// ACPHandler is the client side of an acprpc.Conn to an ACP agent: it parks
// every session/request_permission in Broker until the owner answers it with a
// typed Response (or it expires, or the connection's context ends), and
// passes everything else to Next. The value it returns is an
// acp.RequestPermissionResponse: Selected{OptionId} on acceptance, Cancelled
// otherwise.
type ACPHandler struct {
	Broker *Broker
	// Ctx bounds every parked request (nil: context.Background()). Cancel it
	// when the session or process goes away.
	Ctx context.Context
	// Next receives every other request and every notification. Nil answers
	// other requests method-not-found and drops notifications.
	Next acprpc.Handler
}

var _ acprpc.Handler = (*ACPHandler)(nil)

// HandleRequest implements acprpc.Handler.
func (h *ACPHandler) HandleRequest(method string, params json.RawMessage) (any, error) {
	if method != MethodRequestPermission {
		if h.Next != nil {
			return h.Next.HandleRequest(method, params)
		}
		return nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: "client does not support " + method}
	}
	ctx := h.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return h.Broker.RequestPermission(ctx, params), nil
}

// HandleNotification implements acprpc.Handler.
func (h *ACPHandler) HandleNotification(method string, params json.RawMessage) {
	if h.Next != nil {
		h.Next.HandleNotification(method, params)
	}
}
