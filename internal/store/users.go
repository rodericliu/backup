package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// User roles (PRD U-4): administrators manage the platform, users only read.
const (
	UserRoleAdmin = "admin"
	UserRoleUser  = "user"
)

// User sources: local users sign in with a password stored here, directory
// users against Windows AD and have no password hash.
const (
	SourceLocal = "local"
	SourceLDAP  = "ldap"
)

// ValidRole reports whether role is a known role.
func ValidRole(role string) bool { return role == UserRoleAdmin || role == UserRoleUser }

// ErrLastAdmin is returned when a change would leave no enabled administrator.
var ErrLastAdmin = errors.New("no enabled administrator would remain")

// User is a web user.
type User struct {
	ID                 int64     `json:"id"`
	Username           string    `json:"username"`
	PasswordHash       string    `json:"-"`
	Role               string    `json:"role"`
	Source             string    `json:"source"`
	DisplayName        string    `json:"display_name"`
	Email              string    `json:"email"`
	LDAPDN             string    `json:"ldap_dn,omitzero"`
	MustChangePassword bool      `json:"must_change_password"`
	Disabled           bool      `json:"disabled"`
	LastLoginAt        time.Time `json:"last_login_at,omitzero"`
	CreatedAt          time.Time `json:"created_at"`
}

// IsAdmin reports whether the user is an administrator.
func (u *User) IsAdmin() bool { return u.Role == UserRoleAdmin }

const userColumns = `id, username, password_hash, role, source, display_name, email, ldap_dn,
	must_change_password, disabled, last_login_at, created_at`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var (
		u    User
		hash *string
		last *time.Time
	)
	if err := row.Scan(&u.ID, &u.Username, &hash, &u.Role, &u.Source, &u.DisplayName, &u.Email, &u.LDAPDN,
		&u.MustChangePassword, &u.Disabled, &last, &u.CreatedAt); err != nil {
		return nil, err
	}
	if hash != nil {
		u.PasswordHash = *hash
	}
	u.LastLoginAt = timeOf(last)
	u.CreatedAt = u.CreatedAt.UTC()
	return &u, nil
}

// CountUsers returns the number of users.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&n)
	return n, dbError(err, "count users")
}

// CreateUser inserts a user and sets its ID. An empty role or source
// defaults to UserRoleUser or SourceLocal, and an empty password hash is stored
// as NULL. It returns ErrConflict when the username is taken.
func (s *Store) CreateUser(ctx context.Context, u *User) error {
	if u.Role == "" {
		u.Role = UserRoleUser
	}
	if u.Source == "" {
		u.Source = SourceLocal
	}
	err := s.pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role, source, display_name, email, ldap_dn,
			must_change_password, disabled)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, $7, $8, $9) RETURNING id, created_at`,
		u.Username, u.PasswordHash, u.Role, u.Source, u.DisplayName, u.Email, u.LDAPDN,
		u.MustChangePassword, u.Disabled).Scan(&u.ID, &u.CreatedAt)
	return dbError(err, "create user %s", u.Username)
}

// User returns a user by ID.
func (s *Store) User(ctx context.Context, id int64) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE id = $1", id))
	return u, dbError(err, "user %d", id)
}

// UserByName returns a user by username.
func (s *Store) UserByName(ctx context.Context, username string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE username = $1", username))
	return u, dbError(err, "user %s", username)
}

// Users returns all users ordered by username.
func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+userColumns+" FROM users ORDER BY username")
	if err != nil {
		return nil, dbError(err, "list users")
	}
	defer rows.Close()
	users := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, dbError(err, "scan user")
		}
		users = append(users, *u)
	}
	return users, dbError(rows.Err(), "list users")
}

// SetPassword replaces a user's password hash and must-change flag.
func (s *Store) SetPassword(ctx context.Context, id int64, hash string, mustChange bool) error {
	return s.exec1(ctx, "UPDATE users SET password_hash = $2, must_change_password = $3 WHERE id = $1", id, hash, mustChange)
}

// UserAccess changes a user's role or disabled flag; nil fields are kept.
type UserAccess struct {
	Role     *string
	Disabled *bool
}

// SetUserAccess changes a user's role and disabled flag. It returns
// ErrLastAdmin, changing nothing, when no enabled administrator would remain.
func (s *Store) SetUserAccess(ctx context.Context, id int64, a UserAccess) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		// Locking the enabled administrators serializes concurrent changes
		// that would each leave the other one as the last administrator.
		rows, err := tx.Query(ctx, "SELECT id FROM users WHERE role = 'admin' AND NOT disabled FOR UPDATE")
		if err != nil {
			return dbError(err, "lock administrators")
		}
		admins, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return dbError(err, "lock administrators")
		}
		var (
			role     string
			disabled bool
		)
		err = tx.QueryRow(ctx, `UPDATE users SET role = COALESCE($2, role), disabled = COALESCE($3, disabled)
			WHERE id = $1 RETURNING role, disabled`, id, a.Role, a.Disabled).Scan(&role, &disabled)
		if err != nil {
			return dbError(err, "update user %d", id)
		}
		if len(admins) == 1 && admins[0] == id && (role != UserRoleAdmin || disabled) {
			return ErrLastAdmin
		}
		return nil
	})
}

// SetDirectoryAttributes updates the attributes a directory user gets from
// Windows AD at every login.
func (s *Store) SetDirectoryAttributes(ctx context.Context, id int64, displayName, email, dn string) error {
	return s.exec1(ctx, "UPDATE users SET display_name = $2, email = $3, ldap_dn = $4 WHERE id = $1", id, displayName, email, dn)
}

// TouchLogin records a successful login.
func (s *Store) TouchLogin(ctx context.Context, id int64, at time.Time) error {
	return s.exec1(ctx, "UPDATE users SET last_login_at = $2 WHERE id = $1", id, at)
}

// exec1 runs a statement that must affect exactly one row.
func (s *Store) exec1(ctx context.Context, sql string, args ...any) error {
	tag, err := s.pool.Exec(ctx, sql, args...)
	if err != nil {
		return dbError(err, "update")
	}
	if tag.RowsAffected() == 0 {
		return dbError(pgx.ErrNoRows, "update")
	}
	return nil
}

// Session is a browser session. ID is the hash of the cookie token.
type Session struct {
	ID        string
	UserID    int64
	ExpiresAt time.Time
	IP        string
	UserAgent string
}

// CreateSession stores a session.
func (s *Store) CreateSession(ctx context.Context, sess *Session) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO sessions (id, user_id, expires_at, ip, user_agent) VALUES ($1, $2, $3, $4, $5)`,
		sess.ID, sess.UserID, sess.ExpiresAt, sess.IP, sess.UserAgent)
	return dbError(err, "create session")
}

// SessionUser returns the enabled user of an unexpired session.
func (s *Store) SessionUser(ctx context.Context, id string, now time.Time) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT u.id, u.username, u.password_hash, u.role, u.source, u.display_name,
			u.email, u.ldap_dn, u.must_change_password, u.disabled, u.last_login_at, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.id = $1 AND s.expires_at > $2 AND NOT u.disabled`, id, now))
	return u, dbError(err, "session")
}

// DeleteSession removes a session.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM sessions WHERE id = $1", id)
	return dbError(err, "delete session")
}

// DeleteUserSessions removes all sessions of a user except keep.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64, keep string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1 AND id <> $2", userID, keep)
	return dbError(err, "delete sessions")
}

// DeleteExpiredSessions removes sessions that expired before now.
func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, "DELETE FROM sessions WHERE expires_at <= $1", now)
	return tag.RowsAffected(), dbError(err, "delete expired sessions")
}
