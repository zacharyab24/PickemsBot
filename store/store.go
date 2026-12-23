package store

import (
	"context"
	"fmt"
	"log/slog"
	"pickems-bot/models"
	"pickems-bot/sources"
	"pickems-bot/tournament"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Interface defines the methods that the Store struct must implement. This allows for easier testing and abstraction.
type Interface interface {
	// Health
	Ping(ctx context.Context) error
	Close()

	// Tournament lifecycle - format is detected lazily from match data, not stored at creation
	EnsureTournament(ctx context.Context, externalID, source, name string, seriesID int) (int, error)
	ListTournamentNames(ctx context.Context) ([]string, error)
	ListRoundsForTournament(ctx context.Context, name string) ([]string, error)
	GetTournamentByNameAndRound(ctx context.Context, name, round string) (Tournament, error)
	GetTournament(ctx context.Context, id int) (Tournament, error)
	SetTournamentFormat(ctx context.Context, id int, format string) error
	SyncTournaments(ctx context.Context, active []TournamentCatalogEntry) ([]int, error)

	// Guild config - new in v4, used by /config (#67)
	EnsureGuild(ctx context.Context, guildID string) error
	GetGuildConfig(ctx context.Context, guildID, channelID string) (GuildConfig, error)
	UpsertGuildConfig(ctx context.Context, cfg GuildConfig) error
	ListGuildConfigs(ctx context.Context, guildID string) ([]GuildConfig, error)
	DeleteGuildConfig(ctx context.Context, guildID, channelID string) error
	TournamentStillReferenced(ctx context.Context, tournamentID int) (bool, error)

	// Release notifications
	GetReleaseChannel(ctx context.Context, guildID string) (string, error)
	SetReleaseChannel(ctx context.Context, guildID, channelID, currentVersion string) error
	ListReleaseSubscriptions(ctx context.Context) ([]ReleaseSubscription, error)
	MarkReleaseAnnounced(ctx context.Context, guildID, version string) error

	// Admin web page sessions
	CreateAdminSession(ctx context.Context, tokenHash string, sess AdminSession) error
	GetAdminSession(ctx context.Context, tokenHash string) (AdminSession, error)
	DeleteAdminSession(ctx context.Context, tokenHash string) error
	DeleteExpiredAdminSessions(ctx context.Context) error
	ListTrackedTournamentIDs(ctx context.Context) ([]int, error)

	// Match data
	EnsureScheduledMatches(ctx context.Context, tournamentID int) error
	ListValidTeams(ctx context.Context, tournamentID int, round string) ([]string, tournament.Kind, error)
	GetMatchResults(ctx context.Context, tournamentID int, round string) (tournament.MatchResult, error)
	UpsertMatchResults(ctx context.Context, tournamentID int, result tournament.MatchResult) error
	FetchAndSaveMatchResults(ctx context.Context, tournamentID int, round string) error
	GetMatchNodes(ctx context.Context, tournamentID int, round string) ([]sources.MatchNode, tournament.Kind, error)

	// Schedule
	GetMatchSchedule(ctx context.Context, tournamentID int) ([]sources.ScheduledMatch, error)
	UpsertMatchSchedule(ctx context.Context, tournamentID int, matches []sources.ScheduledMatch) error
	FetchAndSaveSchedule(ctx context.Context, tournamentID int) error

	// Predictions
	UpsertPrediction(ctx context.Context, guildID string, tournamentID int, prediction models.Prediction) error
	ScorePrediction(ctx context.Context, guildID string, tournamentID int, round string, prediction models.Prediction) error
	GetPrediction(ctx context.Context, userID, guildID string, tournamentID int, round string) (models.Prediction, error)
	GetPredictionByUsername(ctx context.Context, username, guildID string, tournamentID int, round string) (models.Prediction, error)
	ListPredictions(ctx context.Context, guildID string, tournamentID int, round string) ([]models.Prediction, error)

	// Leaderboard - scores are materialised on match result insert, not stored separately
	GetLeaderboard(ctx context.Context, guildID string, tournamentID int) ([]LeaderboardEntry, error)

	// VRS
	ListVRSRankings(ctx context.Context) ([]VRSEntry, error)
	SyncStandings(ctx context.Context, entries []VRSEntry) (bool, error)
}

// PostgresStore represents the database connection and configuration
type PostgresStore struct {
	pool *pgxpool.Pool
	// resolveFetcher builds the DataSourceFetcher for a specific tournament,
	// from that tournament's own source/external_id/series_id - not a single
	// fixed fetcher for the whole store.
	resolveFetcher func(Tournament) (DataSourceFetcher, error)
	log            *slog.Logger
}

// logger returns the store's logger, falling back to the global default when none was injected.
func (s *PostgresStore) logger() *slog.Logger {
	if s.log == nil {
		return slog.Default()
	}
	return s.log
}

// NewStore initializes a new PostgresStore with the given connection string, fetcher resolver, and logger.
func NewStore(connString string, resolveFetcher func(Tournament) (DataSourceFetcher, error), log *slog.Logger) (*PostgresStore, error) {
	if connString == "" {
		return nil, fmt.Errorf("postgres connection string is empty: set POSTGRES_URI in .env")
	}
	pool, err := pgxpool.New(context.Background(), connString)
	if err != nil {
		return nil, err
	}

	return &PostgresStore{
		pool:           pool,
		resolveFetcher: resolveFetcher,
		log:            log,
	}, nil
}

// Ping verifies the database connection is alive.
func (s *PostgresStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Close releases all connections in the pool.
func (s *PostgresStore) Close() {
	s.pool.Close()
}

var _ Interface = (*PostgresStore)(nil)
