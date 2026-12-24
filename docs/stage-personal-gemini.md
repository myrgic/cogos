# Personal Gemini connector for native Stage

This is an opt-in OAuth client, not dynamic client registration. Leave
`oauth.personal_gemini` unset unless enrolling a specific personal Gemini
connector. In the kernel's private configuration, pin the exact URL pair
observed in that connector's sign-in request after verifying it belongs to
the intended connector:

```yaml
oauth:
  # Keep the existing issuer, resource and consent settings.
  personal_gemini:
    client_id: "https://accountlinking.google.com/clientidmetadata/user_bound_provider/user_bound_custom-mcp-SYNTHETIC"
    redirect_uri: "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-SYNTHETIC"
```

The two URLs must use the same identifier, and cannot have extra path
segments, query strings or fragments. Do not add Google hosts or redirects
to the generic allowlists. The normal guarded CIMD fetch still verifies the
Google document's exact client ID, public-client token authentication support,
and callback. Only the pinned pair permits a longer state (up to 4096 bytes).
The existing resource, S256 PKCE, owner approval, and token checks still apply.

Verify the metadata document and complete an owner-approved sign-in before
calling the integration operational. The resulting grant acts under the
existing owner, carries the Cog Gemini delegate, and can call Stage MCP tools,
not operator tools or the sign-in approval form. Revoke that specific grant
without revoking the owner's other connectors. Removing the pinned config
also removes Gemini's Stage access, but is not a substitute for revoking a grant.

Do not put actual user-bound URLs or OAuth request values in public issues,
logs, or source. The values above are synthetic.
