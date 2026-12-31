package danmaku

import "net/http"

const (
	browserUserAgent       = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	browserAcceptJSON      = "application/json, text/plain, */*"
	browserAcceptXML       = "application/xml, text/xml, */*;q=0.8"
	browserAcceptLanguage  = "zh-CN,zh;q=0.9,en;q=0.8"
	browserSecChUA         = `"Chromium";v="136", "Google Chrome";v="136", "Not.A/Brand";v="99"`
	browserSecChUAMobile   = "?0"
	browserSecChUAPlatform = `"Windows"`
)

type browserHeaderOptions struct {
	Accept      string
	Referer     string
	Origin      string
	Cookie      string
	FetchSite   string
	ContentType string
}

// applyBrowserHeaders populates standard desktop Chrome request headers on req.
// Accept-Encoding is intentionally omitted so Go's http.Transport manages gzip
// negotiation and transparent decompression safely.
func applyBrowserHeaders(req *http.Request, opts browserHeaderOptions) {
	accept := opts.Accept
	if accept == "" {
		accept = browserAcceptJSON
	}
	fetchSite := opts.FetchSite
	if fetchSite == "" {
		fetchSite = "cross-site"
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Language", browserAcceptLanguage)
	req.Header.Set("Sec-Ch-Ua", browserSecChUA)
	req.Header.Set("Sec-Ch-Ua-Mobile", browserSecChUAMobile)
	req.Header.Set("Sec-Ch-Ua-Platform", browserSecChUAPlatform)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", fetchSite)
	if opts.Referer != "" {
		req.Header.Set("Referer", opts.Referer)
	}
	if opts.Origin != "" {
		req.Header.Set("Origin", opts.Origin)
	}
	if opts.Cookie != "" {
		req.Header.Set("Cookie", opts.Cookie)
	}
	if opts.ContentType != "" {
		req.Header.Set("Content-Type", opts.ContentType)
	}
}
