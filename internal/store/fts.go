package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"
)

// tokenize turns atom text into the whitespace-joined token stream stored in
// memory_fts.text_tokens. Latin words and numbers are lowercased; runs of CJK
// characters are emitted as overlapping bigrams, so "记忆系统" becomes
// "记忆 忆系 系统" and a query for "记忆" matches. Punctuation, symbols, and
// whitespace are separators.
//
// This function is the single replaceable seam for segmentation. v1 keeps it in
// Go, with no dependency, so a jieba-style segmenter can replace it later; run
// RebuildFTS after such a swap to re-tokenize every active atom.
func tokenize(text string) string {
	tokens := make([]string, 0, len(text)/2+1)
	latin := make([]rune, 0, 16)
	cjk := make([]rune, 0, 8)

	flushLatin := func() {
		if len(latin) == 0 {
			return
		}
		tokens = append(tokens, strings.ToLower(string(latin)))
		latin = latin[:0]
	}
	flushCJK := func() {
		if len(cjk) == 1 {
			tokens = append(tokens, string(cjk))
		} else {
			for i := 0; i+1 < len(cjk); i++ {
				tokens = append(tokens, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}

	for _, r := range text {
		switch {
		case isCJK(r):
			flushLatin()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			flushCJK()
			latin = append(latin, r)
		default:
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return strings.Join(tokens, " ")
}

// isCJK reports whether r belongs to a script written without word spaces and
// therefore needing bigram segmentation: Han, kana, and Hangul.
func isCJK(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x11FF: // Hangul Jamo
		return true
	case r >= 0x3040 && r <= 0x30FF: // Hiragana and Katakana
		return true
	case r >= 0x31F0 && r <= 0x31FF: // Katakana phonetic extensions
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Unified Ideographs Extension A
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul syllables
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK compatibility ideographs
		return true
	case r >= 0xFF66 && r <= 0xFF9F: // Halfwidth katakana
		return true
	case r >= 0x20000 && r <= 0x2FA1F: // CJK Extensions B-F and compatibility supplement
		return true
	default:
		return false
	}
}

// indexAtomFTS writes the FTS projection row for one active atom. It runs inside
// the caller's WithWriteTx transaction, so an atom row and its index entry
// commit or roll back together. Re-indexing the same id replaces its row.
func indexAtomFTS(ctx context.Context, tx *sql.Tx, id, text string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE memory_id = ?`, id); err != nil {
		return fmt.Errorf("store: clear fts row for atom %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts (memory_id, text_tokens) VALUES (?, ?)`,
		id, tokenize(text)); err != nil {
		return fmt.Errorf("store: index atom %s: %w", id, err)
	}
	return nil
}

// unindexAtomFTS removes an atom from the FTS projection inside the caller's
// write transaction. Removing a row that is not indexed is a no-op.
func unindexAtomFTS(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE memory_id = ?`, id); err != nil {
		return fmt.Errorf("store: unindex atom %s: %w", id, err)
	}
	return nil
}

// RebuildFTS clears memory_fts and re-indexes every active atom in one write
// transaction. It is idempotent and repairs an empty or corrupted projection; it
// never includes superseded, deleted, expired, or candidate atoms.
func (s *Store) RebuildFTS(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: store is not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts`); err != nil {
			return fmt.Errorf("store: clear fts index: %w", err)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT id, text FROM memory_atoms WHERE status = 'active' ORDER BY id`)
		if err != nil {
			return fmt.Errorf("store: list active atoms for fts rebuild: %w", err)
		}
		type activeAtom struct {
			id   string
			text string
		}
		active := make([]activeAtom, 0)
		for rows.Next() {
			var atom activeAtom
			if err := rows.Scan(&atom.id, &atom.text); err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: scan active atom for fts rebuild: %w", err)
			}
			active = append(active, atom)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: iterate active atoms for fts rebuild: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: close active atom rows for fts rebuild: %w", err)
		}
		for _, atom := range active {
			if err := indexAtomFTS(ctx, tx, atom.id, atom.text); err != nil {
				return err
			}
		}
		return nil
	})
}
