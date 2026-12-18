package store

import (
	"context"
	"time"
)

// APIToken is a personal API token that authenticates MCP clients. Only the
// hash of the token is stored (PRD U-8).
type APIToken struct {
	ID         int64     `json:"id"`
	UserID     int64     `json:"user_id"`
	Username   string    `json:"username"`
	Note       string    `json:"note"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
}

const apiTokenColumns = `t.id, t.user_id, u.username, t.note, t.created_at, t.expires_at, t.last_used_at`

func scanAPIToken(row interface{ Scan(...any) error }) (*APIToken, error) {
	var (
		t    APIToken
		last *time.Time
	)
	if err := row.Scan(&t.ID, &t.UserID, &t.Username, &t.Note, &t.CreatedAt, &t.ExpiresAt, &last); err != nil {
		return nil, err
	}
	t.CreatedAt, t.ExpiresAt, t.LastUsedAt = t.CreatedAt.UTC(), t.ExpiresAt.UTC(), timeOf(last)
	return &t, nil
}

// CreateAPIToken stores the hash of a new API token and sets its ID.
func (s *Store) CreateAPIToken(ctx context.Context, t *APIToken, tokenHash string) error {
	err := s.pool.QueryRow(ctx, `INSERT INTO api_tokens (user_id, note, token_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, t.UserID, t.Note, tokenHash, t.CreatedAt, t.ExpiresAt).Scan(&t.ID)
	return dbError(err, "create API token")
}

// APITokens returns the tokens that are not revoked, newest first: those of
// userID, or of all users when userID is 0. Expired tokens are included.
func (s *Store) APITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.revoked_at IS NULL AND ($1::bigint = 0 OR t.user_id = $1) ORDER BY t.created_at DESC, t.id DESC`, userID)
	if err != nil {
		return nil, dbError(err, "list API tokens")
	}
	defer rows.Close()
	tokens := []APIToken{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, dbError(err, "scan API token")
		}
		tokens = append(tokens, *t)
	}
	return tokens, dbError(rows.Err(), "list API tokens")
}

// APIToken returns a token that is not revoked.
func (s *Store) APIToken(ctx context.Context, id int64) (*APIToken, error) {
	t, err := scanAPIToken(s.pool.QueryRow(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.id = $1 AND t.revoked_at IS NULL`, id))
	return t, dbError(err, "API token %d", id)
}

// RevokeAPIToken revokes a token; it returns ErrNotFound when the token is
// unknown or already revoked.
func (s *Store) RevokeAPIToken(ctx context.Context, id int64, at time.Time) error {
	return s.exec1(ctx, "UPDATE api_tokens SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL", id, at)
}

// APITokenUser returns the enabled user owning an API token hash that is
// neither revoked nor expired at now, and records the use of the token.
func (s *Store) APITokenUser(ctx context.Context, tokenHash string, now time.Time) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `UPDATE api_tokens t SET last_used_at = $2 FROM users u
		WHERE t.token_hash = $1 AND u.id = t.user_id AND t.revoked_at IS NULL AND t.expires_at > $2 AND NOT u.disabled
		RETURNING u.id, u.username, u.password_hash, u.role, u.source, u.display_name,
			u.email, u.ldap_dn, u.must_change_password, u.disabled, u.last_login_at, u.created_at`, tokenHash, now))
	return u, dbError(err, "API token")
}
