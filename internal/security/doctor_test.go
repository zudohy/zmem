package security

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestDoctorPlaintextWarning asserts the daemon doctor response carries the
// plaintext-at-rest warning and never claims encryption.
func TestDoctorPlaintextWarning(t *testing.T) {
	_, ts := newSecurityServer(t)

	status, body := securityRequest(t, securityClient(t), http.MethodGet, ts.URL+"/v1/doctor", securityToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /v1/doctor status = %d, want 200 (body %s)", status, body)
	}
	var doctor struct {
		Status           string `json:"status"`
		Integrity        string `json:"integrity"`
		Warning          string `json:"warning"`
		EncryptionAtRest bool   `json:"encryption_at_rest"`
	}
	if err := json.Unmarshal(body, &doctor); err != nil {
		t.Fatalf("decode doctor: %v", err)
	}
	if doctor.Status != "ok" || doctor.Integrity != "ok" {
		t.Fatalf("doctor status/integrity = %q/%q, want ok/ok", doctor.Status, doctor.Integrity)
	}
	if !strings.Contains(doctor.Warning, "plaintext") || doctor.EncryptionAtRest {
		t.Fatalf("doctor warning/encryption = %q/%t, want plaintext warning and false", doctor.Warning, doctor.EncryptionAtRest)
	}
}
