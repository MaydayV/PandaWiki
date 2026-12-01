package http

import (
	"net/http"
	"testing"
)

func TestApplyStaticFileSecurityHeaders(t *testing.T) {
	tests := []struct {
		name            string
		requestPath     string
		contentType     string
		initialHeaders  map[string]string
		wantDisposition string
		wantCSP         string
	}{
		{
			name:        "valid pdf path with application/pdf mime allows inline and deletes csp",
			requestPath: "/static-file/kb1/doc.pdf",
			contentType: "application/pdf",
			initialHeaders: map[string]string{
				"Content-Security-Policy": "default-src 'self'",
				"Content-Disposition":     "attachment",
			},
			wantDisposition: "inline",
			wantCSP:         "",
		},
		{
			name:            "valid uppercase pdf path with parameterized mime allows inline",
			requestPath:     "/static-file/kb1/REPORT.PDF",
			contentType:     "Application/PDF; charset=binary",
			wantDisposition: "inline",
			wantCSP:         "",
		},
		{
			name:            "pdf extension with html mime forces attachment and sandbox csp",
			requestPath:     "/static-file/kb1/xss.pdf",
			contentType:     "text/html; charset=utf-8",
			wantDisposition: "attachment",
			wantCSP:         "sandbox; default-src 'none'",
		},
		{
			name:            "dotfile .pdf without basename forces attachment and sandbox csp",
			requestPath:     "/static-file/kb1/.pdf",
			contentType:     "application/pdf",
			wantDisposition: "attachment",
			wantCSP:         "sandbox; default-src 'none'",
		},
		{
			name:            "html file forces attachment and sandbox csp",
			requestPath:     "/static-file/kb1/page.html",
			contentType:     "text/html",
			wantDisposition: "attachment",
			wantCSP:         "sandbox; default-src 'none'",
		},
		{
			name:        "png image forces attachment and overrides upstream dangerous headers",
			requestPath: "/static-file/kb1/pic.png",
			contentType: "image/png",
			initialHeaders: map[string]string{
				"Content-Disposition":     "inline",
				"X-Content-Type-Options":  "invalid",
				"Content-Security-Policy": "default-src *",
			},
			wantDisposition: "attachment",
			wantCSP:         "sandbox; default-src 'none'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			for k, v := range tc.initialHeaders {
				headers.Set(k, v)
			}
			headers.Set("Content-Type", tc.contentType)

			applyStaticFileSecurityHeaders(tc.requestPath, headers)

			if got := headers.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := headers.Get("Content-Disposition"); got != tc.wantDisposition {
				t.Fatalf("Content-Disposition = %q, want %q", got, tc.wantDisposition)
			}
			if got := headers.Get("Content-Security-Policy"); got != tc.wantCSP {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, tc.wantCSP)
			}
		})
	}
}
