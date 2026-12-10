package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// AdminGuild is a guild the signed-in user administers and the bot is in.
type AdminGuild struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AdminSession is a signed-in admin page session, keyed by the hash of its cookie token.
type AdminSession struct {
	UserID    string
	Username  string
	CSRFToken string
	Guilds    []AdminGuild
	ExpiresAt time.Time
}

// CreateAdminSession stores a new session under tokenHash.
func (s *PostgresStore) CreateAdminSession(ctx context.Context, tokenHash string, sess AdminSession) error {
	guilds, err := json.Marshal(sess.Guilds)
	if err != nil {
		return fmt.Errorf("CreateAdminSession: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO admin_sessions (token_hash, user_id, username, csrf_token, guilds, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, tokenHash, sess.UserID, sess.Username, sess.CSRFToken, guilds, sess.ExpiresAt); err != nil {
		return fmt.Errorf("CreateAdminSession: %w", err)
	}
	return nil
}

// GetAdminSession returns the unexpired session stored under tokenHash.
// An unknown or expired session surfaces as pgx.ErrNoRows.
func (s *PostgresStore) GetAdminSession(ctx context.Context, tokenHash string) (AdminSession, error) {
	var (
		sess   AdminSession
		guilds []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, username, csrf_token, guilds, expires_at
		FROM admin_sessions
		WHERE token_hash = $1 AND expires_at > NOW()
	`, tokenHash).Scan(&sess.UserID, &sess.Username, &sess.CSRFToken, &guilds, &sess.ExpiresAt)
	if err != nil {
		return AdminSession{}, fmt.Errorf("GetAdminSession: %w", err)
	}
	if err := json.Unmarshal(guilds, &sess.Guilds); err != nil {
		return AdminSession{}, fmt.Errorf("GetAdminSession: %w", err)
	}
	return sess, nil
}

// DeleteAdminSession removes the session stored under tokenHash. A missing session is not an error.
func (s *PostgresStore) DeleteAdminSession(ctx context.Context, tokenHash string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE token_hash = $1`, tokenHash); err != nil {
		return fmt.Errorf("DeleteAdminSession: %w", err)
	}
	return nil
}

// DeleteExpiredAdminSessions removes every expired session.
func (s *PostgresStore) DeleteExpiredAdminSessions(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM admin_sessions WHERE expires_at <= NOW()`); err != nil {
		return fmt.Errorf("DeleteExpiredAdminSessions: %w", err)
	}
	return nil
}
