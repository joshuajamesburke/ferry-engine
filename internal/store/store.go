// Package store is the engine's local database: conversations, messages and a
// little sync state, in SQLite. Each row keeps the app-facing JSON (model.*)
// next to the raw Google protobuf, so a later engine version can re-convert old
// rows without re-downloading them. The protobuf also carries the media
// decryption keys.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"

	"androidmessenger/engine/internal/model"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db *sql.DB
}

const schemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS conversations (
	id                  TEXT PRIMARY KEY,
	last_ts             INTEGER NOT NULL DEFAULT 0,
	archived            INTEGER NOT NULL DEFAULT 0,
	json                TEXT NOT NULL,
	raw                 BLOB,
	latest_message_id   TEXT NOT NULL DEFAULT '',
	default_outgoing_id TEXT NOT NULL DEFAULT '',
	messages_synced_ts  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS conversations_by_time ON conversations(archived, last_ts DESC);

CREATE TABLE IF NOT EXISTS messages (
	id              TEXT PRIMARY KEY,
	tmp_id          TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL,
	ts              INTEGER NOT NULL,
	text            TEXT NOT NULL DEFAULT '',
	json            TEXT NOT NULL,
	raw             BLOB
);
CREATE INDEX IF NOT EXISTS messages_by_conversation ON messages(conversation_id, ts);
CREATE INDEX IF NOT EXISTS messages_by_tmp_id ON messages(tmp_id) WHERE tmp_id != '';

-- Outgoing messages the app asked us to send, kept so a failed send can be retried.
CREATE TABLE IF NOT EXISTS pending_sends (
	tmp_id          TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	request         BLOB NOT NULL,
	created_ts      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
	key   TEXT PRIMARY KEY,
	value BLOB
);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One connection: SQLite serializes writes anyway, and this keeps reads
	// consistent with the writes that just happened.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Versions before 0.4.1 stored conversations and messages that came without
	// an ID, all under the same empty one. They're fetched again properly.
	if _, err := db.Exec(`
		DELETE FROM messages WHERE id = '' OR conversation_id = '';
		DELETE FROM conversations WHERE id = '';`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("remove rows without an ID: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// ---- Conversations ----------------------------------------------------------

func (s *Store) UpsertConversation(ctx context.Context, c model.Conversation, raw []byte) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO conversations (id, last_ts, archived, json, raw, latest_message_id, default_outgoing_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			last_ts = excluded.last_ts,
			archived = excluded.archived,
			json = excluded.json,
			raw = COALESCE(excluded.raw, conversations.raw),
			latest_message_id = CASE WHEN excluded.latest_message_id != '' THEN excluded.latest_message_id ELSE conversations.latest_message_id END,
			default_outgoing_id = CASE WHEN excluded.default_outgoing_id != '' THEN excluded.default_outgoing_id ELSE conversations.default_outgoing_id END`,
		c.ID, c.LastTS, boolInt(c.Archived), string(data), raw, c.LatestMessageID, c.DefaultOutgoingID)
	return err
}

// GetConversation returns the conversation and its raw protobuf (may be nil).
func (s *Store) GetConversation(ctx context.Context, id string) (model.Conversation, []byte, error) {
	var c model.Conversation
	var data string
	var raw []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT json, raw, latest_message_id, default_outgoing_id FROM conversations WHERE id = ?`, id).
		Scan(&data, &raw, &c.LatestMessageID, &c.DefaultOutgoingID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil, ErrNotFound
	} else if err != nil {
		return c, nil, err
	}
	latest, outgoing := c.LatestMessageID, c.DefaultOutgoingID
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		return c, nil, err
	}
	c.LatestMessageID, c.DefaultOutgoingID = latest, outgoing
	return c, raw, nil
}

func (s *Store) ListConversations(ctx context.Context, limit int) ([]model.Conversation, error) {
	return s.listConversations(ctx,
		`SELECT json FROM conversations WHERE archived = 0 ORDER BY last_ts DESC LIMIT ?`, limit)
}

// ListFolder lists the conversations in a folder (model.FolderSpam or
// model.FolderDeleted), newest first.
func (s *Store) ListFolder(ctx context.Context, folder string, limit int) ([]model.Conversation, error) {
	return s.listConversations(ctx, `SELECT json FROM conversations
		WHERE archived = 1 AND json_extract(json, '$.folder') = ? ORDER BY last_ts DESC LIMIT ?`, folder, limit)
}

func (s *Store) listConversations(ctx context.Context, query string, args ...any) ([]model.Conversation, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Conversation{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var c model.Conversation
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MessagesSyncedTS is the conversation's last_ts as of our last fetch of its
// recent messages. If it's behind the current last_ts, there may be new
// messages to fetch.
func (s *Store) MessagesSyncedTS(ctx context.Context, convID string) (int64, error) {
	var ts int64
	err := s.db.QueryRowContext(ctx, `SELECT messages_synced_ts FROM conversations WHERE id = ?`, convID).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ts, err
}

func (s *Store) SetMessagesSyncedTS(ctx context.Context, convID string, ts int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE conversations SET messages_synced_ts = ? WHERE id = ?`, ts, convID)
	return err
}

// ---- Messages ---------------------------------------------------------------

// UpsertMessage stores a message. If it carries a tmp_id and a different real
// id, any pending row stored under the tmp_id is replaced.
func (s *Store) UpsertMessage(ctx context.Context, m model.Message, raw []byte) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if m.TmpID != "" && m.TmpID != m.ID {
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, m.TmpID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO messages (id, tmp_id, conversation_id, ts, text, json, raw)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			tmp_id = CASE WHEN excluded.tmp_id != '' THEN excluded.tmp_id ELSE messages.tmp_id END,
			conversation_id = excluded.conversation_id,
			ts = excluded.ts,
			text = excluded.text,
			json = excluded.json,
			raw = COALESCE(excluded.raw, messages.raw)`,
		m.ID, m.TmpID, m.ConversationID, m.TS, m.Text, string(data), raw)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetMessage(ctx context.Context, id string) (model.Message, []byte, error) {
	var m model.Message
	var data string
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT json, raw FROM messages WHERE id = ?`, id).Scan(&data, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil, ErrNotFound
	} else if err != nil {
		return m, nil, err
	}
	return m, raw, json.Unmarshal([]byte(data), &m)
}

// GetMessageByTmpID finds a message by the tmp_id we gave it when sending.
func (s *Store) GetMessageByTmpID(ctx context.Context, tmpID string) (model.Message, error) {
	var m model.Message
	var data string
	err := s.db.QueryRowContext(ctx,
		`SELECT json FROM messages WHERE tmp_id = ? OR id = ? ORDER BY ts DESC LIMIT 1`, tmpID, tmpID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	} else if err != nil {
		return m, err
	}
	return m, json.Unmarshal([]byte(data), &m)
}

// ListMessages returns up to limit messages older than beforeTS (0 = newest),
// oldest first, and whether older ones exist locally.
func (s *Store) ListMessages(ctx context.Context, convID string, beforeTS int64, limit int) ([]model.Message, bool, error) {
	if beforeTS <= 0 {
		beforeTS = 1<<63 - 1
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT json FROM messages WHERE conversation_id = ? AND ts < ?
		ORDER BY ts DESC LIMIT ?`, convID, beforeTS, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []model.Message{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, false, err
		}
		var m model.Message
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return nil, false, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	// Reverse to oldest first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, hasMore, nil
}

// OldestMessage returns the id and timestamp (ms) of the oldest stored message
// in a conversation that came from the phone (not a pending send).
func (s *Store) OldestMessage(ctx context.Context, convID string) (string, int64, error) {
	var id string
	var ts int64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, ts FROM messages WHERE conversation_id = ? AND id != tmp_id
		ORDER BY ts ASC LIMIT 1`, convID).Scan(&id, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrNotFound
	}
	return id, ts, err
}

func (s *Store) CountMessages(ctx context.Context, convID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, convID).Scan(&n)
	return n, err
}

// DeleteMessage removes a message and returns its conversation id.
func (s *Store) DeleteMessage(ctx context.Context, id string) (string, error) {
	var convID string
	err := s.db.QueryRowContext(ctx, `DELETE FROM messages WHERE id = ? RETURNING conversation_id`, id).Scan(&convID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return convID, err
}

// SearchMessages does a simple case-insensitive substring search, newest first.
func (s *Store) SearchMessages(ctx context.Context, query string, limit int) ([]model.Message, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []model.Message{}, nil
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
	rows, err := s.db.QueryContext(ctx, `
		SELECT json FROM messages WHERE text LIKE ? ESCAPE '\'
		ORDER BY ts DESC LIMIT ?`, "%"+escaped+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Message{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var m model.Message
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---- Pending sends ----------------------------------------------------------

func (s *Store) SavePendingSend(ctx context.Context, tmpID, convID string, request []byte, createdTS int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO pending_sends (tmp_id, conversation_id, request, created_ts) VALUES (?, ?, ?, ?)`,
		tmpID, convID, request, createdTS)
	return err
}

func (s *Store) GetPendingSend(ctx context.Context, tmpID string) (convID string, request []byte, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT conversation_id, request FROM pending_sends WHERE tmp_id = ?`, tmpID).Scan(&convID, &request)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

func (s *Store) DeletePendingSend(ctx context.Context, tmpID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pending_sends WHERE tmp_id = ?`, tmpID)
	return err
}

// ---- Key/value ----------------------------------------------------------------

func (s *Store) GetKV(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

func (s *Store) SetKV(ctx context.Context, key string, value []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO kv (key, value) VALUES (?, ?)`, key, value)
	return err
}

// Reset deletes everything, for unpairing. VACUUM rewrites the file, so the
// deleted messages don't linger in its free pages.
func (s *Store) Reset(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM messages; DELETE FROM conversations; DELETE FROM pending_sends; DELETE FROM kv;`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `VACUUM`)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
