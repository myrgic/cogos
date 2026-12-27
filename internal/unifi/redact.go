package unifi

import "strings"

// Redacted is the placeholder for any value under a sensitive key.
const Redacted = "[redacted]"

// sensitiveKeyParts marks a JSON key as secret-bearing when its lowercased,
// punctuation-free form contains any of these.
var sensitiveKeyParts = []string{
	"passphrase", "password", "passwd", "secret", "psk", "presharedkey",
	"privatekey", "apikey", "token", "credential", "radiussecret",
}

// sensitiveExact are keys that are secret-bearing only as a whole word.
var sensitiveExact = map[string]bool{"key": true, "x_passphrase": true}

func isSensitiveKey(k string) bool {
	lk := strings.ToLower(k)
	if sensitiveExact[lk] {
		return true
	}
	flat := strings.NewReplacer("_", "", "-", "", ".", "").Replace(lk)
	for _, p := range sensitiveKeyParts {
		if strings.Contains(flat, p) {
			return true
		}
	}
	return false
}

// Redact walks decoded JSON and replaces every value under a sensitive key.
// It returns a new structure; the input is not modified.
func Redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSensitiveKey(k) && val != nil {
				out[k] = Redacted
				continue
			}
			out[k] = Redact(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = Redact(val)
		}
		return out
	default:
		return v
	}
}
