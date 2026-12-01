package adminui

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestSPAHandler(t *testing.T) {
	h := SPA()

	var htmlBody string
	for _, p := range []string{"/admin", "/admin/", "/admin/academic", "/admin/agents", "/admin/tasks", "/admin/chat", "/admin/users"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("GET %s content-type = %q", p, ct)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "connect-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("GET %s unexpected CSP: %q", p, csp)
		}
		htmlBody = rec.Body.String()
	}

	re := regexp.MustCompile(`(/admin/assets/[^"']+\.(?:js|css))`)
	matches := re.FindAllStringSubmatch(htmlBody, -1)
	if len(matches) == 0 {
		t.Fatalf("expected hashed assets in index.html, got: %s", htmlBody)
	}
	for _, m := range matches {
		assetPath := m[1]
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, assetPath, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len %d)", assetPath, rec.Code, rec.Body.Len())
		}
	}

	for _, bad := range []string{"/admin/legacy", "/admin/does-not-exist"} {
		rec404 := httptest.NewRecorder()
		h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec404.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", bad, rec404.Code)
		}
	}
}
