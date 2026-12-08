package gateway

import "strings"

// Route is where one call goes: a provider format, an endpoint, a model, and the
// features that route carries.
type Route struct {
	Name     string            // provider name, for receipts
	Provider Format            // wire format the provider speaks
	BaseURL  string            // e.g. https://api.anthropic.com or https://api.openai.com/v1
	Model    string            // upstream model id
	Headers  map[string]string // auth and extra headers, set by the caller (kernel provider)
	Pinned   bool              // only the provider's own format; degrades become rejects
	Features map[string]Action // overrides of the provider kind's defaults
	// Endpoint overrides the path appended to BaseURL.
	Endpoint string
}

// URL is the endpoint for this route's format.
func (r Route) URL() string {
	base := strings.TrimRight(r.BaseURL, "/")
	if r.Endpoint != "" {
		return base + r.Endpoint
	}
	switch r.Provider {
	case FormatAnthropic:
		if strings.HasSuffix(base, "/v1") {
			return base + "/messages"
		}
		return base + "/v1/messages"
	case FormatResponses:
		return base + "/responses"
	default:
		return base + "/chat/completions"
	}
}
