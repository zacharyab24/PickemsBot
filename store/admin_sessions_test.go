//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAdminSession(expires time.Time) AdminSession {
	return AdminSession{
		UserID:    "user-1",
		Username:  "alice",
		CSRFToken: "csrf",
		Guilds:    []AdminGuild{{ID: "g1", Name: "Guild One"}, {ID: "g2", Name: "Guild Two"}},
		ExpiresAt: expires,
	}
}

func TestAdminSession_RoundTrip(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)

	require.NoError(t, s.CreateAdminSession(ctx, "hash-1", newTestAdminSession(time.Now().Add(time.Hour))))

	got, err := s.GetAdminSession(ctx, "hash-1")
	require.NoError(t, err)
	assert.Equal(t, "user-1", got.UserID)
	assert.Equal(t, "alice", got.Username)
	assert.Equal(t, "csrf", got.CSRFToken)
	assert.Equal(t, []AdminGuild{{ID: "g1", Name: "Guild One"}, {ID: "g2", Name: "Guild Two"}}, got.Guilds)
}

func TestAdminSession_ExpiredIsNotReturned(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)

	require.NoError(t, s.CreateAdminSession(ctx, "hash-1", newTestAdminSession(time.Now().Add(-time.Minute))))

	_, err := s.GetAdminSession(ctx, "hash-1")
	assert.ErrorIs(t, err, pgx.ErrNoRows)
}

func TestAdminSession_UnknownToken(t *testing.T) {
	cleanDB(t)
	s := newTestStore(t)

	_, err := s.GetAdminSession(context.Background(), "nope")
	assert.ErrorIs(t, err, pgx.ErrNoRows)
}

func TestAdminSession_Delete(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)

	require.NoError(t, s.CreateAdminSession(ctx, "hash-1", newTestAdminSession(time.Now().Add(time.Hour))))
	require.NoError(t, s.DeleteAdminSession(ctx, "hash-1"))
	assert.NoError(t, s.DeleteAdminSession(ctx, "hash-1"))

	_, err := s.GetAdminSession(ctx, "hash-1")
	assert.ErrorIs(t, err, pgx.ErrNoRows)
}

func TestDeleteExpiredAdminSessions_KeepsLiveSessions(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	s := newTestStore(t)

	require.NoError(t, s.CreateAdminSession(ctx, "old", newTestAdminSession(time.Now().Add(-time.Minute))))
	require.NoError(t, s.CreateAdminSession(ctx, "live", newTestAdminSession(time.Now().Add(time.Hour))))

	require.NoError(t, s.DeleteExpiredAdminSessions(ctx))

	_, err := s.GetAdminSession(ctx, "live")
	assert.NoError(t, err)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT COUNT(*) FROM admin_sessions`).Scan(&n))
	assert.Equal(t, 1, n)
}
