package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/mmionya/nyande-bot/resources"
)

const (
	MaxContentRunes = 500
	// MaxPinnedPerScope bounds facts that are always added to the prompt.
	MaxPinnedPerScope = 5
	MaxTTLDays        = 365
	DefaultTTL        = 7 * 24 * time.Hour
	// ChatScope is the user ID of memories shared by everyone in a chat.
	ChatScope int64 = 0
)

// Kind controls how a memory is recalled: pinned memories are always present,
// facts are recalled by relevance, and temporary memories expire.
type Kind string

const (
	KindFact      Kind = "fact"
	KindPinned    Kind = "pinned"
	KindTemporary Kind = "temporary"
)

// ParseKind accepts an empty value as "keep/default" and reports invalid kinds.
func ParseKind(value string) (Kind, bool) {
	switch kind := Kind(strings.ToLower(strings.TrimSpace(value))); kind {
	case "", KindFact, KindPinned, KindTemporary:
		return kind, true
	default:
		return "", false
	}
}

var (
	ErrEmpty       = errors.New(resources.Get("memory.error.is_empty"))
	ErrTooLong     = errors.New(resources.Get("memory.error.is_too_long"))
	ErrSensitive   = errors.New(resources.Get("memory.error.appears_to_contain_sensitive_data"))
	ErrPinnedLimit = errors.New(resources.Get("memory.error.pinned_limit"))
	ErrNotFound    = errors.New(resources.Get("memory.error.not_found"))

	telegramTokenPattern = regexp.MustCompile(`\b[0-9]{8,12}:[A-Za-z0-9_-]{30,}\b`)
	secretTokenPattern   = regexp.MustCompile(`(?i)\b(?:sk|rk|pk)_[a-z0-9_-]{16,}\b|\bsk-[a-z0-9_-]{16,}\b`)
	passwordPattern      = regexp.MustCompile(`(?i)(?:password|passwd|парол[ьяюе]?|токен|secret|api[_ -]?key)\s*(?:is|это|=|:|-)?\s*\S+`)
)

type Memory struct {
	ID         int64
	ChatID     int64
	UserID     int64 // ChatScope for memories shared by the whole chat.
	AddedBy    int64
	UserName   string
	Content    string
	Kind       Kind
	ExpiresAt  time.Time // Zero when the memory never expires.
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastUsedAt time.Time
	UseCount   int64
}

// Shared reports whether the memory belongs to the chat rather than one user.
func (m Memory) Shared() bool { return m.UserID == ChatScope }

// Entry describes a memory to save. TTL is used only by temporary memories.
type Entry struct {
	ChatID   int64
	UserID   int64
	AddedBy  int64
	UserName string
	Content  string
	Kind     Kind
	TTL      time.Duration
}

// Change describes an update. Empty Content or Kind keeps the current value.
type Change struct {
	Content string
	Kind    Kind
	TTL     time.Duration
}

type Store struct {
	db          *sql.DB
	maxPerScope int
	now         func() time.Time
}

const columns = `id, chat_id, user_id, added_by, user_name, content, kind, expires_at, created_at, updated_at, last_used_at, use_count`

func prefixedColumns(prefix string) string {
	fields := strings.Split(columns, ", ")
	for index, field := range fields {
		fields[index] = prefix + field
	}
	return strings.Join(fields, ", ")
}

const active = `(expires_at IS NULL OR expires_at > ?)`

func Open(path string, maxPerScope int) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New(resources.Get("memory.error.database_path_is_empty"))
	}
	if maxPerScope < 1 {
		maxPerScope = 100
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf(resources.Get("memory.error.create_memory_directory"), err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf(resources.Get("memory.error.open_memory_database"), err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db, maxPerScope: maxPerScope, now: time.Now}
	if err := store.initialize(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) initialize() error {
	fail := func(err error) error {
		return fmt.Errorf(resources.Get("memory.error.initialize_memory_database"), err)
	}
	for _, statement := range []string{
		`PRAGMA journal_mode = WAL`,
		`PRAGMA busy_timeout = 5000`,
		`CREATE TABLE IF NOT EXISTS memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL,
			user_name TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL COLLATE NOCASE,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			added_by INTEGER NOT NULL DEFAULT 0,
			kind TEXT NOT NULL DEFAULT 'fact',
			expires_at INTEGER,
			last_used_at INTEGER NOT NULL DEFAULT 0,
			use_count INTEGER NOT NULL DEFAULT 0,
			UNIQUE(chat_id, user_id, content)
		)`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return fail(err)
		}
	}
	// Databases created by older versions lack the newer columns.
	for _, column := range []struct{ name, definition string }{
		{"added_by", `INTEGER NOT NULL DEFAULT 0`},
		{"kind", `TEXT NOT NULL DEFAULT 'fact'`},
		{"expires_at", `INTEGER`},
		{"last_used_at", `INTEGER NOT NULL DEFAULT 0`},
		{"use_count", `INTEGER NOT NULL DEFAULT 0`},
	} {
		var exists bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('memories') WHERE name = ?)`, column.name).Scan(&exists); err != nil {
			return fail(err)
		}
		if exists {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE memories ADD COLUMN ` + column.name + ` ` + column.definition); err != nil {
			return fail(err)
		}
		if column.name == "added_by" {
			if _, err := s.db.Exec(`UPDATE memories SET added_by = user_id`); err != nil {
				return fail(err)
			}
		}
	}
	for _, statement := range []string{
		`CREATE INDEX IF NOT EXISTS memories_scope_updated
			ON memories(chat_id, user_id, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS memories_expires
			ON memories(expires_at) WHERE expires_at IS NOT NULL`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
			content,
			content='memories',
			content_rowid='id',
			tokenize='unicode61 remove_diacritics 2'
		)`,
		`CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
			INSERT INTO memories_fts(rowid, content) VALUES (new.id, new.content);
		END`,
		`CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
			INSERT INTO memories_fts(memories_fts, rowid, content) VALUES ('delete', old.id, old.content);
		END`,
		`CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE OF content ON memories BEGIN
			INSERT INTO memories_fts(memories_fts, rowid, content) VALUES ('delete', old.id, old.content);
			INSERT INTO memories_fts(rowid, content) VALUES (new.id, new.content);
		END`,
		`INSERT INTO memories_fts(memories_fts) VALUES ('rebuild')`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			return fail(err)
		}
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Remember saves an ordinary personal fact.
func (s *Store) Remember(ctx context.Context, chatID, userID int64, userName, content string) (Memory, bool, error) {
	return s.Save(ctx, Entry{ChatID: chatID, UserID: userID, AddedBy: userID, UserName: userName, Content: content})
}

// Save creates a memory or refreshes an identical one in the same scope.
// Refreshing an existing pinned memory as an ordinary fact keeps it pinned.
func (s *Store) Save(ctx context.Context, entry Entry) (Memory, bool, error) {
	content, err := validContent(entry.Content)
	if err != nil {
		return Memory{}, false, err
	}
	kind := entry.Kind
	if kind == "" {
		kind = KindFact
	}
	if _, ok := ParseKind(string(kind)); !ok {
		kind = KindFact
	}
	now := s.now().UTC()
	expires := expiry(kind, entry.TTL, now, sql.NullInt64{})
	userName := strings.TrimSpace(entry.UserName)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteExpired(ctx, tx, now); err != nil {
		return Memory{}, false, err
	}
	if kind == KindPinned {
		if err := checkPinnedLimit(ctx, tx, entry.ChatID, entry.UserID, `content != ?`, content); err != nil {
			return Memory{}, false, err
		}
	}
	result, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO memories(chat_id, user_id, added_by, user_name, content, kind, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.ChatID, entry.UserID, entry.AddedBy, userName, content, string(kind), expires, now.Unix(), now.Unix())
	if err != nil {
		return Memory{}, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return Memory{}, false, err
	}
	created := rows > 0
	if !created {
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories SET user_name = ?, updated_at = ?,
				expires_at = CASE WHEN kind = 'pinned' AND ? = 'fact' THEN NULL ELSE ? END,
				kind = CASE WHEN kind = 'pinned' AND ? = 'fact' THEN 'pinned' ELSE ? END
			WHERE chat_id = ? AND user_id = ? AND content = ?`,
			userName, now.Unix(), string(kind), expires, string(kind), string(kind),
			entry.ChatID, entry.UserID, content); err != nil {
			return Memory{}, false, err
		}
	}
	if err := s.prune(ctx, tx, entry.ChatID, entry.UserID); err != nil {
		return Memory{}, false, err
	}
	memory, err := scanOne(tx.QueryRowContext(ctx, `SELECT `+columns+`
		FROM memories WHERE chat_id = ? AND user_id = ? AND content = ?`, entry.ChatID, entry.UserID, content))
	if err != nil {
		return Memory{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Memory{}, false, err
	}
	return memory, created, nil
}

// Update changes one memory in the given scope. Rewriting it to the text of
// another memory in the same scope merges the two.
func (s *Store) Update(ctx context.Context, chatID, userID, memoryID int64, change Change) (Memory, error) {
	now := s.now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteExpired(ctx, tx, now); err != nil {
		return Memory{}, err
	}
	current, err := scanOne(tx.QueryRowContext(ctx, `SELECT `+columns+`
		FROM memories WHERE id = ? AND chat_id = ? AND user_id = ?`, memoryID, chatID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, err
	}
	content := current.Content
	if strings.TrimSpace(change.Content) != "" {
		if content, err = validContent(change.Content); err != nil {
			return Memory{}, err
		}
	}
	kind := current.Kind
	if change.Kind != "" {
		if _, ok := ParseKind(string(change.Kind)); !ok {
			return Memory{}, fmt.Errorf("invalid memory kind %q", change.Kind)
		}
		kind = change.Kind
	}
	if kind == KindPinned && current.Kind != KindPinned {
		if err := checkPinnedLimit(ctx, tx, chatID, userID, `id != ?`, memoryID); err != nil {
			return Memory{}, err
		}
	}
	var previous sql.NullInt64
	if current.Kind == KindTemporary && !current.ExpiresAt.IsZero() {
		previous = sql.NullInt64{Int64: current.ExpiresAt.Unix(), Valid: true}
	}
	expires := expiry(kind, change.TTL, now, previous)
	if _, err := tx.ExecContext(ctx, `DELETE FROM memories
		WHERE chat_id = ? AND user_id = ? AND content = ? AND id != ?`, chatID, userID, content, memoryID); err != nil {
		return Memory{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET content = ?, kind = ?, expires_at = ?, updated_at = ?
		WHERE id = ?`, content, string(kind), expires, now.Unix(), memoryID); err != nil {
		return Memory{}, err
	}
	updated, err := scanOne(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM memories WHERE id = ?`, memoryID))
	if err != nil {
		return Memory{}, err
	}
	return updated, tx.Commit()
}

// Get returns an active memory from the chat regardless of its user scope;
// callers must check ownership before acting on shared memories.
func (s *Store) Get(ctx context.Context, chatID, memoryID int64) (Memory, error) {
	memory, err := scanOne(s.db.QueryRowContext(ctx, `SELECT `+columns+`
		FROM memories WHERE id = ? AND chat_id = ? AND `+active, memoryID, chatID, s.now().UTC().Unix()))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	return memory, err
}

// Recall returns every active pinned memory followed by up to limit other
// memories, preferring full-text matches with query and then recent ones.
func (s *Store) Recall(ctx context.Context, chatID, userID int64, query string, limit int) ([]Memory, error) {
	now := s.now().UTC().Unix()
	seen := make(map[int64]bool)
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
		WHERE chat_id = ? AND user_id = ? AND kind = 'pinned' AND `+active+`
		ORDER BY updated_at DESC, id DESC LIMIT ?`, chatID, userID, now, MaxPinnedPerScope)
	if err != nil {
		return nil, err
	}
	result, err := scanRows(rows, nil, seen)
	if err != nil {
		return nil, err
	}
	pinned := len(result)
	if limit > 0 {
		if expression := ftsExpression(query); expression != "" {
			rows, err := s.db.QueryContext(ctx, `SELECT `+prefixedColumns("m.")+`
				FROM memories_fts AS f
				JOIN memories AS m ON m.id = f.rowid
				WHERE memories_fts MATCH ? AND m.chat_id = ? AND m.user_id = ? AND m.kind != 'pinned'
					AND (m.expires_at IS NULL OR m.expires_at > ?)
				ORDER BY bm25(memories_fts), m.updated_at DESC
				LIMIT ?`, expression, chatID, userID, now, limit)
			if err != nil {
				return nil, err
			}
			if result, err = scanRows(rows, result, seen); err != nil {
				return nil, err
			}
		}
		if len(result)-pinned < limit {
			rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
				WHERE chat_id = ? AND user_id = ? AND kind != 'pinned' AND `+active+`
				ORDER BY max(updated_at, last_used_at) DESC, id DESC LIMIT ?`, chatID, userID, now, limit)
			if err != nil {
				return nil, err
			}
			if result, err = scanRows(rows, result, seen); err != nil {
				return nil, err
			}
		}
		if len(result) > pinned+limit {
			result = result[:pinned+limit]
		}
	}
	if err := s.touch(ctx, result[pinned:]); err != nil {
		return nil, err
	}
	return result, nil
}

// Search finds active memories in one scope by full-text match, falling back
// to a substring match so short or partial words still find something.
func (s *Store) Search(ctx context.Context, chatID, userID int64, query string, limit int) ([]Memory, error) {
	if limit < 1 {
		return nil, nil
	}
	now := s.now().UTC().Unix()
	seen := make(map[int64]bool)
	var result []Memory
	if expression := ftsExpression(query); expression != "" {
		rows, err := s.db.QueryContext(ctx, `SELECT `+prefixedColumns("m.")+`
			FROM memories_fts AS f
			JOIN memories AS m ON m.id = f.rowid
			WHERE memories_fts MATCH ? AND m.chat_id = ? AND m.user_id = ?
				AND (m.expires_at IS NULL OR m.expires_at > ?)
			ORDER BY bm25(memories_fts), m.updated_at DESC
			LIMIT ?`, expression, chatID, userID, now, limit)
		if err != nil {
			return nil, err
		}
		if result, err = scanRows(rows, result, seen); err != nil {
			return nil, err
		}
	}
	if needle := normalize(query); len(result) < limit && needle != "" {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(needle)
		rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
			WHERE chat_id = ? AND user_id = ? AND content LIKE ? ESCAPE '\' AND `+active+`
			ORDER BY updated_at DESC, id DESC LIMIT ?`, chatID, userID, "%"+escaped+"%", now, limit)
		if err != nil {
			return nil, err
		}
		if result, err = scanRows(rows, result, seen); err != nil {
			return nil, err
		}
	}
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// List returns active memories with pinned ones first.
func (s *Store) List(ctx context.Context, chatID, userID int64, limit int) ([]Memory, error) {
	if limit < 1 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
		WHERE chat_id = ? AND user_id = ? AND `+active+`
		ORDER BY kind = 'pinned' DESC, updated_at DESC, id DESC LIMIT ?`,
		chatID, userID, s.now().UTC().Unix(), limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, nil, nil)
}

func (s *Store) Forget(ctx context.Context, chatID, userID, memoryID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM memories WHERE id = ? AND chat_id = ? AND user_id = ?`, memoryID, chatID, userID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

func (s *Store) ForgetAll(ctx context.Context, chatID, userID int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM memories WHERE chat_id = ? AND user_id = ?`, chatID, userID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func deleteExpired(ctx context.Context, tx execer, now time.Time) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE expires_at IS NOT NULL AND expires_at <= ?`, now.Unix())
	return err
}

func checkPinnedLimit(ctx context.Context, tx execer, chatID, userID int64, exclude string, argument any) error {
	var pinned int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM memories
		WHERE chat_id = ? AND user_id = ? AND kind = 'pinned' AND `+exclude, chatID, userID, argument).Scan(&pinned); err != nil {
		return err
	}
	if pinned >= MaxPinnedPerScope {
		return ErrPinnedLimit
	}
	return nil
}

// prune keeps pinned memories first and then the most recently used ones.
func (s *Store) prune(ctx context.Context, tx execer, chatID, userID int64) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM memories
		WHERE id IN (
			SELECT id FROM memories
			WHERE chat_id = ? AND user_id = ?
			ORDER BY kind = 'pinned' DESC, max(updated_at, last_used_at) DESC, id DESC
			LIMIT -1 OFFSET ?
		)`, chatID, userID, s.maxPerScope)
	return err
}

func (s *Store) touch(ctx context.Context, memories []Memory) error {
	if len(memories) == 0 {
		return nil
	}
	placeholders := make([]string, len(memories))
	arguments := []any{s.now().UTC().Unix()}
	for index, memory := range memories {
		placeholders[index] = "?"
		arguments = append(arguments, memory.ID)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE memories SET last_used_at = ?, use_count = use_count + 1
		WHERE id IN (`+strings.Join(placeholders, ", ")+`)`, arguments...)
	return err
}

func expiry(kind Kind, ttl time.Duration, now time.Time, previous sql.NullInt64) sql.NullInt64 {
	if kind != KindTemporary {
		return sql.NullInt64{}
	}
	if ttl <= 0 {
		if previous.Valid {
			return previous
		}
		ttl = DefaultTTL
	}
	if maximum := MaxTTLDays * 24 * time.Hour; ttl > maximum {
		ttl = maximum
	}
	return sql.NullInt64{Int64: now.Add(ttl).Unix(), Valid: true}
}

func validContent(value string) (string, error) {
	content := normalize(value)
	switch {
	case content == "":
		return "", ErrEmpty
	case utf8.RuneCountInString(content) > MaxContentRunes:
		return "", ErrTooLong
	case sensitive(content):
		return "", ErrSensitive
	}
	return content, nil
}

type rowScanner interface {
	Scan(...any) error
}

func scanOne(row rowScanner) (Memory, error) {
	var item Memory
	var kind string
	var expiresAt sql.NullInt64
	var createdAt, updatedAt, lastUsedAt int64
	err := row.Scan(&item.ID, &item.ChatID, &item.UserID, &item.AddedBy, &item.UserName, &item.Content,
		&kind, &expiresAt, &createdAt, &updatedAt, &lastUsedAt, &item.UseCount)
	item.Kind = Kind(kind)
	if expiresAt.Valid {
		item.ExpiresAt = time.Unix(expiresAt.Int64, 0).UTC()
	}
	item.CreatedAt = time.Unix(createdAt, 0).UTC()
	item.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	if lastUsedAt > 0 {
		item.LastUsedAt = time.Unix(lastUsedAt, 0).UTC()
	}
	return item, err
}

func scanRows(rows *sql.Rows, target []Memory, seen map[int64]bool) ([]Memory, error) {
	defer rows.Close()
	for rows.Next() {
		item, err := scanOne(rows)
		if err != nil {
			return nil, err
		}
		if seen != nil {
			if seen[item.ID] {
				continue
			}
			seen[item.ID] = true
		}
		target = append(target, item)
	}
	return target, rows.Err()
}

func normalize(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func sensitive(value string) bool {
	return strings.Contains(value, "-----BEGIN PRIVATE KEY-----") ||
		telegramTokenPattern.MatchString(value) || secretTokenPattern.MatchString(value) ||
		passwordPattern.MatchString(value)
}

func ftsExpression(value string) string {
	unique := make(map[string]bool)
	var tokens []string
	for _, field := range strings.FieldsFunc(strings.ToLower(value), func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character)
	}) {
		if utf8.RuneCountInString(field) < 2 || unique[field] {
			continue
		}
		unique[field] = true
		tokens = append(tokens, field)
	}
	sort.SliceStable(tokens, func(left, right int) bool {
		return utf8.RuneCountInString(tokens[left]) > utf8.RuneCountInString(tokens[right])
	})
	if len(tokens) > 8 {
		tokens = tokens[:8]
	}
	for index, token := range tokens {
		tokens[index] = `"` + strings.ReplaceAll(token, `"`, `""`) + `"*`
	}
	return strings.Join(tokens, " OR ")
}
