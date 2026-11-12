package security

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"memory-core/internal/daemon"
	"memory-core/internal/domain"
	"memory-core/internal/store"
)

const (
	securityNamespaceID = "security-ns"
	securityAgentID     = "security-agent"
	securityToken       = "security-token-3f7c1a9e"
)

// openSecurityStore creates an isolated migrated database for one test.
func openSecurityStore(t *testing.T) *store.Store {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return st
}

// seedSecurityTenants creates the namespace and agent the daemon and admission
// paths require. The token hash matches securityToken.
func seedSecurityTenants(t *testing.T, st *store.Store) {
	t.Helper()

	ctx := context.Background()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	if _, err := st.CreateNamespace(ctx, domain.Namespace{
		ID:        securityNamespaceID,
		Name:      securityNamespaceID,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if _, err := st.CreateAgent(ctx, domain.Agent{
		ID:          securityAgentID,
		NamespaceID: securityNamespaceID,
		Name:        securityAgentID,
		TokenHash:   securityTokenHash(securityToken),
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
}

func securityTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// newSecurityServer starts the real daemon handler on a loopback httptest
// listener and returns the store behind it.
func newSecurityServer(t *testing.T) (*store.Store, *httptest.Server) {
	t.Helper()

	t.Setenv("MEMORY_LLM_ALWAYS", "false")
	st := openSecurityStore(t)
	seedSecurityTenants(t, st)

	server, err := daemon.New(st, daemon.Config{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Errorf("close daemon: %v", err)
		}
	})
	return st, ts
}

// securityClient returns a bounded loopback client for daemon requests.
func securityClient(t *testing.T) *http.Client {
	t.Helper()

	client := &http.Client{Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// securityRequest performs one JSON HTTP request and returns the status and raw
// body. A transport failure is fatal because every request in these tests must
// reach the loopback service.
func securityRequest(t *testing.T, client *http.Client, method, target, token string, body any) (int, []byte) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s body: %v", method, target, err)
		}
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, target, err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s %s response: %v", method, target, err)
	}
	return response.StatusCode, data
}

// extractArchiveDB copies memory.db out of a .mem archive into a temp path.
func extractArchiveDB(t *testing.T, archive string) string {
	t.Helper()

	reader, err := zip.OpenReader(archive)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = reader.Close() }()

	for _, file := range reader.File {
		if file.Name != "memory.db" {
			continue
		}
		source, err := file.Open()
		if err != nil {
			t.Fatalf("open archived memory.db: %v", err)
		}
		destination := filepath.Join(t.TempDir(), "memory.db")
		target, err := os.Create(destination)
		if err != nil {
			_ = source.Close()
			t.Fatalf("create extracted memory.db: %v", err)
		}
		_, copyErr := io.Copy(target, source)
		targetCloseErr := target.Close()
		sourceCloseErr := source.Close()
		if copyErr != nil {
			t.Fatalf("copy archived memory.db: %v", copyErr)
		}
		if targetCloseErr != nil {
			t.Fatalf("close extracted memory.db: %v", targetCloseErr)
		}
		if sourceCloseErr != nil {
			t.Fatalf("close archived memory.db entry: %v", sourceCloseErr)
		}
		return destination
	}
	t.Fatal("archive has no memory.db entry")
	return ""
}

// openArchiveDB opens an extracted snapshot read-only so scanning it cannot
// change the artifact under audit.
func openArchiveDB(t *testing.T, path string) *sql.DB {
	t.Helper()

	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	db, err := sql.Open("sqlite", "file://"+slash+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open read-only archive database: %v", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("ping read-only archive database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close read-only archive database: %v", err)
		}
	})
	return db
}
