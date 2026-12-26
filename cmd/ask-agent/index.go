package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

var indexMu sync.Mutex

func (s *Store) withIndex(rebuild bool, fn func(*sql.DB) error) error {
	indexMu.Lock()
	defer indexMu.Unlock()

	dbPath := filepath.Join(s.Root, "index.sqlite3")
	if rebuild {
		os.Remove(dbPath)
	}
	if err := os.MkdirAll(s.Root, 0700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := schema(db); err != nil {
		db.Close()
		os.Rename(dbPath, dbPath+".corrupt")
		db2, err2 := sql.Open("sqlite", dbPath)
		if err2 != nil {
			return err2
		}
		defer db2.Close()
		if err := schema(db2); err != nil {
			return err
		}
		return fn(db2)
	}
	if err := s.syncIndex(db); err != nil {
		return err
	}
	return fn(db)
}

func schema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS conversations (
			path TEXT PRIMARY KEY, cwd TEXT, key TEXT, agent TEXT, label TEXT,
			created REAL, updated REAL, revision INTEGER, deleted INTEGER,
			data TEXT, size INTEGER, mtime INTEGER
		);
		CREATE VIRTUAL TABLE IF NOT EXISTS conversation_fts USING fts5(
			path UNINDEXED, label, body
		);
	`)
	return err
}

func (s *Store) syncIndex(db *sql.DB) error {
	journalRoot := filepath.Join(s.Root, "journal")
	entries, err := filepath.Glob(filepath.Join(journalRoot, "*", "*.jsonl"))
	if err != nil {
		return err
	}
	keyRe := regexp.MustCompile(`^[a-f0-9]{64}$`)
	for _, path := range entries {
		key := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if !keyRe.MatchString(key) {
			continue
		}
		stat, err := os.Stat(path)
		if err != nil {
			continue
		}
		var prevRevision int
		var prevSize int64
		var prevMtime int64
		row := db.QueryRow(`SELECT revision, size, mtime FROM conversations WHERE path=?`, path)
		row.Scan(&prevRevision, &prevSize, &prevMtime)
		if prevRevision > 0 && prevSize == stat.Size() && prevMtime == stat.ModTime().UnixNano() {
			continue
		}
		f, err := os.OpenFile(path, os.O_RDONLY, 0)
		if err != nil {
			continue
		}
		data, revision, deleted, _, replayErr := replay(f)
		fStat, _ := f.Stat()
		f.Close()
		if replayErr != nil || revision == 0 {
			continue
		}
		if prevRevision > revision {
			continue
		}
		if !deleted {
			if err := validateChat(data); err != nil {
				continue
			}
		}

		// Extract cwd from journal dir name: sha256(cwd) → we stored cwd in journal data
		cwd, _ := data["cwd"].(string)
		agent, _ := data["agent"].(string)
		label, _ := data["label"].(string)
		created, _ := data["created"].(float64)
		updated := float64(0)
		if fStat != nil {
			updated = float64(fStat.ModTime().UnixNano()) / 1e9
		}
		dataJSON, _ := json.Marshal(data)
		size := stat.Size()
		mtime := stat.ModTime().UnixNano()

		tx, err := db.Begin()
		if err != nil {
			continue
		}
		_, err = tx.Exec(`INSERT INTO conversations VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(path) DO UPDATE SET cwd=excluded.cwd, key=excluded.key,
			agent=excluded.agent, label=excluded.label, created=excluded.created,
			updated=excluded.updated, revision=excluded.revision, deleted=excluded.deleted,
			data=excluded.data, size=excluded.size, mtime=excluded.mtime`,
			path, cwd, key, agent, label, created, updated, revision, boolInt(deleted), string(dataJSON), size, mtime)
		if err != nil {
			tx.Rollback()
			continue
		}
		tx.Exec(`DELETE FROM conversation_fts WHERE path=?`, path)
		if !deleted {
			messages, _ := data["messages"].([]any)
			var bodyParts []string
			for _, m := range messages {
				if msg, ok := m.(map[string]any); ok {
					if text, ok := msg["text"].(string); ok {
						bodyParts = append(bodyParts, text)
					}
				}
			}
			body := strings.Join(bodyParts, "\n")
			tx.Exec(`INSERT INTO conversation_fts VALUES (?,?,?)`, path, label, body)
		}
		tx.Commit()
	}
	return nil
}

func (s *Store) Search(query string) ([]map[string]any, error) {
	var results []map[string]any
	err := s.withIndex(false, func(db *sql.DB) error {
		words := wordSplit(query)
		var rows *sql.Rows
		var err error
		if len(words) > 0 {
			expression := buildFTSExpression(words)
			rows, err = db.Query(`SELECT c.cwd,c.key,c.agent,c.label,c.updated,
				snippet(conversation_fts,2,'[',']',' … ',20) AS snippet
			FROM conversation_fts JOIN conversations c ON c.path=conversation_fts.path
			WHERE conversation_fts MATCH ? AND c.deleted=0
			ORDER BY bm25(conversation_fts), c.updated DESC LIMIT 100`, expression)
		} else {
			rows, err = db.Query(`SELECT cwd,key,agent,label,updated,'' AS snippet
				FROM conversations WHERE deleted=0 ORDER BY updated DESC LIMIT 100`)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cwd, key, agent, label, snippet string
			var updated float64
			if err := rows.Scan(&cwd, &key, &agent, &label, &updated, &snippet); err != nil {
				continue
			}
			results = append(results, map[string]any{
				"cwd":     cwd,
				"key":     key,
				"agent":   agent,
				"label":   label,
				"updated": updated,
				"snippet": snippet,
			})
		}
		return rows.Err()
	})
	return results, err
}

func (s *Store) Rebuild() (int, error) {
	var count int
	err := s.withIndex(true, func(db *sql.DB) error {
		row := db.QueryRow(`SELECT count(*) FROM conversations WHERE deleted=0`)
		return row.Scan(&count)
	})
	return count, err
}

func wordSplit(query string) []string {
	var words []string
	for _, w := range strings.Fields(query) {
		if w != "" {
			words = append(words, w)
		}
	}
	return words
}

func buildFTSExpression(words []string) string {
	parts := make([]string, len(words))
	for i, w := range words {
		escaped := strings.ReplaceAll(w, `"`, `""`)
		parts[i] = `"` + escaped + `"`
	}
	return strings.Join(parts, " AND ")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// projectHash returns the sha256 hex of cwd, used to find the journal directory.
func projectHash(cwd string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(cwd)))
}
