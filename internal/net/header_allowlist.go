package net

import (
	"net/http"
	"slices"
)

// ProcessHeaderWithAllowlist restricts forwarded client headers to allowlist
// before applying ProcessHeader. A nil allowlist preserves default forwarding.
func ProcessHeaderWithAllowlist(origin, override http.Header, allowlist []string) http.Header {
	if allowlist == nil {
		return ProcessHeader(origin, override)
	}
	filtered := make(http.Header, len(allowlist))
	for key, val := range origin {
		if slices.Contains(allowlist, http.CanonicalHeaderKey(key)) {
			filtered[key] = val
		}
	}
	return ProcessHeader(filtered, override)
}
