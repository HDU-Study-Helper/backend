package adminui

import (
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"
)

//go:embed all:dist
var distFiles embed.FS

const spaCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; font-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// SPA serves the embedded React + shadcn/ui admin console under /admin.
func SPA() http.Handler {
	sub, err := fs.Sub(distFiles, "dist")
	if err != nil {
		panic("adminui: embedded dist directory missing: " + err.Error())
	}
	indexHTML, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic("adminui: embedded dist/index.html missing: " + err.Error())
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		rel := strings.TrimPrefix(r.URL.Path, "/admin")
		rel = strings.TrimPrefix(rel, "/")
		rel = path.Clean("/" + rel)
		rel = strings.TrimPrefix(rel, "/")

		if strings.HasPrefix(rel, "assets/") {
			data, readErr := fs.ReadFile(sub, rel)
			if readErr != nil {
				http.NotFound(w, r)
				return
			}
			ct := mime.TypeByExtension(filepath.Ext(rel))
			if ct == "" && strings.EqualFold(filepath.Ext(rel), ".woff2") {
				ct = "font/woff2"
			}
			if ct == "" {
				ct = http.DetectContentType(data)
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if r.Method != http.MethodHead {
				_, _ = w.Write(data)
			}
			return
		}

		// Known SPA routes fall back to index.html; unknown deep paths return 404.
		switch rel {
		case "", "academic", "agents", "tasks", "chat", "users":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", spaCSP)
			if r.Method != http.MethodHead {
				_, _ = w.Write(indexHTML)
			}
		default:
			http.NotFound(w, r)
		}
	})
}
