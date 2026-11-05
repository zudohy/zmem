package export

import "errors"

// Sentinel errors for .mem export and import. Every failure class wrapped by
// this package preserves one of these sentinels, so callers can classify a
// failure with errors.Is without parsing messages.
var (
	// ErrArchiveExists reports an export destination that already exists while
	// Force is false.
	ErrArchiveExists = errors.New("export: archive already exists")
	// ErrInvalidArchive reports a structurally invalid .mem archive: malformed
	// manifest JSON, a bad format version, missing or extra entries, or a
	// duplicate file name.
	ErrInvalidArchive = errors.New("export: invalid .mem archive")
	// ErrManifestMissing reports an archive without manifest.json.
	ErrManifestMissing = errors.New("export: manifest.json is missing")
	// ErrUnsafePath reports an archive or manifest path that is absolute, has a
	// volume, contains traversal segments, or is otherwise unclean.
	ErrUnsafePath = errors.New("export: unsafe archive path")
	// ErrChecksumMismatch reports an extracted file whose byte size or SHA-256
	// does not match the manifest.
	ErrChecksumMismatch = errors.New("export: checksum mismatch")
	// ErrTargetNotEmpty reports an import target that already holds a non-empty
	// database while Force is false.
	ErrTargetNotEmpty = errors.New("export: target database is not empty")
	// ErrSchemaMismatch reports a manifest schema version this binary cannot
	// accept (newer than store.SchemaVersion or not a valid version).
	ErrSchemaMismatch = errors.New("export: schema version is unsupported")
)
