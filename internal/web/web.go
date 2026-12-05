package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/rickdaalhuizen/xot/internal/outlook"
	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/telegram"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

//go:embed static
var staticFiles embed.FS

const (
	cookieName          = "xot_token"
	cookieMaxAgeSeconds = 365 * 24 * 60 * 60
	tokenHashSetting    = "auth_token_sha256"
	tokenBytes          = 32
	threadLimit         = 100
)

// New returns the login token only on the start that creates it. Later starts return "".
func New(ctx context.Context, db *store.DB, v *vault.Vault, engine *run.Engine, mail *outlook.Service, noAuth bool) (http.Handler, string, error) {
	token := ""
	tokenHash, err := db.Setting(ctx, tokenHashSetting)
	if errors.Is(err, sql.ErrNoRows) {
		secret := make([]byte, tokenBytes)
		rand.Read(secret)
		token = hex.EncodeToString(secret)
		tokenHash = hashToken(token)
		err = db.SetSetting(ctx, tokenHashSetting, tokenHash)
	}
	if err != nil {
		return nil, "", err
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, "", err
	}

	api := http.NewServeMux()
	api.HandleFunc("GET /api/messages", listMessages(db))
	api.HandleFunc("POST /api/messages", postMessage(engine))
	api.HandleFunc("POST /api/messages/clear", clearMessages(db))
	api.HandleFunc("GET /api/runs/{id}/events", streamEvents(engine))
	api.HandleFunc("POST /api/runs/{id}/cancel", cancelRun(engine))
	api.HandleFunc("GET /api/approvals", listApprovals(engine))
	api.HandleFunc("POST /api/approvals/{id}/decision", decideApproval(engine))
	api.HandleFunc("GET /api/schedules", listSchedules(db))
	api.HandleFunc("POST /api/schedules/{id}/run", runSchedule(engine))
	api.HandleFunc("POST /api/schedules/{id}/resume", resumeSchedule(engine))
	api.HandleFunc("POST /api/schedules/{id}/cancel", cancelSchedule(db))
	api.HandleFunc("GET /api/memory", listMemory(db))
	api.HandleFunc("POST /api/memory", saveMemory(db))
	api.HandleFunc("POST /api/memory/{id}/delete", deleteMemory(db))
	api.HandleFunc("GET /api/stats", stats(db))
	api.HandleFunc("GET /api/settings", getSettings(db))
	api.HandleFunc("PUT /api/settings/{key}", putSetting(db))
	api.HandleFunc("PUT /api/credentials/{name}", putCredential(db, v))
	api.HandleFunc("GET /api/outlook", outlookStatus(mail))
	api.HandleFunc("POST /api/outlook/connect", outlookConnect(mail))

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(static))
	mux.HandleFunc("GET /status", status(db))
	mux.HandleFunc("POST /api/login", login(tokenHash))
	if noAuth {
		mux.Handle("/api/", api)
	} else {
		mux.Handle("/api/", requireCookie(tokenHash, api))
	}
	return mux, token, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func tokenMatches(tokenHash, token string) bool {
	return subtle.ConstantTimeCompare([]byte(hashToken(token)), []byte(tokenHash)) == 1
}

func requireCookie(tokenHash string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(cookieName)
		if err != nil || !tokenMatches(tokenHash, cookie.Value) {
			http.Error(w, "not logged in", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func login(tokenHash string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := decode[struct {
			Token string `json:"token"`
		}](w, r)
		if !ok {
			return
		}
		if !tokenMatches(tokenHash, body.Token) {
			http.Error(w, "wrong token", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    body.Token,
			Path:     "/",
			MaxAge:   cookieMaxAgeSeconds,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		w.WriteHeader(http.StatusNoContent)
	}
}

func status(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var sqliteVersion, journalMode string
		var schemaVersion int
		if err := db.Read.QueryRowContext(r.Context(), `SELECT sqlite_version(),
			(SELECT user_version FROM pragma_user_version),
			(SELECT journal_mode FROM pragma_journal_mode)`).Scan(&sqliteVersion, &schemaVersion, &journalMode); err != nil {
			fail(w, err)
			return
		}
		fmt.Fprintf(w, "xot is running\nsqlite: %s\nschema_version: %d\njournal_mode: %s\n",
			sqliteVersion, schemaVersion, journalMode)
	}
}

type message struct {
	Role  string `json:"role"`
	Body  string `json:"body"`
	RunID int64  `json:"run_id"`
}

func listMessages(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Read.QueryContext(r.Context(), `SELECT role, body, run_id FROM (
				SELECT m.task_id, m.id, m.role, m.body,
					(SELECT MAX(r.id) FROM runs r WHERE r.task_id = m.task_id) AS run_id
				FROM messages m ORDER BY m.task_id DESC, m.id DESC LIMIT ?)
			ORDER BY task_id, id`, threadLimit)
		if err != nil {
			fail(w, err)
			return
		}
		defer rows.Close()
		thread := []message{}
		for rows.Next() {
			var m message
			if err := rows.Scan(&m.Role, &m.Body, &m.RunID); err != nil {
				fail(w, err)
				return
			}
			thread = append(thread, m)
		}
		if err := rows.Err(); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, thread)
	}
}

func postMessage(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := decode[struct {
			Body string `json:"body"`
		}](w, r)
		if !ok {
			return
		}
		if body.Body == "" {
			http.Error(w, "body is empty", http.StatusBadRequest)
			return
		}
		runID, err := engine.Submit(r.Context(), body.Body)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]int64{"run_id": runID})
	}
}

func clearMessages(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tx, err := db.Write.BeginTx(r.Context(), nil)
		if err != nil {
			fail(w, err)
			return
		}
		defer tx.Rollback()
		var active int
		if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM runs WHERE state IN ('queued', 'running', 'awaiting_approval')`).Scan(&active); err != nil {
			fail(w, err)
			return
		}
		if active > 0 {
			http.Error(w, "a run is active", http.StatusConflict)
			return
		}
		for _, table := range []string{"messages", "run_events", "approvals"} {
			if _, err := tx.ExecContext(r.Context(), `DELETE FROM `+table); err != nil {
				fail(w, err)
				return
			}
		}
		if err := tx.Commit(); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func streamEvents(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "run id is not a number", http.StatusBadRequest)
			return
		}
		var afterSeq int64
		if last := r.Header.Get("Last-Event-ID"); last != "" {
			if afterSeq, err = strconv.ParseInt(last, 10, 64); err != nil {
				http.Error(w, "Last-Event-ID is not a number", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		response := http.NewResponseController(w)
		for streaming := false; ; streaming = true {
			changed := engine.Changed()
			events, state, err := engine.Events(r.Context(), runID, afterSeq)
			switch {
			case err == nil:
			case streaming:
				log.Printf("web: events of run %d: %v", runID, err)
				return
			case errors.Is(err, run.ErrNotFound):
				http.NotFound(w, r)
				return
			default:
				fail(w, err)
				return
			}
			for _, event := range events {
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Kind, event.Payload)
				afterSeq = event.Seq
			}
			if err := response.Flush(); err != nil {
				return
			}
			if state.Terminal() {
				return
			}
			select {
			case <-changed:
			case <-r.Context().Done():
				return
			}
		}
	}
}

func cancelRun(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		runID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "run id is not a number", http.StatusBadRequest)
			return
		}
		switch err := engine.Cancel(r.Context(), runID); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, run.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, run.ErrFinished):
			http.Error(w, "the run already ended", http.StatusConflict)
		default:
			fail(w, err)
		}
	}
}

func listApprovals(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		approvals, err := engine.Pending(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(approvals)
	}
}

func decideApproval(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		approvalID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "approval id is not a number", http.StatusBadRequest)
			return
		}
		var body struct {
			Decision string `json:"decision"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil || (body.Decision != "approve" && body.Decision != "deny") {
			http.Error(w, `decision must be "approve" or "deny"`, http.StatusBadRequest)
			return
		}
		switch err := engine.Decide(r.Context(), approvalID, body.Decision == "approve"); {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, run.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, run.ErrNotPending):
			http.Error(w, "the approval was already decided or has expired", http.StatusConflict)
		default:
			fail(w, err)
		}
	}
}

func getSettings(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		settings := map[string]string{}
		for key := range run.DefaultSettings {
			value, err := db.Setting(r.Context(), key)
			if err != nil {
				fail(w, err)
				return
			}
			settings[key] = value
		}
		writeJSON(w, settings)
	}
}

func putSetting(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		if _, editable := run.DefaultSettings[key]; !editable {
			http.NotFound(w, r)
			return
		}
		body, ok := decode[struct {
			Value string `json:"value"`
		}](w, r)
		if !ok {
			return
		}
		if key == telegram.ChatSetting && body.Value != "" {
			if id, err := strconv.ParseInt(body.Value, 10, 64); err != nil || id == 0 {
				http.Error(w, "the chat id is a non-zero whole number", http.StatusBadRequest)
				return
			}
		}
		if err := db.SetSetting(r.Context(), key, body.Value); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func putCredential(db *store.DB, v *vault.Vault) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := decode[struct {
			AllowedHost string `json:"allowed_host"`
			Secret      string `json:"secret"`
		}](w, r)
		if !ok {
			return
		}
		if body.AllowedHost == "" || body.Secret == "" {
			http.Error(w, "allowed_host and secret are required", http.StatusBadRequest)
			return
		}
		nonce, ciphertext := v.Seal([]byte(body.Secret))
		if _, err := db.Write.ExecContext(r.Context(), `INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET allowed_host = excluded.allowed_host,
				ciphertext = excluded.ciphertext, nonce = excluded.nonce`,
			r.PathValue("name"), body.AllowedHost, ciphertext, nonce, time.Now().UnixMilli()); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func outlookStatus(mail *outlook.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st, err := mail.Status(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, st)
	}
}

func outlookConnect(mail *outlook.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st, err := mail.Start(r.Context())
		switch {
		case err == nil:
			writeJSON(w, st)
		case errors.Is(err, outlook.ErrPending):
			http.Error(w, "a sign-in is already pending", http.StatusConflict)
		case errors.Is(err, outlook.ErrNoClientID):
			http.Error(w, "set outlook_client_id in settings first", http.StatusBadRequest)
		default:
			fail(w, err)
		}
	}
}

func decode[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var body T
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return body, false
	}
	return body, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("web: writing a response: %v", err)
	}
}

func fail(w http.ResponseWriter, err error) {
	log.Printf("web: %v", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
