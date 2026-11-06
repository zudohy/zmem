package daemon

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	remoteNamespace     = "ns-remote"
	remoteAgentA        = "remote-agent-a"
	remoteAgentB        = "remote-agent-b"
	remoteAgentExpired  = "remote-agent-expired"
	remoteAgentRevoked  = "remote-agent-revoked"
	remoteAgentDisabled = "remote-agent-disabled"

	remoteTokenA        = "remote-token-a-4f1c2b7d"
	remoteTokenB        = "remote-token-b-9a8e6c30"
	remoteTokenExpired  = "remote-token-expired-5d4c3b2a"
	remoteTokenRevoked  = "remote-token-revoked-1a2b3c4d"
	remoteTokenRotated  = "remote-token-rotated-8e7f6a5b"
	remoteTokenDisabled = "remote-token-disabled-8e7f6a5b"
)

// TestRemoteContract proves the same daemon handlers are reachable over an
// actual TLS listener with token-derived identity: a real handshake, 401
// without a usable token, 200 for a valid token, expiry and revocation
// rejection, actor spoof rejection, cross-agent denial, bind validation, and
// identical JSON from the local and remote transports.
func TestRemoteContract(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	st := seedRemoteStore(t, now)
	certFile, keyFile, roots := remoteCertificate(t)

	server, err := New(st, Config{
		Addr:        "127.0.0.1:0",
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
	})
	if err != nil {
		t.Fatalf("New with TLS: %v", err)
	}
	server.now = func() time.Time { return now }
	if server.TLSConfig() == nil {
		t.Fatal("TLSConfig() is nil for a TLS-enabled server")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case err := <-serveErr:
			if err != nil && !isServerClosed(err) {
				t.Errorf("TLS serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("TLS server did not stop after listener close")
		}
	})

	tlsClient := &restClient{
		t:    t,
		base: "https://" + listener.Addr().String(),
		http: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			},
		},
	}

	t.Run("tls handshake", func(t *testing.T) {
		response, err := tlsClient.http.Get(tlsClient.base + "/health")
		if err != nil {
			t.Fatalf("GET /health over TLS: %v", err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET /health status = %d, want 200", response.StatusCode)
		}
		if response.TLS == nil || !response.TLS.HandshakeComplete {
			t.Fatalf("response did not complete a TLS handshake: %#v", response.TLS)
		}
		if response.TLS.Version < tls.VersionTLS12 {
			t.Fatalf("TLS version = %x, want >= TLS 1.2", response.TLS.Version)
		}
	})

	t.Run("authentication required", func(t *testing.T) {
		for name, token := range map[string]string{
			"missing":  "",
			"unknown":  "not-a-real-token",
			"expired":  remoteTokenExpired,
			"disabled": remoteTokenDisabled,
		} {
			t.Run(name, func(t *testing.T) {
				status, headers, body := tlsClient.do(http.MethodGet, "/v1/atoms", requestOptions{token: token})
				requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")
				if headers.Get("WWW-Authenticate") == "" {
					t.Fatal("401 response is missing WWW-Authenticate")
				}
			})
		}
	})

	t.Run("valid token reads its own atoms", func(t *testing.T) {
		status, _, body := tlsClient.do(http.MethodGet, "/v1/atoms?limit=20", requestOptions{token: remoteTokenA})
		if status != http.StatusOK {
			t.Fatalf("GET /v1/atoms status = %d, want 200 (body %s)", status, body)
		}
		ids := atomIDs(decodeBody[atomsEnvelope](t, body).Atoms)
		if !ids["remote-atom-a"] || ids["remote-atom-b"] {
			t.Fatalf("agent A atom list = %v, want its atom and no private B atom", ids)
		}
	})

	t.Run("actor spoof is rejected", func(t *testing.T) {
		for name, tc := range map[string]struct {
			method string
			path   string
			opts   requestOptions
		}{
			"body": {
				method: http.MethodPost,
				path:   "/v1/atoms",
				opts: requestOptions{token: remoteTokenA, jsonBody: map[string]any{
					"content":         "Spoofed body actor write attempt.",
					"idempotency_key": "remote-spoof-body",
					"actor":           remoteAgentB,
				}},
			},
			"query": {
				method: http.MethodGet,
				path:   "/v1/atoms?actor=" + remoteAgentB,
				opts:   requestOptions{token: remoteTokenA},
			},
			"header": {
				method: http.MethodGet,
				path:   "/v1/atoms",
				opts: requestOptions{token: remoteTokenA, headers: map[string]string{
					"X-Agent-ID": remoteAgentB,
				}},
			},
		} {
			t.Run(name, func(t *testing.T) {
				status, headers, body := tlsClient.do(tc.method, tc.path, tc.opts)
				requireAPIError(t, status, headers, body, http.StatusForbidden, "actor_mismatch")
			})
		}
	})

	t.Run("spoofed write did not persist", func(t *testing.T) {
		status, _, body := tlsClient.do(http.MethodPost, "/v1/atoms", requestOptions{
			token: remoteTokenA,
			jsonBody: map[string]any{
				"content":         "Legitimate write after the spoof.",
				"idempotency_key": "remote-spoof-body",
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("legitimate write after spoof status = %d, want 201 (body %s)", status, body)
		}
	})

	t.Run("agent A cannot read or write agent B's private atom", func(t *testing.T) {
		status, headers, body := tlsClient.do(http.MethodGet, "/v1/atoms/remote-atom-b", requestOptions{token: remoteTokenA})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, headers, body = tlsClient.do(http.MethodPatch, "/v1/atoms/remote-atom-b", requestOptions{
			token: remoteTokenA, jsonBody: map[string]any{"status": "deleted"},
		})
		requireAPIError(t, status, headers, body, http.StatusForbidden, "forbidden")

		status, _, body = tlsClient.do(http.MethodGet, "/v1/atoms/remote-atom-b", requestOptions{token: remoteTokenB})
		if status != http.StatusOK || decodeBody[atomEnvelope](t, body).Atom.Status != "active" {
			t.Fatalf("B atom after denied write: status=%d body=%s", status, body)
		}
	})

	t.Run("revoked token is rejected", func(t *testing.T) {
		agent, err := st.GetAgent(context.Background(), remoteAgentRevoked)
		if err != nil {
			t.Fatalf("get revoked agent: %v", err)
		}
		agent.TokenHash = tokenHash(remoteTokenRotated)
		if _, err := st.UpdateAgent(context.Background(), agent); err != nil {
			t.Fatalf("rotate revoked agent token: %v", err)
		}

		status, headers, body := tlsClient.do(http.MethodGet, "/v1/atoms", requestOptions{token: remoteTokenRevoked})
		requireAPIError(t, status, headers, body, http.StatusUnauthorized, "unauthorized")

		status, _, body = tlsClient.do(http.MethodGet, "/v1/atoms", requestOptions{token: remoteTokenRotated})
		if status != http.StatusOK {
			t.Fatalf("rotated token status = %d, want 200 (body %s)", status, body)
		}
	})

	t.Run("local and remote handlers return the same JSON", func(t *testing.T) {
		local := httptest.NewServer(server.Handler())
		t.Cleanup(local.Close)
		localClient := &restClient{t: t, base: local.URL, http: &http.Client{Timeout: 15 * time.Second}}

		for name, path := range map[string]string{
			"doctor": "/v1/doctor",
			"atom":   "/v1/atoms/remote-atom-a",
		} {
			t.Run(name, func(t *testing.T) {
				localStatus, _, localBody := localClient.do(http.MethodGet, path, requestOptions{token: remoteTokenA})
				remoteStatus, _, remoteBody := tlsClient.do(http.MethodGet, path, requestOptions{token: remoteTokenA})
				if localStatus != http.StatusOK || remoteStatus != http.StatusOK {
					t.Fatalf("status local=%d remote=%d, want 200/200", localStatus, remoteStatus)
				}
				var localJSON, remoteJSON any
				if err := json.Unmarshal(localBody, &localJSON); err != nil {
					t.Fatalf("decode local body: %v", err)
				}
				if err := json.Unmarshal(remoteBody, &remoteJSON); err != nil {
					t.Fatalf("decode remote body: %v", err)
				}
				if !reflect.DeepEqual(localJSON, remoteJSON) {
					t.Fatalf("local and remote JSON differ:\nlocal:  %s\nremote: %s", localBody, remoteBody)
				}
			})
		}
	})

	t.Run("bind validation", func(t *testing.T) {
		cases := []struct {
			addr string
			tls  bool
			ok   bool
		}{
			{DefaultAddr, false, true},
			{"127.0.0.1:7717", true, true},
			{"[::1]:7717", false, true},
			{"localhost:7717", false, true},
			{"0.0.0.0:7717", false, false},
			{"192.168.1.10:7717", false, false},
			{"example.com:7717", false, false},
			{"0.0.0.0:7717", true, true},
			{"192.168.1.10:7717", true, true},
			{":7717", true, false},
			{"127.0.0.1", true, false},
		}
		for _, tc := range cases {
			err := validateListenAddr(tc.addr, tc.tls)
			if tc.ok && err != nil {
				t.Errorf("validateListenAddr(%q, tls=%t) = %v, want nil", tc.addr, tc.tls, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("validateListenAddr(%q, tls=%t) = nil, want error", tc.addr, tc.tls)
			}
		}
		if _, err := New(st, Config{Addr: "0.0.0.0:7717"}); err == nil {
			t.Fatal("New accepted a non-loopback address without TLS")
		}
	})

	t.Run("runtime url keeps addr compatibility", func(t *testing.T) {
		if got := (RuntimeConfig{Addr: "127.0.0.1:7717"}).BaseURL(); got != "http://127.0.0.1:7717" {
			t.Fatalf("addr-only BaseURL = %q", got)
		}
		if got := (RuntimeConfig{
			Addr: "127.0.0.1:7717",
			URL:  "https://memory.example:7717",
		}).BaseURL(); got != "https://memory.example:7717" {
			t.Fatalf("url BaseURL = %q", got)
		}
		if got := (RuntimeConfig{
			Addr:        "0.0.0.0:7717",
			TLSCertFile: "server.crt",
			TLSKeyFile:  "server.key",
		}).BaseURL(); got != "https://0.0.0.0:7717" {
			t.Fatalf("TLS-inferred BaseURL = %q", got)
		}
		if got := (RuntimeConfig{
			Addr: "127.0.0.1:7717",
			URL:  "not-an-absolute-url",
		}).BaseURL(); got != "http://127.0.0.1:7717" {
			t.Fatalf("invalid url BaseURL = %q", got)
		}
	})
}

func isServerClosed(err error) bool {
	return errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed)
}

func seedRemoteStore(t *testing.T, now time.Time) *store.Store {
	t.Helper()
	st := openRESTStore(t)
	ctx := context.Background()
	if _, err := st.CreateNamespace(ctx, domain.Namespace{
		ID:        remoteNamespace,
		Name:      "remote namespace",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create remote namespace: %v", err)
	}
	expired := now.Add(-time.Hour)
	for _, agent := range []struct {
		id       string
		token    string
		expires  *time.Time
		disabled bool
	}{
		{remoteAgentA, remoteTokenA, nil, false},
		{remoteAgentB, remoteTokenB, nil, false},
		{remoteAgentExpired, remoteTokenExpired, &expired, false},
		{remoteAgentRevoked, remoteTokenRevoked, nil, false},
		{remoteAgentDisabled, remoteTokenDisabled, nil, true},
	} {
		if _, err := st.CreateAgent(ctx, domain.Agent{
			ID:             agent.id,
			NamespaceID:    remoteNamespace,
			Name:           agent.id,
			TokenHash:      tokenHash(agent.token),
			TokenExpiresAt: agent.expires,
			Disabled:       agent.disabled,
			CreatedAt:      now,
		}); err != nil {
			t.Fatalf("create agent %s: %v", agent.id, err)
		}
	}
	insertRESTAtom(t, st, "remote-atom-a", remoteNamespace, remoteAgentA,
		"Alice keeps the cobalt lantern in the remote observatory.")
	insertRESTAtom(t, st, "remote-atom-b", remoteNamespace, remoteAgentB,
		"Bob keeps the crimson telescope in the remote archive.")
	return st
}

func remoteCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "memory-core remote contract"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses: []net.IP{
			net.ParseIP("127.0.0.1"),
			net.ParseIP("::1"),
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("append test certificate to pool")
	}
	return certFile, keyFile, roots
}
