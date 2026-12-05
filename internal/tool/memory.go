package tool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rickdaalhuizen/xot/internal/store"
)

const (
	notePrefix   = "/memories/"
	MaxNoteBytes = 16 << 10
	searchLimit  = 10
)

func MemoryView(db *store.DB) Tool {
	return Tool{
		Name:        "memory_view",
		Description: "Lists the memory notes, or returns one note when given its path.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		Effect:      ReadOnly,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("the arguments do not match the schema")
			}
			if in.Path != "" {
				var body string
				err := db.Read.QueryRowContext(ctx, `SELECT body FROM memory_notes WHERE path = ?`, in.Path).Scan(&body)
				if errors.Is(err, sql.ErrNoRows) {
					return "", fmt.Errorf("no note at %s", in.Path)
				}
				return body, err
			}
			rows, err := db.Read.QueryContext(ctx, `SELECT path, length(CAST(body AS BLOB)), source FROM memory_notes ORDER BY path`)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var list strings.Builder
			for rows.Next() {
				var path, source string
				var size int
				if err := rows.Scan(&path, &size, &source); err != nil {
					return "", err
				}
				fmt.Fprintf(&list, "%s (%d bytes, from %s)\n", path, size, source)
			}
			if list.Len() == 0 {
				return "no notes yet", rows.Err()
			}
			return list.String(), rows.Err()
		},
	}
}

func MemorySearch(db *store.DB) Tool {
	return Tool{
		Name:        "memory_search",
		Description: "Searches the memory notes by words and returns the best matches with a snippet.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
		Effect:      ReadOnly,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", errors.New("the arguments do not match the schema")
			}
			words := strings.Fields(in.Query)
			if len(words) == 0 {
				return "", errors.New("memory_search needs a query")
			}
			for i, word := range words {
				words[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
			}
			rows, err := db.Read.QueryContext(ctx, `SELECT path, snippet(memory_fts, 1, '', '', '...', 16) FROM memory_fts
				WHERE memory_fts MATCH ? ORDER BY rank LIMIT ?`, strings.Join(words, " "), searchLimit)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var found strings.Builder
			for rows.Next() {
				var path, snippet string
				if err := rows.Scan(&path, &snippet); err != nil {
					return "", err
				}
				fmt.Fprintf(&found, "%s: %s\n", path, snippet)
			}
			if found.Len() == 0 {
				return "no matches", rows.Err()
			}
			return found.String(), rows.Err()
		},
	}
}

type memoryEdit struct {
	Command    string `json:"command"`
	Path       string `json:"path"`
	FileText   string `json:"file_text"`
	OldStr     string `json:"old_str"`
	NewStr     string `json:"new_str"`
	InsertLine int    `json:"insert_line"`
	InsertText string `json:"insert_text"`
	NewPath    string `json:"new_path"`
}

func ValidNotePath(path string) bool {
	return strings.HasPrefix(path, notePrefix) && len(path) > len(notePrefix) && len(path) <= 200 && !strings.Contains(path, "..")
}

func MemoryEdit(db *store.DB) Tool {
	return Tool{
		Name: "memory_edit",
		Description: "Changes the memory notes. Commands: create (path, file_text), str_replace (path, old_str, new_str), " +
			"insert (path, insert_line, insert_text), delete (path), rename (path, new_path). Paths start with /memories/.",
		Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","enum":["create","str_replace","insert","delete","rename"]},` +
			`"path":{"type":"string"},"file_text":{"type":"string"},"old_str":{"type":"string"},"new_str":{"type":"string"},` +
			`"insert_line":{"type":"integer"},"insert_text":{"type":"string"},"new_path":{"type":"string"}},"required":["command","path"]}`),
		Effect: SideEffecting,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in memoryEdit
			if err := json.Unmarshal(args, &in); err != nil {
				return refused("the arguments do not match the schema")
			}
			if !ValidNotePath(in.Path) {
				return refused("a path looks like %sname.md", notePrefix)
			}
			var result string
			err := db.Tx(ctx, func(tx *sql.Tx) error {
				var err error
				result, err = editNote(ctx, tx, in, fmt.Sprintf("run %d", RunID(ctx)))
				return err
			})
			return result, err
		},
	}
}

func editNote(ctx context.Context, tx *sql.Tx, in memoryEdit, source string) (string, error) {
	now := time.Now().UnixMilli()
	var body string
	err := tx.QueryRowContext(ctx, `SELECT body FROM memory_notes WHERE path = ?`, in.Path).Scan(&body)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if in.Command != "create" && !exists {
		return refused("no note at %s", in.Path)
	}
	save := func(text string) (string, error) {
		if len(text) > MaxNoteBytes {
			return refused("a note holds at most %d bytes", MaxNoteBytes)
		}
		_, err := tx.ExecContext(ctx, `UPDATE memory_notes SET body = ?, source = ?, updated_at_unix_ms = ? WHERE path = ?`,
			text, source, now, in.Path)
		return "saved " + in.Path, err
	}
	switch in.Command {
	case "create":
		if exists {
			return refused("%s exists: use str_replace or insert", in.Path)
		}
		if len(in.FileText) > MaxNoteBytes {
			return refused("a note holds at most %d bytes", MaxNoteBytes)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO memory_notes (path, body, source, updated_at_unix_ms) VALUES (?, ?, ?, ?)`,
			in.Path, in.FileText, source, now)
		return "created " + in.Path, err
	case "str_replace":
		if n := strings.Count(body, in.OldStr); in.OldStr == "" || n != 1 {
			return refused("old_str must occur exactly once, found %d", n)
		}
		return save(strings.Replace(body, in.OldStr, in.NewStr, 1))
	case "insert":
		lines := strings.Split(body, "\n")
		if in.InsertLine < 0 || in.InsertLine > len(lines) {
			return refused("insert_line must be between 0 and %d", len(lines))
		}
		lines = append(lines[:in.InsertLine], append([]string{in.InsertText}, lines[in.InsertLine:]...)...)
		return save(strings.Join(lines, "\n"))
	case "delete":
		_, err := tx.ExecContext(ctx, `DELETE FROM memory_notes WHERE path = ?`, in.Path)
		return "deleted " + in.Path, err
	case "rename":
		if !ValidNotePath(in.NewPath) {
			return refused("new_path looks like %sname.md", notePrefix)
		}
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM memory_notes WHERE path = ?)`, in.NewPath).Scan(&taken); err != nil {
			return "", err
		}
		if taken {
			return refused("%s exists", in.NewPath)
		}
		_, err := tx.ExecContext(ctx, `UPDATE memory_notes SET path = ?, updated_at_unix_ms = ? WHERE path = ?`, in.NewPath, now, in.Path)
		return "renamed to " + in.NewPath, err
	}
	return refused("unknown command %q", in.Command)
}
