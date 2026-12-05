package web

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/tool"
)

type memoryNote struct {
	ID            int64  `json:"id"`
	Path          string `json:"path"`
	Body          string `json:"body"`
	Source        string `json:"source"`
	UpdatedUnixMs int64  `json:"updated_at_unix_ms"`
}

func listMemory(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := `SELECT id, path, body, source, updated_at_unix_ms FROM memory_notes ORDER BY path`
		var args []any
		if words := strings.Fields(r.URL.Query().Get("q")); len(words) > 0 {
			for i, word := range words {
				words[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"*`
			}
			query = `SELECT id, path, body, source, updated_at_unix_ms FROM memory_notes
				WHERE id IN (SELECT rowid FROM memory_fts WHERE memory_fts MATCH ?) ORDER BY path`
			args = append(args, strings.Join(words, " "))
		}
		rows, err := db.Read.QueryContext(r.Context(), query, args...)
		if err != nil {
			fail(w, err)
			return
		}
		defer rows.Close()
		list := []memoryNote{}
		for rows.Next() {
			var n memoryNote
			if err := rows.Scan(&n.ID, &n.Path, &n.Body, &n.Source, &n.UpdatedUnixMs); err != nil {
				fail(w, err)
				return
			}
			list = append(list, n)
		}
		if err := rows.Err(); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, list)
	}
}

func saveMemory(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		in, ok := decode[struct {
			Path string `json:"path"`
			Body string `json:"body"`
		}](w, r)
		if !ok {
			return
		}
		if !tool.ValidNotePath(in.Path) || len(in.Body) > tool.MaxNoteBytes {
			http.Error(w, "a note path looks like /memories/name.md and a note holds at most 16 KiB", http.StatusBadRequest)
			return
		}
		_, err := db.Write.ExecContext(r.Context(), `INSERT INTO memory_notes (path, body, source, updated_at_unix_ms) VALUES (?, ?, 'owner', ?)
			ON CONFLICT(path) DO UPDATE SET body = excluded.body, source = excluded.source, updated_at_unix_ms = excluded.updated_at_unix_ms`,
			in.Path, in.Body, time.Now().UnixMilli())
		if err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func deleteMemory(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "note id is not a number", http.StatusBadRequest)
			return
		}
		res, err := db.Write.ExecContext(r.Context(), `DELETE FROM memory_notes WHERE id = ?`, id)
		if err != nil {
			fail(w, err)
			return
		}
		n, err := res.RowsAffected()
		if err != nil {
			fail(w, err)
			return
		}
		if n == 0 {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
