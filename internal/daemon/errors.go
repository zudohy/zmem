package daemon

import (
	"encoding/json"
	"net/http"
)

// apiErrorBody is the stable machine-readable error shape. Messages are safe
// for clients: they never include SQL, driver text, tokens, or paths.
type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// apiErrorEnvelope is the only error response shape this package writes.
type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

// writeJSON writes one JSON response with the standard content type. It is the
// single success response writer for the package.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeError writes one structured error response.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorEnvelope{Error: apiErrorBody{Code: code, Message: message}})
}

// methodNotAllowed writes the JSON 405 response and advertises the allowed
// methods for the route.
func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method is not allowed for this endpoint")
}
