package http

import (
	"mime"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/chaitin/panda-wiki/config"
)

const staticFilePrefix = "/static-file/"

// RegisterStaticFileRoutes proxies or redirects /static-file/* to configured object storage.
func RegisterStaticFileRoutes(e *echo.Echo, cfg *config.Config) {
	target, err := cfg.S3.StaticFileProxyTarget()
	if err != nil || target == nil {
		return
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = target.Host
			if strings.HasPrefix(r.Out.URL.Path, staticFilePrefix) {
				r.Out.URL.Path = strings.TrimPrefix(r.Out.URL.Path, staticFilePrefix)
				if r.Out.URL.Path == "" {
					r.Out.URL.Path = "/"
				} else if r.Out.URL.Path[0] != '/' {
					r.Out.URL.Path = "/" + r.Out.URL.Path
				}
			}
			r.SetXForwarded()
		},
	}
	if target.Scheme == "https" {
		proxy.Transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request != nil {
			applyStaticFileSecurityHeaders(resp.Request.URL.Path, resp.Header)
		}
		return nil
	}

	handler := echo.WrapHandler(proxy)
	e.GET("/static-file/*", handler)
	e.HEAD("/static-file/*", handler)
}

func applyStaticFileSecurityHeaders(requestPath string, headers http.Header) {
	rawCT := headers.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(rawCT)
	if err != nil {
		mediaType = strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0])
	}

	base := path.Base(requestPath)
	isPDFPath := len(base) > len(".pdf") && strings.EqualFold(path.Ext(base), ".pdf")
	isPDFMime := strings.EqualFold(mediaType, "application/pdf")

	headers.Set("X-Content-Type-Options", "nosniff")
	if isPDFPath && isPDFMime {
		headers.Set("Content-Disposition", "inline")
		headers.Del("Content-Security-Policy")
		return
	}
	headers.Set("Content-Disposition", "attachment")
	headers.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}
