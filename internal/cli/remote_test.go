package cli

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"memory-core/internal/daemon"
)

func TestRuntimeBaseURL(t *testing.T) {
	cases := []struct {
		name string
		cfg  daemon.RuntimeConfig
		want string
	}{
		{
			name: "addr only keeps http",
			cfg:  daemon.RuntimeConfig{Addr: "127.0.0.1:7717"},
			want: "http://127.0.0.1:7717",
		},
		{
			name: "url wins over addr",
			cfg: daemon.RuntimeConfig{
				Addr: "127.0.0.1:7717",
				URL:  "https://memory.example:7717/",
			},
			want: "https://memory.example:7717",
		},
		{
			name: "empty runtime uses default",
			cfg:  daemon.RuntimeConfig{},
			want: "http://" + daemon.DefaultAddr,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeBaseURL(tc.cfg); got != tc.want {
				t.Fatalf("runtimeBaseURL = %q, want %q", got, tc.want)
			}
		})
	}

	if backend := newHTTPBackend("https://memory.example:7717/", "token"); backend.baseURL != "https://memory.example:7717" {
		t.Fatalf("newHTTPBackend base URL = %q", backend.baseURL)
	}
	if backend := newHTTPBackend("127.0.0.1:7717", "token"); backend.baseURL != "http://127.0.0.1:7717" {
		t.Fatalf("newHTTPBackend addr base URL = %q", backend.baseURL)
	}
}

func TestTLSHealthProbe(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	t.Cleanup(server.Close)

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		},
	}

	if !healthyWithClient(client, server.URL) {
		t.Fatal("healthyWithClient rejected a valid https health response")
	}
	if !strings.HasPrefix(server.URL, "https://") {
		t.Fatalf("test server URL = %q, want https", server.URL)
	}

	down := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"down"}`)
	}))
	t.Cleanup(down.Close)
	downRoots := x509.NewCertPool()
	downRoots.AddCert(down.Certificate())
	downClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: downRoots, MinVersion: tls.VersionTLS12},
		},
	}
	if healthyWithClient(downClient, down.URL) {
		t.Fatal("healthyWithClient accepted a non-ok health document")
	}
}
