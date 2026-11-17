package export

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"zmem/internal/store"
)

// maxManifestSize caps manifest.json so a hostile archive cannot make Import
// allocate without bound. A real manifest is a few hundred bytes.
const maxManifestSize = 8 << 20

// ImportOptions controls Import.
type ImportOptions struct {
	// Force allows replacing a non-empty target. The target is backed up before
	// any replacement.
	Force bool
}

// ImportResult reports a completed import.
type ImportResult struct {
	// BackupPath is the directory holding the pre-replacement database file set
	// (zmem.db plus any -wal/-shm). Empty when no backup was needed.
	BackupPath string
	// SchemaVersion is the schema version declared by the archive manifest.
	SchemaVersion int
	// Counts is the per-table row count from the archive manifest.
	Counts map[string]int64
}

// Import replaces target with the database in the .mem archive src.
//
// The archive is validated before the target is touched: the manifest, format
// version, schema version, entry names, and file sizes/hashes must all agree.
// A non-empty target is refused unless opts.Force; when forced, a consistent
// zmem.db/-wal/-shm set is copied to <target>.bak-<timestamp> before sidecars
// are cleared and the database is replaced through a temp file and rename.
// Finally the imported database is opened (migrating older schemas), FTS is
// rebuilt, and integrity_check is run.
func Import(ctx context.Context, src, target string, opts ImportOptions) (ImportResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(src) == "" {
		return ImportResult{}, fmt.Errorf("export: source archive path is empty")
	}
	if strings.TrimSpace(target) == "" {
		return ImportResult{}, fmt.Errorf("export: target path is empty")
	}
	target = filepath.Clean(target)

	parent := filepath.Dir(target)
	if info, err := os.Stat(parent); err != nil {
		return ImportResult{}, fmt.Errorf("export: stat target directory %s: %w", parent, err)
	} else if !info.IsDir() {
		return ImportResult{}, fmt.Errorf("export: target directory %s is not a directory", parent)
	}

	zr, err := zip.OpenReader(src)
	if err != nil {
		return ImportResult{}, fmt.Errorf("%w: open %s: %v", ErrInvalidArchive, src, err)
	}
	defer func() { _ = zr.Close() }()

	m, files, err := readManifest(zr)
	if err != nil {
		return ImportResult{}, err
	}
	result := ImportResult{
		SchemaVersion: m.SchemaVersion,
		Counts:        cloneCounts(m.Counts),
	}

	info, statErr := os.Stat(target)
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
	case statErr != nil:
		return ImportResult{}, fmt.Errorf("export: stat target %s: %w", target, statErr)
	case info.IsDir():
		return ImportResult{}, fmt.Errorf("export: target %s is a directory", target)
	}
	nonEmpty := statErr == nil && info.Size() > 0
	if nonEmpty && !opts.Force {
		return ImportResult{}, fmt.Errorf("%w: %s", ErrTargetNotEmpty, target)
	}

	tempDir, err := os.MkdirTemp(parent, ".mem-import-*")
	if err != nil {
		return ImportResult{}, fmt.Errorf("export: create temp directory beside %s: %w", target, err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	extracted := make(map[string]string, len(m.Files))
	for _, want := range m.Files {
		zf := files[want.Name]
		dst := filepath.Join(tempDir, filepath.FromSlash(want.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return ImportResult{}, fmt.Errorf("export: create extraction directory: %w", err)
		}
		if err := extractFile(zf, dst, want); err != nil {
			return ImportResult{}, err
		}
		extracted[want.Name] = dst
	}

	dbSource, ok := extracted[databaseFileName]
	if !ok {
		return ImportResult{}, fmt.Errorf("%w: missing %s", ErrInvalidArchive, databaseFileName)
	}

	if nonEmpty && opts.Force {
		backupPath, err := backupTarget(target)
		if err != nil {
			return ImportResult{}, fmt.Errorf("export: back up target %s: %w", target, err)
		}
		result.BackupPath = backupPath
	}

	// Old frames must never be replayed against the imported database.
	if err := removeSidecars(target); err != nil {
		return result, err
	}
	if err := installDatabase(dbSource, target); err != nil {
		return result, fmt.Errorf("export: install database %s: %w", target, err)
	}

	st, err := store.Open(target)
	if err != nil {
		return result, fmt.Errorf("export: open imported database %s: %w", target, err)
	}
	if err := st.RebuildFTS(ctx); err != nil {
		_ = st.Close()
		return result, fmt.Errorf("export: rebuild fts in %s: %w", target, err)
	}
	// Artifact files are never archived, so imported rows are cleared and their
	// steps marked expired instead of pointing at paths this machine lacks.
	if _, err := st.MarkArtifactsMissing(ctx); err != nil {
		_ = st.Close()
		return result, fmt.Errorf("export: clear imported artifacts in %s: %w", target, err)
	}
	if err := st.IntegrityCheck(ctx); err != nil {
		_ = st.Close()
		return result, fmt.Errorf("export: verify imported database %s: %w", target, err)
	}
	if err := st.Close(); err != nil {
		return result, fmt.Errorf("export: close imported database %s: %w", target, err)
	}
	return result, nil
}

// readManifest validates the zip entry set and returns the manifest plus the
// entries it names. Every structural failure is typed: ErrManifestMissing for a
// missing manifest, ErrUnsafePath for an unsafe entry name, ErrSchemaMismatch
// for an unsupported schema version, and ErrInvalidArchive for everything else.
func readManifest(zr *zip.ReadCloser) (manifest, map[string]*zip.File, error) {
	var zero manifest
	entries := make(map[string]*zip.File, len(zr.File))
	seen := make(map[string]string, len(zr.File))
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			return zero, nil, fmt.Errorf("%w: directory entry %q", ErrInvalidArchive, f.Name)
		}
		if err := validateArchiveName(f.Name); err != nil {
			return zero, nil, fmt.Errorf("%w: %s: %v", ErrUnsafePath, f.Name, err)
		}
		key := strings.ToLower(f.Name)
		if previous, ok := seen[key]; ok {
			return zero, nil, fmt.Errorf("%w: duplicate entry %q (also %q)", ErrInvalidArchive, f.Name, previous)
		}
		seen[key] = f.Name
		entries[f.Name] = f
	}

	manifestEntry, ok := entries[manifestFileName]
	if !ok {
		return zero, nil, fmt.Errorf("%w: %s", ErrManifestMissing, manifestFileName)
	}
	rc, err := manifestEntry.Open()
	if err != nil {
		return zero, nil, fmt.Errorf("%w: open %s: %v", ErrInvalidArchive, manifestFileName, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, maxManifestSize+1))
	closeErr := rc.Close()
	if readErr != nil {
		return zero, nil, fmt.Errorf("%w: read %s: %v", ErrInvalidArchive, manifestFileName, readErr)
	}
	if closeErr != nil {
		return zero, nil, fmt.Errorf("%w: close %s: %v", ErrInvalidArchive, manifestFileName, closeErr)
	}
	if int64(len(data)) > maxManifestSize {
		return zero, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidArchive, manifestFileName, maxManifestSize)
	}

	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return zero, nil, fmt.Errorf("%w: malformed %s: %v", ErrInvalidArchive, manifestFileName, err)
	}
	if m.FormatVersion != archiveFormatVersion {
		return zero, nil, fmt.Errorf("%w: format_version=%d, want %d", ErrInvalidArchive, m.FormatVersion, archiveFormatVersion)
	}
	if m.SchemaVersion < 1 || m.SchemaVersion > store.SchemaVersion {
		return zero, nil, fmt.Errorf("%w: archive=%d binary=%d", ErrSchemaMismatch, m.SchemaVersion, store.SchemaVersion)
	}
	if len(m.Files) == 0 {
		return zero, nil, fmt.Errorf("%w: manifest lists no files", ErrInvalidArchive)
	}

	allowed := map[string]struct{}{manifestFileName: {}}
	manifestSeen := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		if f.Name == manifestFileName {
			return zero, nil, fmt.Errorf("%w: manifest lists itself as a file", ErrInvalidArchive)
		}
		if err := validateArchiveName(f.Name); err != nil {
			return zero, nil, fmt.Errorf("%w: %s: %v", ErrUnsafePath, f.Name, err)
		}
		key := strings.ToLower(f.Name)
		if previous, ok := manifestSeen[key]; ok {
			return zero, nil, fmt.Errorf("%w: duplicate manifest file %q (also %q)", ErrInvalidArchive, f.Name, previous)
		}
		manifestSeen[key] = f.Name
		if _, ok := entries[f.Name]; !ok {
			return zero, nil, fmt.Errorf("%w: manifest file %q is missing from the archive", ErrInvalidArchive, f.Name)
		}
		allowed[f.Name] = struct{}{}
	}
	for name := range entries {
		if _, ok := allowed[name]; !ok {
			return zero, nil, fmt.Errorf("%w: unexpected archive entry %q", ErrInvalidArchive, name)
		}
	}
	if len(m.Files) != 1 || m.Files[0].Name != databaseFileName {
		return zero, nil, fmt.Errorf("%w: format %d expects exactly one %s entry", ErrInvalidArchive, archiveFormatVersion, databaseFileName)
	}
	return m, entries, nil
}

// validateArchiveName rejects any path that could escape or alias outside the
// extraction directory when interpreted on any supported OS.
func validateArchiveName(name string) error {
	if name == "" {
		return errors.New("empty path")
	}
	if strings.ContainsRune(name, '\x00') {
		return errors.New("contains a NUL byte")
	}
	if strings.Contains(name, `\`) {
		return errors.New("contains a backslash separator")
	}
	if strings.Contains(name, ":") {
		return errors.New("contains a drive or stream separator")
	}
	if path.IsAbs(name) || strings.HasPrefix(name, "/") {
		return errors.New("is absolute")
	}
	if filepath.VolumeName(name) != "" {
		return errors.New("has a volume name")
	}
	clean := path.Clean(name)
	if clean != name {
		return fmt.Errorf("is not clean (%q cleans to %q)", name, clean)
	}
	if clean == "." || clean == ".." {
		return errors.New("escapes the archive root")
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("has an unsafe segment %q", segment)
		}
	}
	return nil
}

// extractFile copies one zip entry to dst while verifying its manifest size and
// SHA-256. A mismatch is ErrChecksumMismatch; an unreadable or malformed
// manifest file description is ErrInvalidArchive.
func extractFile(zf *zip.File, dst string, want manifestFile) error {
	if zf == nil {
		return fmt.Errorf("%w: %q is missing from the archive", ErrInvalidArchive, want.Name)
	}
	if want.Size < 0 {
		return fmt.Errorf("%w: %q has negative size", ErrInvalidArchive, want.Name)
	}
	expected, err := hex.DecodeString(want.SHA256)
	if err != nil || len(expected) != sha256.Size {
		return fmt.Errorf("%w: %q has an invalid sha256", ErrInvalidArchive, want.Name)
	}

	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("%w: open %q: %v", ErrInvalidArchive, want.Name, err)
	}
	defer func() { _ = rc.Close() }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("export: create extracted file %s: %w", dst, err)
	}
	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(rc, want.Size+1))
	if copyErr != nil {
		_ = out.Close()
		return fmt.Errorf("export: extract %q: %w", want.Name, copyErr)
	}
	if written != want.Size {
		_ = out.Close()
		return fmt.Errorf("%w: %q size=%d want=%d", ErrChecksumMismatch, want.Name, written, want.Size)
	}
	if !bytes.Equal(h.Sum(nil), expected) {
		_ = out.Close()
		return fmt.Errorf("%w: %q sha256=%s want=%s", ErrChecksumMismatch, want.Name, hex.EncodeToString(h.Sum(nil)), want.SHA256)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return fmt.Errorf("export: fsync extracted file %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("export: close extracted file %s: %w", dst, err)
	}
	return nil
}

// backupTarget copies the target database set to a fresh
// <target>.bak-<timestamp> directory and returns that directory.
func backupTarget(target string) (string, error) {
	base := target + ".bak-" + archiveTimestamp()
	dir := base
	for suffix := 1; ; suffix++ {
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("create backup directory %s: %w", dir, err)
		}
		dir = fmt.Sprintf("%s-%d", base, suffix)
	}

	copied := 0
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := target + suffix
		info, err := os.Stat(src)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return dir, fmt.Errorf("stat %s: %w", src, err)
		case info.IsDir():
			return dir, fmt.Errorf("%s is a directory, expected a file", src)
		}
		if err := copyFile(src, filepath.Join(dir, filepath.Base(src))); err != nil {
			return dir, fmt.Errorf("copy %s: %w", src, err)
		}
		copied++
	}
	if copied == 0 {
		return dir, fmt.Errorf("no database files found at %s", target)
	}
	return dir, nil
}

// copyFile duplicates src into dst, fsyncing before close. dst must not exist.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// removeSidecars deletes target -wal and -shm files so frames from the replaced
// database cannot be applied to the imported one.
func removeSidecars(target string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		path := target + suffix
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("export: remove stale %s: %w", path, err)
		}
	}
	return nil
}

// installDatabase copies src to a temp file beside target, fsyncs and closes it,
// then renames it into place. Windows cannot rename over an existing file, so on
// failure the old target (already backed up by the caller) is removed and the
// rename is retried.
func installDatabase(src, target string) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".mem-install-*")
	if err != nil {
		return fmt.Errorf("create temp database beside %s: %w", target, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	in, err := os.Open(src)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("open extracted database: %w", err)
	}
	_, copyErr := io.Copy(tmp, in)
	closeInErr := in.Close()
	if copyErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("copy extracted database: %w", copyErr)
	}
	if closeInErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("close extracted database: %w", closeInErr)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp database: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp database: %w", err)
	}

	renameErr := os.Rename(tmpName, target)
	if renameErr == nil {
		return nil
	}
	info, statErr := os.Stat(target)
	if statErr != nil || info.IsDir() {
		return renameErr
	}
	if err := os.Remove(target); err != nil {
		return renameErr
	}
	return os.Rename(tmpName, target)
}

// cloneCounts prevents the returned result from aliasing the manifest value.
func cloneCounts(counts map[string]int64) map[string]int64 {
	if counts == nil {
		return nil
	}
	clone := make(map[string]int64, len(counts))
	for table, count := range counts {
		clone[table] = count
	}
	return clone
}
