package export

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zmem/internal/domain"
	"zmem/internal/store"
)

// MergeOptions controls Merge.
type MergeOptions struct {
	// DryRun plans the merge against a throwaway snapshot of the target and
	// writes nothing.
	DryRun bool
	// Actor records who ran the merge in per-atom audit events.
	Actor string
}

// MergeConflict records one atom whose merge needed adjudication.
type MergeConflict struct {
	AtomID     string `json:"atom_id"`
	Text       string `json:"text"`
	ExistingID string `json:"existing_id,omitempty"`
	Resolution string `json:"resolution"`
}

// MergeReport summarizes one merge run and is safe to show the operator.
type MergeReport struct {
	Inserted   int             `json:"inserted"`
	Skipped    int             `json:"skipped"`
	Superseded int             `json:"superseded"`
	Failed     int             `json:"failed"`
	Conflicts  []MergeConflict `json:"conflicts,omitempty"`
	BackupPath string          `json:"backup_path,omitempty"`
	DryRun     bool            `json:"dry_run"`
	// SourceMaxRecordedAt is the archive's adjudication tiebreak (F4),
	// surfaced so the operator can audit clock-sensitive merges.
	SourceMaxRecordedAt string `json:"source_max_recorded_at,omitempty"`
}

// Merge folds the active memories of a .mem archive into target without
// touching target's existing rows. Identical atoms dedup, single-cardinality
// conflicts are adjudicated by CommitAtom (newer wins, old superseded), and
// everything else lands as new chains. A real run backs the target up first;
// a dry run plans against a disposable snapshot and writes nothing.
func Merge(ctx context.Context, target *store.Store, src string, opts MergeOptions) (MergeReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(src) == "" {
		return MergeReport{}, fmt.Errorf("export: source archive path is empty")
	}
	if target == nil {
		return MergeReport{}, fmt.Errorf("export: target store is nil")
	}
	report := MergeReport{DryRun: opts.DryRun}

	zr, err := zip.OpenReader(src)
	if err != nil {
		return report, fmt.Errorf("%w: open %s: %v", ErrInvalidArchive, src, err)
	}
	defer func() { _ = zr.Close() }()

	m, files, err := readManifest(zr)
	if err != nil {
		return report, err
	}
	report.SourceMaxRecordedAt = m.SourceMaxRecordedAt

	tempDir, err := os.MkdirTemp("", ".mem-merge-*")
	if err != nil {
		return report, fmt.Errorf("export: create temp directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	extracted := make(map[string]string, len(m.Files))
	for _, want := range m.Files {
		dst := filepath.Join(tempDir, filepath.FromSlash(want.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return report, fmt.Errorf("export: create extraction directory: %w", err)
		}
		if err := extractFile(files[want.Name], dst, want); err != nil {
			return report, err
		}
		extracted[want.Name] = dst
	}
	dbSource, ok := extracted[databaseFileName]
	if !ok {
		return report, fmt.Errorf("%w: missing %s", ErrInvalidArchive, databaseFileName)
	}

	source, err := store.Open(dbSource)
	if err != nil {
		return report, fmt.Errorf("export: open source database: %w", err)
	}
	defer func() { _ = source.Close() }()

	destination := target
	if opts.DryRun {
		snapshot, cleanup, snapErr := snapshotStore(ctx, target)
		if snapErr != nil {
			return report, snapErr
		}
		defer cleanup()
		destination = snapshot
	} else {
		backup, backupErr := backupTarget(target.Path())
		if backupErr != nil {
			return report, fmt.Errorf("export: back up target: %w", backupErr)
		}
		report.BackupPath = backup
	}

	if err := mergeStores(ctx, destination, source, &report); err != nil {
		return report, err
	}
	return report, nil
}

// snapshotStore writes a consistent temp copy of s through VACUUM INTO and
// opens it, so a dry run exercises the real merge path without touching s.
func snapshotStore(ctx context.Context, s *store.Store) (*store.Store, func(), error) {
	tmp, err := os.CreateTemp("", ".mem-merge-dryrun-*")
	if err != nil {
		return nil, nil, fmt.Errorf("export: create snapshot temp: %w", err)
	}
	path := tmp.Name()
	_ = tmp.Close()
	if err := os.Remove(path); err != nil {
		return nil, nil, fmt.Errorf("export: prepare snapshot path: %w", err)
	}
	if err := s.VacuumInto(ctx, path); err != nil {
		return nil, nil, fmt.Errorf("export: snapshot target: %w", err)
	}
	snapshot, err := store.Open(path)
	if err != nil {
		_ = os.Remove(path)
		return nil, nil, fmt.Errorf("export: open snapshot: %w", err)
	}
	cleanup := func() {
		_ = snapshot.Close()
		_ = os.Remove(path)
	}
	return snapshot, cleanup, nil
}

// mergeStores commits every active source atom into target. CommitAtom's own
// dedup, single-cardinality supersede, and contradiction linking provide the
// adjudication, so the merge report is a faithful readout of that machinery.
func mergeStores(ctx context.Context, target, source *store.Store, report *MergeReport) error {
	atoms, err := source.ListAtoms(ctx, store.AtomFilter{
		Status: domain.StatusActive,
		Limit:  100_000,
	})
	if err != nil {
		return fmt.Errorf("export: list source atoms: %w", err)
	}
	for _, atom := range atoms {
		// Attribution survives the merge only when the agent exists in the
		// target; otherwise the atom lands ownerless (NULL) instead of
		// violating the agents foreign key.
		if strings.TrimSpace(atom.OwnerAgent) != "" {
			if _, err := target.GetAgent(ctx, atom.OwnerAgent); err != nil {
				atom.OwnerAgent = ""
			}
		}
		if _, err := target.GetAtom(ctx, atom.ID); err == nil {
			atom.ID = "merge-" + atom.ID
			atom.RootID = atom.ID
		}
		committed, err := target.CommitAtom(ctx, atom)
		if err != nil {
			report.Failed++
			report.Conflicts = append(report.Conflicts, MergeConflict{
				AtomID:     atom.ID,
				Text:       atom.Text,
				Resolution: "error: " + err.Error(),
			})
			continue
		}
		switch {
		case committed.Deduped:
			report.Skipped++
			report.Conflicts = append(report.Conflicts, MergeConflict{
				AtomID:     atom.ID,
				Text:       atom.Text,
				ExistingID: committed.Atom.ID,
				Resolution: "identical-kept",
			})
		case committed.SupersededID != "":
			report.Superseded++
			report.Conflicts = append(report.Conflicts, MergeConflict{
				AtomID:     atom.ID,
				Text:       atom.Text,
				ExistingID: committed.SupersededID,
				Resolution: "superseded-existing",
			})
		default:
			report.Inserted++
		}
	}
	return nil
}
