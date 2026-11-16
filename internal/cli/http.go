package cli

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// httpBackend talks to a healthy local daemon. The bearer token is attached to
// every request and is never placed in a URL or an error message.
type httpBackend struct {
	baseURL string
	token   string
	client  *http.Client
}

// newHTTPBackend builds a client for a full base URL or a historical
// host:port address. TLS verification remains enabled; a private CA must be
// installed in the operating-system trust store.
func newHTTPBackend(baseURL, token string) *httpBackend {
	return &httpBackend{
		baseURL: normalizeBaseURL(baseURL),
		token:   token,
		client:  newHTTPClient(15 * time.Second),
	}
}

// normalizeBaseURL accepts an absolute http(s) URL or a host:port address and
// returns an absolute URL without a trailing slash.
func normalizeBaseURL(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	if value == "" {
		return ""
	}
	lowered := strings.ToLower(value)
	if strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://") {
		return value
	}
	return "http://" + value
}

// newHTTPClient returns a client with the standard root pool and TLS 1.2 as
// the floor. Verification is never disabled.
func newHTTPClient(timeout time.Duration) *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Timeout: timeout}
	}
	cloned := transport.Clone()
	cloned.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{Timeout: timeout, Transport: cloned}
}

// doJSON sends an optional JSON body and decodes an optional JSON response.
func (h *httpBackend) doJSON(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return failf("request_failed", "request could not be encoded")
		}
		body = bytes.NewReader(encoded)
	}
	return h.do(method, path, "application/json", body, out)
}

// doWithBody sends an already-encoded body (used for .mem uploads).
func (h *httpBackend) doWithBody(method, path, contentType string, body io.Reader, out any) error {
	return h.do(method, path, contentType, body, out)
}

// do performs one authenticated request and maps daemon errors to the CLI's
// structured error shape.
func (h *httpBackend) do(method, path, contentType string, body io.Reader, out any) error {
	request, err := http.NewRequest(method, h.baseURL+path, body)
	if err != nil {
		return failf("request_failed", "request could not be created")
	}
	request.Header.Set("Authorization", "Bearer "+h.token)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}

	response, err := h.client.Do(request)
	if err != nil {
		return failf("daemon_unreachable", "daemon is not reachable; retry or start it with zmem daemon start")
	}
	defer func() { _ = response.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return failf("daemon_error", "daemon response could not be read")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return daemonError(data, response.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return failf("daemon_error", "daemon response was not valid JSON")
	}
	return nil
}

// doStream performs one authenticated request and returns the raw response body
// for a binary download such as POST /v1/export.
func (h *httpBackend) doStream(method, path string) (io.ReadCloser, error) {
	request, err := http.NewRequest(method, h.baseURL+path, nil)
	if err != nil {
		return nil, failf("request_failed", "request could not be created")
	}
	request.Header.Set("Authorization", "Bearer "+h.token)

	response, err := h.client.Do(request)
	if err != nil {
		return nil, failf("daemon_unreachable", "daemon is not reachable; retry or start it with zmem daemon start")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer func() { _ = response.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, daemonError(data, response.StatusCode)
	}
	return response.Body, nil
}

// daemonError converts the daemon's structured JSON error into a CLI error
// without copying any internal detail.
func daemonError(data []byte, status int) error {
	var envelope errorEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil && strings.TrimSpace(envelope.Error.Message) != "" {
		code := strings.TrimSpace(envelope.Error.Code)
		if code == "" {
			code = "daemon_error"
		}
		return failf(code, "%s", envelope.Error.Message)
	}
	return failf("daemon_error", "daemon returned status %d", status)
}

// decodeJSONBody decodes exactly one JSON value from r.
func decodeJSONBody(r io.Reader, value any) error {
	return json.NewDecoder(r).Decode(value)
}
