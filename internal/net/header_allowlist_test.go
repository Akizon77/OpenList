package net

import (
	"net/http"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
)

func TestProcessHeaderWithAllowlist(t *testing.T) {
	previousIgnore := conf.SlicesMap[conf.ProxyIgnoreHeaders]
	conf.SlicesMap[conf.ProxyIgnoreHeaders] = nil
	t.Cleanup(func() { conf.SlicesMap[conf.ProxyIgnoreHeaders] = previousIgnore })

	origin := http.Header{
		"Origin":     {"https://browser.test"},
		"Range":      {"bytes=10-20"},
		"If-Range":   {`"etag"`},
		"Accept":     {"video/mp4"},
		"User-Agent": {"Browser"},
	}
	override := http.Header{"User-Agent": {"Mahiro Client/0.0.1"}}

	filtered := ProcessHeaderWithAllowlist(origin, override, []string{"Range", "If-Range", "Origin"})
	if filtered.Get("Accept") != "" || filtered.Get("Origin") != "" {
		t.Fatalf("unlisted or unsafe headers leaked: %#v", filtered)
	}
	if filtered.Get("Range") != "bytes=10-20" || filtered.Get("If-Range") != `"etag"` ||
		filtered.Get("User-Agent") != "Mahiro Client/0.0.1" {
		t.Fatalf("expected headers missing: %#v", filtered)
	}

	if got := ProcessHeaderWithAllowlist(origin, override, nil).Get("Accept"); got != "video/mp4" {
		t.Fatalf("nil allowlist dropped Accept: got %q", got)
	}
	if got := ProcessHeaderWithAllowlist(origin, override, []string{}).Get("Range"); got != "" {
		t.Fatalf("empty allowlist forwarded Range: got %q", got)
	}
	if origin.Get("User-Agent") != "Browser" {
		t.Fatal("origin headers were mutated")
	}
}
