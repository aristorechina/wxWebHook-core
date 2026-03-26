package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/aristorechina/wxwebhook-core/internal/util"
	"golang.org/x/crypto/bcrypt"
)

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	stmts := []string{
		`PRAGMA journal_mode = WAL;`,
		`CREATE TABLE IF NOT EXISTS admins (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token_hash TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS admin_sessions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			admin_id INTEGER NOT NULL,
			session_token TEXT NOT NULL UNIQUE,
			expires_at DATETIME NOT NULL,
			last_seen_at DATETIME NOT NULL,
			created_at DATETIME NOT NULL,
			FOREIGN KEY(admin_id) REFERENCES admins(id)
		);`,
		`CREATE TABLE IF NOT EXISTS wechat_accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			base_url TEXT NOT NULL,
			cdn_base_url TEXT NOT NULL,
			bot_token TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			sync_buf TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			last_poll_at DATETIME,
			last_inbound_at DATETIME,
			last_error TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS contacts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			context_token TEXT NOT NULL DEFAULT '',
			last_message_text TEXT NOT NULL DEFAULT '',
			last_message_at DATETIME,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			UNIQUE(account_id, user_id)
		);`,
		`CREATE TABLE IF NOT EXISTS message_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			direction TEXT NOT NULL,
			message_type TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			message_id TEXT NOT NULL DEFAULT '',
			media_url TEXT NOT NULL DEFAULT '',
			media_path TEXT NOT NULL DEFAULT '',
			file_name TEXT NOT NULL DEFAULT '',
			content_type TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS webhooks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			webhook_id TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			account_id TEXT NOT NULL,
			default_to_user_id TEXT NOT NULL DEFAULT '',
			secret TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_used_at DATETIME,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_contacts_account_id ON contacts(account_id);`,
		`CREATE INDEX IF NOT EXISTS idx_message_records_account_created_at ON message_records(account_id, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_webhooks_account_id ON webhooks(account_id);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_token ON admin_sessions(session_token);`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate sqlite: %w", err)
		}
	}
	for _, change := range []struct {
		table      string
		column     string
		definition string
	}{
		{table: "message_records", column: "media_url", definition: "TEXT NOT NULL DEFAULT ''"},
		{table: "message_records", column: "media_path", definition: "TEXT NOT NULL DEFAULT ''"},
		{table: "message_records", column: "file_name", definition: "TEXT NOT NULL DEFAULT ''"},
		{table: "message_records", column: "content_type", definition: "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := s.ensureColumn(change.table, change.column, change.definition); err != nil {
			return err
		}
	}
	if err := s.normalizeAdminCredentialSchema(); err != nil {
		return err
	}
	return nil
}

func (s *Store) normalizeAdminCredentialSchema() error {
	columns, err := s.listTableColumns("admins")
	if err != nil {
		return err
	}
	if len(columns) == 0 {
		return nil
	}

	canonical := map[string]struct{}{
		"id":         {},
		"token_hash": {},
		"created_at": {},
		"updated_at": {},
	}

	needsRebuild := false
	hasTokenHash := false
	for _, column := range columns {
		key := strings.ToLower(strings.TrimSpace(column))
		if key == "token_hash" {
			hasTokenHash = true
		}
		if _, ok := canonical[key]; !ok {
			needsRebuild = true
		}
	}
	if !hasTokenHash {
		needsRebuild = true
	}
	if !needsRebuild {
		return nil
	}

	hashExpr := "''"
	if sourceColumn := pickHashSourceColumn(columns); sourceColumn != "" {
		hashExpr = fmt.Sprintf("COALESCE(NULLIF(TRIM(%s), ''), '')", quoteIdentifier(sourceColumn))
	}

	createdExpr := "CURRENT_TIMESTAMP"
	if hasColumn(columns, "created_at") {
		createdExpr = "COALESCE(created_at, CURRENT_TIMESTAMP)"
	}

	updatedExpr := "CURRENT_TIMESTAMP"
	if hasColumn(columns, "updated_at") && hasColumn(columns, "created_at") {
		updatedExpr = "COALESCE(updated_at, created_at, CURRENT_TIMESTAMP)"
	} else if hasColumn(columns, "updated_at") {
		updatedExpr = "COALESCE(updated_at, CURRENT_TIMESTAMP)"
	} else if hasColumn(columns, "created_at") {
		updatedExpr = "COALESCE(created_at, CURRENT_TIMESTAMP)"
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		CREATE TABLE admins_tmp (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token_hash TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)
	`); err != nil {
		return err
	}

	insertSQL := fmt.Sprintf(`
		INSERT INTO admins_tmp (id, token_hash, created_at, updated_at)
		SELECT id, %s, %s, %s
		FROM admins
	`, hashExpr, createdExpr, updatedExpr)
	if !hasColumn(columns, "id") {
		insertSQL = fmt.Sprintf(`
			INSERT INTO admins_tmp (token_hash, created_at, updated_at)
			SELECT %s, %s, %s
			FROM admins
		`, hashExpr, createdExpr, updatedExpr)
	}
	if _, err := tx.Exec(insertSQL); err != nil {
		return err
	}

	if _, err := tx.Exec(`DROP TABLE admins`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE admins_tmp RENAME TO admins`); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) ensureColumn(table, column, definition string) error {
	exists, err := s.columnExists(table, column)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, definition)); err != nil {
		return fmt.Errorf("migrate sqlite add column %s.%s: %w", table, column, err)
	}
	return nil
}

func (s *Store) columnExists(table, column string) (bool, error) {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, quoteIdentifier(table)))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name string
		var typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) listTableColumns(table string) ([]string, error) {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, quoteIdentifier(table)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := make([]string, 0, 8)
	for rows.Next() {
		var cid int
		var name string
		var typ string
		var notNull int
		var dfltValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		columns = append(columns, name)
	}
	return columns, rows.Err()
}

func hasColumn(columns []string, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	for _, column := range columns {
		if strings.EqualFold(strings.TrimSpace(column), target) {
			return true
		}
	}
	return false
}

func pickHashSourceColumn(columns []string) string {
	for _, column := range columns {
		if strings.EqualFold(strings.TrimSpace(column), "token_hash") {
			return column
		}
	}
	for _, column := range columns {
		name := strings.ToLower(strings.TrimSpace(column))
		if strings.HasSuffix(name, "_hash") {
			return column
		}
	}
	return ""
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (s *Store) SeedAdminToken(token string) (bool, string, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM admins`).Scan(&count); err != nil {
		return false, "", err
	}
	if count > 0 {
		return false, "", nil
	}

	token = strings.TrimSpace(token)
	if token == "" {
		token = util.RandomBase64URL(24)
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(token), bcrypt.DefaultCost)
	if err != nil {
		return false, "", err
	}

	now := time.Now().UTC()
	if err := s.insertAdminCredential(string(hashed), now); err != nil {
		return false, "", err
	}
	return true, token, nil
}

func (s *Store) insertAdminCredential(tokenHash string, now time.Time) error {
	_, err := s.db.Exec(
		`INSERT INTO admins (token_hash, created_at, updated_at) VALUES (?, ?, ?)`,
		tokenHash,
		now,
		now,
	)
	return err
}

func (s *Store) AuthenticateAdminToken(token string) (*AdminCredential, error) {
	row := s.db.QueryRow(`
		SELECT id, token_hash, created_at, updated_at
		FROM admins
		ORDER BY id ASC
		LIMIT 1
	`)
	var credential AdminCredential
	var hash string
	if err := row.Scan(&credential.ID, &hash, &credential.CreatedAt, &credential.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("Token 错误")
		}
		return nil, err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(token)); err != nil {
		return nil, errors.New("Token 错误")
	}
	return &credential, nil
}

func (s *Store) CreateSession(adminID int64, token string, expiresAt time.Time) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(
		`INSERT INTO admin_sessions (admin_id, session_token, expires_at, last_seen_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		adminID,
		token,
		expiresAt,
		now,
		now,
	)
	return err
}

func (s *Store) GetSession(token string) (*AdminSession, error) {
	row := s.db.QueryRow(`
		SELECT id, admin_id, session_token, expires_at, last_seen_at, created_at
		FROM admin_sessions
		WHERE session_token = ?
	`, token)
	var session AdminSession
	if err := row.Scan(
		&session.ID,
		&session.AdminID,
		&session.Token,
		&session.ExpiresAt,
		&session.LastSeenAt,
		&session.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &session, nil
}

func (s *Store) TouchSession(token string) error {
	_, err := s.db.Exec(`UPDATE admin_sessions SET last_seen_at = ? WHERE session_token = ?`, time.Now().UTC(), token)
	return err
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE session_token = ?`, token)
	return err
}

func (s *Store) DeleteExpiredSessions() error {
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE expires_at < ?`, time.Now().UTC())
	return err
}

func (s *Store) UpdateAdminToken(adminID int64, currentToken, newToken string) (*AdminCredential, error) {
	currentToken = strings.TrimSpace(currentToken)
	newToken = strings.TrimSpace(newToken)
	if currentToken == "" {
		return nil, errors.New("请输入当前 Token")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`SELECT id, token_hash, created_at, updated_at FROM admins WHERE id = ?`, adminID)
	var credential AdminCredential
	var currentHash string
	if err := row.Scan(&credential.ID, &currentHash, &credential.CreatedAt, &credential.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("当前管理员不存在")
		}
		return nil, err
	}

	if err := bcrypt.CompareHashAndPassword([]byte(currentHash), []byte(currentToken)); err != nil {
		return nil, errors.New("当前 Token 错误")
	}

	if newToken == "" {
		return nil, errors.New("请输入新 Token")
	}
	if len(newToken) < 8 {
		return nil, errors.New("新 Token 长度不能少于 8 位")
	}
	if currentToken == newToken {
		return nil, errors.New("新 Token 不能与当前 Token 相同")
	}

	targetHash, err := bcrypt.GenerateFromPassword([]byte(newToken), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(
		`UPDATE admins SET token_hash = ?, updated_at = ? WHERE id = ?`,
		string(targetHash),
		now,
		adminID,
	); err != nil {
		return nil, err
	}

	credential.UpdatedAt = now
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &credential, nil
}

func (s *Store) DeleteOtherSessions(adminID int64, keepToken string) error {
	_, err := s.db.Exec(
		`DELETE FROM admin_sessions WHERE admin_id = ? AND session_token <> ?`,
		adminID,
		keepToken,
	)
	return err
}

func (s *Store) UpsertAccount(account WechatAccount) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO wechat_accounts (
			account_id, name, base_url, cdn_base_url, bot_token, user_id, sync_buf, enabled, last_poll_at, last_inbound_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			name = excluded.name,
			base_url = excluded.base_url,
			cdn_base_url = excluded.cdn_base_url,
			bot_token = excluded.bot_token,
			user_id = excluded.user_id,
			enabled = excluded.enabled,
			updated_at = excluded.updated_at
	`,
		account.AccountID,
		account.Name,
		account.BaseURL,
		account.CDNBaseURL,
		account.BotToken,
		account.UserID,
		account.SyncBuf,
		boolToInt(account.Enabled),
		account.LastPollAt,
		account.LastInboundAt,
		account.LastError,
		now,
		now,
	)
	return err
}

func (s *Store) UpdateAccountRuntime(accountID string, syncBuf string, lastPollAt, lastInboundAt *time.Time, lastError string) error {
	_, err := s.db.Exec(`
		UPDATE wechat_accounts
		SET sync_buf = ?,
			last_poll_at = COALESCE(?, last_poll_at),
			last_inbound_at = COALESCE(?, last_inbound_at),
			last_error = ?,
			updated_at = ?
		WHERE account_id = ?
	`,
		syncBuf,
		lastPollAt,
		lastInboundAt,
		lastError,
		time.Now().UTC(),
		accountID,
	)
	return err
}

func (s *Store) SetAccountEnabled(accountID string, enabled bool) error {
	_, err := s.db.Exec(`UPDATE wechat_accounts SET enabled = ?, updated_at = ? WHERE account_id = ?`, boolToInt(enabled), time.Now().UTC(), accountID)
	return err
}

func (s *Store) DeleteAccount(accountID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`DELETE FROM contacts WHERE account_id = ?`,
		`DELETE FROM message_records WHERE account_id = ?`,
		`DELETE FROM webhooks WHERE account_id = ?`,
		`DELETE FROM wechat_accounts WHERE account_id = ?`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt, accountID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetAccount(accountID string) (*WechatAccount, error) {
	row := s.db.QueryRow(`
		SELECT id, account_id, name, base_url, cdn_base_url, bot_token, user_id, sync_buf, enabled, last_poll_at, last_inbound_at, last_error, created_at, updated_at
		FROM wechat_accounts WHERE account_id = ?
	`, accountID)
	return scanAccount(row)
}

func (s *Store) ListAccounts() ([]WechatAccount, error) {
	rows, err := s.db.Query(`
		SELECT id, account_id, name, base_url, cdn_base_url, bot_token, user_id, sync_buf, enabled, last_poll_at, last_inbound_at, last_error, created_at, updated_at
		FROM wechat_accounts ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	accounts := make([]WechatAccount, 0)
	for rows.Next() {
		account, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, *account)
	}
	return accounts, rows.Err()
}

func (s *Store) GetPrimaryAccount() (*WechatAccount, error) {
	row := s.db.QueryRow(`
		SELECT id, account_id, name, base_url, cdn_base_url, bot_token, user_id, sync_buf, enabled, last_poll_at, last_inbound_at, last_error, created_at, updated_at
		FROM wechat_accounts
		ORDER BY updated_at DESC, created_at DESC
		LIMIT 1
	`)
	return scanAccount(row)
}

func (s *Store) ReplacePrimaryAccount(account WechatAccount) error {
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM contacts`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM message_records WHERE account_id <> ?`, account.AccountID); err != nil {
		return err
	}

	if _, err := tx.Exec(`
		INSERT INTO wechat_accounts (
			account_id, name, base_url, cdn_base_url, bot_token, user_id, sync_buf, enabled, last_poll_at, last_inbound_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			name = excluded.name,
			base_url = excluded.base_url,
			cdn_base_url = excluded.cdn_base_url,
			bot_token = excluded.bot_token,
			user_id = excluded.user_id,
			sync_buf = excluded.sync_buf,
			enabled = excluded.enabled,
			last_error = excluded.last_error,
			updated_at = excluded.updated_at
	`,
		account.AccountID,
		account.Name,
		account.BaseURL,
		account.CDNBaseURL,
		account.BotToken,
		account.UserID,
		account.SyncBuf,
		boolToInt(account.Enabled),
		account.LastPollAt,
		account.LastInboundAt,
		account.LastError,
		now,
		now,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(`DELETE FROM wechat_accounts WHERE account_id <> ?`, account.AccountID); err != nil {
		return err
	}

	if _, err := tx.Exec(`UPDATE webhooks SET account_id = ?, updated_at = ?`, account.AccountID, now); err != nil {
		return err
	}

	return tx.Commit()
}

func scanAccount(scanner interface{ Scan(dest ...any) error }) (*WechatAccount, error) {
	var account WechatAccount
	var enabled int
	if err := scanner.Scan(
		&account.ID,
		&account.AccountID,
		&account.Name,
		&account.BaseURL,
		&account.CDNBaseURL,
		&account.BotToken,
		&account.UserID,
		&account.SyncBuf,
		&enabled,
		&account.LastPollAt,
		&account.LastInboundAt,
		&account.LastError,
		&account.CreatedAt,
		&account.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	account.Enabled = enabled == 1
	return &account, nil
}

func (s *Store) SaveContact(accountID, userID, contextToken, lastMessage string, lastMessageAt time.Time) error {
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM contacts WHERE account_id = ? AND user_id <> ?`, accountID, userID); err != nil {
		return err
	}

	if _, err := tx.Exec(`
		INSERT INTO contacts (account_id, user_id, context_token, last_message_text, last_message_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, user_id) DO UPDATE SET
			context_token = excluded.context_token,
			last_message_text = excluded.last_message_text,
			last_message_at = excluded.last_message_at,
			updated_at = excluded.updated_at
	`,
		accountID,
		userID,
		contextToken,
		lastMessage,
		lastMessageAt.UTC(),
		now,
		now,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) GetContextToken(accountID, userID string) (string, error) {
	row := s.db.QueryRow(`SELECT context_token FROM contacts WHERE account_id = ? AND user_id = ?`, accountID, userID)
	var token string
	if err := row.Scan(&token); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return token, nil
}

func (s *Store) GetActiveContact(accountID string) (*Contact, error) {
	row := s.db.QueryRow(`
		SELECT id, account_id, user_id, context_token, last_message_text, last_message_at, created_at, updated_at
		FROM contacts
		WHERE account_id = ?
		ORDER BY last_message_at DESC, updated_at DESC
		LIMIT 1
	`, accountID)

	var contact Contact
	if err := row.Scan(
		&contact.ID,
		&contact.AccountID,
		&contact.UserID,
		&contact.ContextToken,
		&contact.LastMessageText,
		&contact.LastMessageAt,
		&contact.CreatedAt,
		&contact.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &contact, nil
}

func (s *Store) ListContacts(accountID string) ([]Contact, error) {
	query := `
		SELECT id, account_id, user_id, context_token, last_message_text, last_message_at, created_at, updated_at
		FROM contacts
	`
	args := []any{}
	if accountID != "" {
		query += ` WHERE account_id = ?`
		args = append(args, accountID)
	}
	query += ` ORDER BY last_message_at DESC, updated_at DESC LIMIT 200`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	contacts := make([]Contact, 0)
	for rows.Next() {
		var contact Contact
		if err := rows.Scan(
			&contact.ID,
			&contact.AccountID,
			&contact.UserID,
			&contact.ContextToken,
			&contact.LastMessageText,
			&contact.LastMessageAt,
			&contact.CreatedAt,
			&contact.UpdatedAt,
		); err != nil {
			return nil, err
		}
		contacts = append(contacts, contact)
	}
	return contacts, rows.Err()
}

func (s *Store) SaveMessage(record MessageRecord) error {
	createdAt := record.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	_, err := s.db.Exec(
		`INSERT INTO message_records (account_id, user_id, direction, message_type, content, message_id, media_url, media_path, file_name, content_type, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.AccountID,
		record.UserID,
		record.Direction,
		record.MessageType,
		record.Content,
		record.MessageID,
		record.MediaURL,
		record.MediaPath,
		record.FileName,
		record.ContentType,
		createdAt,
	)
	return err
}

func (s *Store) ListMessages(accountID string, limit int) ([]MessageRecord, error) {
	if strings.TrimSpace(accountID) == "" {
		return []MessageRecord{}, nil
	}
	if limit <= 0 {
		limit = 120
	}

	rows, err := s.db.Query(`
		SELECT id, account_id, user_id, direction, message_type, content, message_id, media_url, media_path, file_name, content_type, created_at
		FROM (
			SELECT id, account_id, user_id, direction, message_type, content, message_id, media_url, media_path, file_name, content_type, created_at
			FROM message_records
			WHERE account_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		ORDER BY created_at ASC, id ASC
	`, accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]MessageRecord, 0)
	for rows.Next() {
		var item MessageRecord
		if err := rows.Scan(
			&item.ID,
			&item.AccountID,
			&item.UserID,
			&item.Direction,
			&item.MessageType,
			&item.Content,
			&item.MessageID,
			&item.MediaURL,
			&item.MediaPath,
			&item.FileName,
			&item.ContentType,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) GetMessage(id int64) (*MessageRecord, error) {
	row := s.db.QueryRow(`
		SELECT id, account_id, user_id, direction, message_type, content, message_id, media_url, media_path, file_name, content_type, created_at
		FROM message_records
		WHERE id = ?
	`, id)

	var item MessageRecord
	if err := row.Scan(
		&item.ID,
		&item.AccountID,
		&item.UserID,
		&item.Direction,
		&item.MessageType,
		&item.Content,
		&item.MessageID,
		&item.MediaURL,
		&item.MediaPath,
		&item.FileName,
		&item.ContentType,
		&item.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &item, nil
}

func (s *Store) CreateWebhook(webhook Webhook) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO webhooks (webhook_id, name, account_id, default_to_user_id, secret, enabled, last_used_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		webhook.WebhookID,
		webhook.Name,
		webhook.AccountID,
		webhook.DefaultToUserID,
		webhook.Secret,
		boolToInt(webhook.Enabled),
		webhook.LastUsedAt,
		now,
		now,
	)
	return err
}

func (s *Store) UpdateWebhook(webhook Webhook) error {
	_, err := s.db.Exec(`
		UPDATE webhooks
		SET name = ?, account_id = ?, default_to_user_id = ?, enabled = ?, updated_at = ?
		WHERE webhook_id = ?
	`,
		webhook.Name,
		webhook.AccountID,
		webhook.DefaultToUserID,
		boolToInt(webhook.Enabled),
		time.Now().UTC(),
		webhook.WebhookID,
	)
	return err
}

func (s *Store) DeleteWebhook(webhookID string) error {
	_, err := s.db.Exec(`DELETE FROM webhooks WHERE webhook_id = ?`, webhookID)
	return err
}

func (s *Store) MarkWebhookUsed(webhookID string) error {
	_, err := s.db.Exec(`UPDATE webhooks SET last_used_at = ?, updated_at = ? WHERE webhook_id = ?`, time.Now().UTC(), time.Now().UTC(), webhookID)
	return err
}

func (s *Store) GetWebhook(webhookID string) (*Webhook, error) {
	row := s.db.QueryRow(`
		SELECT id, webhook_id, name, account_id, default_to_user_id, secret, enabled, last_used_at, created_at, updated_at
		FROM webhooks WHERE webhook_id = ?
	`, webhookID)
	return scanWebhook(row)
}

func (s *Store) ListWebhooks() ([]Webhook, error) {
	rows, err := s.db.Query(`
		SELECT id, webhook_id, name, account_id, default_to_user_id, secret, enabled, last_used_at, created_at, updated_at
		FROM webhooks ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]Webhook, 0)
	for rows.Next() {
		item, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

func scanWebhook(scanner interface{ Scan(dest ...any) error }) (*Webhook, error) {
	var webhook Webhook
	var enabled int
	if err := scanner.Scan(
		&webhook.ID,
		&webhook.WebhookID,
		&webhook.Name,
		&webhook.AccountID,
		&webhook.DefaultToUserID,
		&webhook.Secret,
		&enabled,
		&webhook.LastUsedAt,
		&webhook.CreatedAt,
		&webhook.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	webhook.Enabled = enabled == 1
	return &webhook, nil
}

func (s *Store) Summary() (SystemSummary, error) {
	var summary SystemSummary
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM wechat_accounts`).Scan(&summary.AccountCount); err != nil {
		return summary, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM contacts`).Scan(&summary.ContactCount); err != nil {
		return summary, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM webhooks`).Scan(&summary.WebhookCount); err != nil {
		return summary, err
	}
	return summary, nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
