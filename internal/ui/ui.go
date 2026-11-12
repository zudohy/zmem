// Package ui serves the read-only Memory Inspector and proxies its API calls to
// the local daemon. The browser never receives the bearer token; the UI server
// adds it to upstream requests.
package ui

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

//go:embed assets/*
var embeddedAssets embed.FS

// NewServer returns the UI handler. baseURL is the daemon base URL, for example
// http://127.0.0.1:7717, and token is the operator bearer token used by the
// server-side proxy.
func NewServer(baseURL, token string) (http.Handler, error) {
	target, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || target.Scheme == "" || target.Host == "" {
		return nil, fmt.Errorf("ui: invalid daemon base URL %q", baseURL)
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("ui: operator token is empty")
	}

	assets, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		return nil, fmt.Errorf("ui: open embedded assets: %w", err)
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		path := strings.TrimPrefix(req.URL.Path, "/api")
		if path == "" || path == "/" {
			path = "/"
		}
		req.URL.Path = "/v1" + path
		req.Host = target.Host
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, "memory daemon unavailable", http.StatusBadGateway)
	}

	mux := http.NewServeMux()
	mux.Handle("/api/", proxy)
	mux.Handle("/", http.FileServer(http.FS(assets)))
	return securityHeaders(mux), nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
