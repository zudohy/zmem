// Package config holds process-wide configuration constants shared by the CLI
// and the daemon.
package config

// PlaintextAtRestWarning is the operator-facing notice that zmem doctor prints
// in human and JSON output. v1 stores memory in plaintext; there is no
// encryption at rest.
const PlaintextAtRestWarning = "warning: memory is stored in plaintext; use OS full-disk encryption (BitLocker/FileVault/LUKS)"
