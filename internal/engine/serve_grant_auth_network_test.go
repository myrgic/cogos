package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The network-observation routes return the LAN's device and client
// inventory, so they must not ride the blanket GET exemption and must demand
// the network:read scope on every method.
func TestNetworkRoutesGatedWithNetworkReadScope(t *testing.T) {
	for _, path := range []string{"/v1/unifi", "/v1/unifi/devices", "/v1/unifi/clients"} {
		for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			r := httptest.NewRequest(m, path, nil)
			if isGrantExemptRequest(r) {
				t.Errorf("%s %s is grant-exempt; want gated", m, path)
			}
			if got := requiredScopeForRequest(r); got != ScopeNetworkRead {
				t.Errorf("%s %s scope = %q, want %q", m, path, got, ScopeNetworkRead)
			}
		}
	}
	// A neighbouring prefix is not swept in.
	if isNetworkRoutePath("/v1/unifiedx") {
		t.Error("/v1/unifiedx matched the network route family")
	}
}

func TestRequestGrantHasScopeFailsClosedWithoutGrant(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v1/unifi/devices", nil)
	if RequestGrantHasScope(r, ScopeNetworkRead) {
		t.Fatal("no verified grant in context, but scope check passed")
	}
	withRead := r.WithContext(contextWithGrant(r.Context(), &IdentityGrant{Scope: []string{ScopeNetworkRead}}))
	if !RequestGrantHasScope(withRead, ScopeNetworkRead) {
		t.Fatal("network:read grant rejected")
	}
	withWrite := r.WithContext(contextWithGrant(r.Context(), &IdentityGrant{Scope: []string{ScopeWrite}}))
	if RequestGrantHasScope(withWrite, ScopeNetworkRead) {
		t.Fatal("write-only grant accepted for network:read")
	}
}
