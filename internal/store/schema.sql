CREATE TABLE settings (
  key TEXT PRIMARY KEY CHECK (length(key) BETWEEN 1 AND 64),
  value TEXT NOT NULL,
  updated_at_unix_ms INTEGER NOT NULL CHECK (updated_at_unix_ms >= 0)
) STRICT;

CREATE TABLE credentials (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 64),
  allowed_host TEXT NOT NULL CHECK (length(allowed_host) BETWEEN 1 AND 253),
  ciphertext BLOB NOT NULL CHECK (length(ciphertext) >= 16),
  nonce BLOB NOT NULL CHECK (length(nonce) = 12),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;

CREATE TABLE schedules (
  id INTEGER PRIMARY KEY,
  goal TEXT NOT NULL CHECK (length(goal) >= 1),
  cap_usd_micros INTEGER NOT NULL CHECK (cap_usd_micros >= 0),
  cron TEXT NOT NULL CHECK (length(cron) BETWEEN 1 AND 128),
  time_zone TEXT NOT NULL CHECK (length(time_zone) BETWEEN 1 AND 64),
  next_run_at_unix_ms INTEGER NOT NULL CHECK (next_run_at_unix_ms >= 0),
  missed_run_policy TEXT NOT NULL CHECK (missed_run_policy IN ('catch_up_once', 'skip')),
  catch_up_window_ms INTEGER NOT NULL CHECK (catch_up_window_ms >= 0),
  enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
  skipped_count INTEGER NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
  last_skipped_at_unix_ms INTEGER CHECK (last_skipped_at_unix_ms IS NULL OR last_skipped_at_unix_ms >= 0),
  paused_at_unix_ms INTEGER CHECK (paused_at_unix_ms IS NULL OR paused_at_unix_ms >= 0),
  failure_count_from_unix_ms INTEGER NOT NULL DEFAULT 0 CHECK (failure_count_from_unix_ms >= 0),
  watch_url TEXT CHECK (watch_url IS NULL OR length(watch_url) BETWEEN 1 AND 2048),
  watch_hash TEXT CHECK (watch_hash IS NULL OR length(watch_hash) = 64),
  lease_owner TEXT CHECK (lease_owner IS NULL OR length(lease_owner) BETWEEN 1 AND 64),
  lease_expires_at_unix_ms INTEGER CHECK (lease_expires_at_unix_ms IS NULL OR lease_expires_at_unix_ms >= 0)
) STRICT;
CREATE INDEX schedules_due ON schedules (next_run_at_unix_ms) WHERE enabled = 1;

CREATE TABLE tasks (
  id INTEGER PRIMARY KEY,
  schedule_id INTEGER REFERENCES schedules(id) ON DELETE SET NULL,
  goal TEXT NOT NULL CHECK (length(goal) >= 1),
  status TEXT NOT NULL CHECK (status IN ('open', 'done', 'budget_exceeded', 'cancelled')),
  cap_usd_micros INTEGER NOT NULL CHECK (cap_usd_micros >= 0),
  spent_usd_micros INTEGER NOT NULL DEFAULT 0 CHECK (spent_usd_micros >= 0),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;

CREATE TABLE messages (
  id INTEGER PRIMARY KEY,
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  role TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool')),
  body TEXT NOT NULL,
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;

CREATE TABLE runs (
  id INTEGER PRIMARY KEY,
  task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  state TEXT NOT NULL CHECK (state IN (
    'queued', 'running', 'awaiting_approval', 'succeeded', 'failed',
    'interrupted', 'expired', 'budget_exceeded', 'cancelled')),
  fence_token INTEGER NOT NULL DEFAULT 0 CHECK (fence_token >= 0),
  lease_owner TEXT CHECK (lease_owner IS NULL OR length(lease_owner) BETWEEN 1 AND 64),
  lease_expires_at_unix_ms INTEGER CHECK (lease_expires_at_unix_ms IS NULL OR lease_expires_at_unix_ms >= 0),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;

CREATE TABLE run_events (
  id INTEGER PRIMARY KEY,
  run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  seq INTEGER NOT NULL CHECK (seq >= 1),
  kind TEXT NOT NULL CHECK (length(kind) BETWEEN 1 AND 64),
  payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0),
  UNIQUE (run_id, seq)
) STRICT;

CREATE TABLE approvals (
  id INTEGER PRIMARY KEY,
  run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  tool_name TEXT NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 64),
  args_json TEXT NOT NULL CHECK (json_valid(args_json)),
  args_sha256 TEXT NOT NULL CHECK (length(args_sha256) = 64 AND args_sha256 NOT GLOB '*[^0-9a-f]*'),
  status TEXT NOT NULL CHECK (status IN ('pending', 'approved', 'denied', 'expired', 'executed')),
  expires_at_unix_ms INTEGER NOT NULL CHECK (expires_at_unix_ms >= 0),
  decided_at_unix_ms INTEGER CHECK (decided_at_unix_ms IS NULL OR decided_at_unix_ms >= 0),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;
CREATE INDEX approvals_pending ON approvals (status, expires_at_unix_ms) WHERE status = 'pending';

CREATE TABLE memory_notes (
  id INTEGER PRIMARY KEY,
  path TEXT NOT NULL UNIQUE CHECK (path LIKE '/memories/%'),
  body TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT 'owner' CHECK (length(source) >= 1),
  updated_at_unix_ms INTEGER NOT NULL CHECK (updated_at_unix_ms >= 0)
) STRICT;

CREATE VIRTUAL TABLE memory_fts USING fts5(
  path, body,
  content = 'memory_notes',
  content_rowid = 'id',
  tokenize = 'porter unicode61'
);

CREATE TRIGGER memory_notes_ai AFTER INSERT ON memory_notes BEGIN
  INSERT INTO memory_fts (rowid, path, body) VALUES (new.id, new.path, new.body);
END;

CREATE TRIGGER memory_notes_ad AFTER DELETE ON memory_notes BEGIN
  INSERT INTO memory_fts (memory_fts, rowid, path, body) VALUES ('delete', old.id, old.path, old.body);
END;

CREATE TRIGGER memory_notes_au AFTER UPDATE ON memory_notes BEGIN
  INSERT INTO memory_fts (memory_fts, rowid, path, body) VALUES ('delete', old.id, old.path, old.body);
  INSERT INTO memory_fts (rowid, path, body) VALUES (new.id, new.path, new.body);
END;

CREATE TABLE usage_calls (
  id INTEGER PRIMARY KEY,
  run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  provider TEXT NOT NULL CHECK (length(provider) BETWEEN 1 AND 32),
  model TEXT NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
  input_tokens INTEGER NOT NULL CHECK (input_tokens >= 0),
  cache_read_tokens INTEGER NOT NULL CHECK (cache_read_tokens >= 0),
  cache_write_tokens INTEGER NOT NULL CHECK (cache_write_tokens >= 0),
  output_tokens INTEGER NOT NULL CHECK (output_tokens >= 0),
  reserved_usd_micros INTEGER NOT NULL CHECK (reserved_usd_micros >= 0),
  cost_usd_micros INTEGER NOT NULL CHECK (cost_usd_micros >= 0),
  created_at_unix_ms INTEGER NOT NULL CHECK (created_at_unix_ms >= 0)
) STRICT;
CREATE INDEX usage_calls_month ON usage_calls (created_at_unix_ms);

CREATE TABLE telegram_state (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  update_offset INTEGER NOT NULL DEFAULT 0 CHECK (update_offset >= 0),
  allowed_chat_id INTEGER NOT NULL
) STRICT;
