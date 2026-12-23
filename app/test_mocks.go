/* test_mocks.go
 * MockStore implementing store.Interface for unit tests.
 * Authors: Zachary Bower
 */

package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"pickems-bot/models"
	"pickems-bot/sources"
	"pickems-bot/store"
	"pickems-bot/tournament"

	"github.com/jackc/pgx/v5"
	"golang.org/x/time/rate"
)

// MockStore implements store.Interface for testing.
type MockStore struct {
	Predictions      map[string]models.Prediction
	MatchResults     tournament.MatchResult
	ScheduledMatches []sources.ScheduledMatch
	ValidTeams       []string
	Format           tournament.Kind
	VRSEntries       []store.VRSEntry
	Leaderboard      []store.LeaderboardEntry
	MatchNodes       []sources.MatchNode
	MatchKind        tournament.Kind
	GuildConfig      store.GuildConfig
	// UpsertedGuildConfig captures the last config passed to UpsertGuildConfig, for assertions.
	UpsertedGuildConfig *store.GuildConfig
	// GuildConfigs is returned by ListGuildConfigs.
	GuildConfigs []store.GuildConfig
	// ReleaseSubscriptions backs the release notification methods.
	ReleaseSubscriptions []store.ReleaseSubscription
	// AdminSessions backs the admin session methods, keyed by token hash.
	AdminSessions map[string]store.AdminSession
	// DeletedGuildConfig records the (guildID, channelID) last passed to DeleteGuildConfig.
	DeletedGuildConfig *[2]string
	// TournamentStillReferencedResult is returned by TournamentStillReferenced.
	TournamentStillReferencedResult bool
	// ListTrackedTournamentIDsResult is returned by ListTrackedTournamentIDs.
	ListTrackedTournamentIDsResult []int

	// Error injection
	EnsureTournamentError          error
	PingError                      error
	GetGuildConfigError            error
	UpsertGuildConfigError         error
	ListGuildConfigsError          error
	CreateAdminSessionError        error
	DeleteGuildConfigError         error
	ReleaseError                   error // returned by every release notification method
	TournamentStillReferencedError error
	ListTrackedTournamentIDsError  error
	EnsureScheduledMatchesError    error
	ListValidTeamsError            error
	GetMatchResultsError           error
	UpsertMatchResultsError        error
	FetchAndSaveMatchResultsError  error
	GetMatchNodesError             error
	GetMatchScheduleError          error
	UpsertMatchScheduleError       error
	FetchAndSaveScheduleError      error
	UpsertPredictionError          error
	GetPredictionError             error
	GetPredictionByUsernameError   error
	ListPredictionsError           error
	GetLeaderboardError            error
	ListVRSRankingsError           error

	StoreMatchScheduleCallCount       int
	FetchAndSaveMatchResultsCallCount int
	Tournaments                       []store.Tournament
	ListTournamentNamesError          error
	ListRoundsError                   error
	GetTournamentError                error
	EnsureGuildError                  error

	SyncedTournaments            []store.TournamentCatalogEntry
	SyncTournamentsError         error
	SyncTournamentsNewlyFinished []int
	SyncedStandings              []store.VRSEntry
	SyncStandingsResult          bool
	SyncStandingsError           error

	SetFormatID              int
	SetFormatValue           string
	SetTournamentFormatError error

	ScoredPredictions    []models.Prediction
	ScorePredictionError error
}

// NewMockStore creates a MockStore pre-wired for the given format and round.
func NewMockStore(kind tournament.Kind, round string) *MockStore {
	tournamentID := 1
	format := string(kind)
	cfg := store.GuildConfig{
		GuildID:      "test_guild",
		TournamentID: &tournamentID,
		Round:        &round,
		Format:       &format,
	}
	return &MockStore{
		Predictions:      make(map[string]models.Prediction),
		ScheduledMatches: []sources.ScheduledMatch{},
		ValidTeams:       []string{"Team A", "Team B", "Team C", "Team D", "Team E", "Team F", "Team G", "Team H", "Team I", "Team J", "Team K", "Team L", "Team M", "Team N", "Team O", "Team P"},
		Format:           kind,
		GuildConfig:      cfg,
	}
}

// EnsureTournament implements store.Interface.
func (m *MockStore) EnsureTournament(_ context.Context, _, _, _ string, _ int) (int, error) {
	if m.EnsureTournamentError != nil {
		return 0, m.EnsureTournamentError
	}
	return 1, nil
}

// Ping implements store.Interface.
func (m *MockStore) Ping(ctx context.Context) error { return m.PingError }

// Close implements store.Interface.
func (m *MockStore) Close() {}

// GetGuildConfig implements store.Interface.
func (m *MockStore) GetGuildConfig(ctx context.Context, guildID, channelID string) (store.GuildConfig, error) {
	if m.GetGuildConfigError != nil {
		return store.GuildConfig{}, m.GetGuildConfigError
	}
	return m.GuildConfig, nil
}

// UpsertGuildConfig implements store.Interface.
func (m *MockStore) UpsertGuildConfig(ctx context.Context, cfg store.GuildConfig) error {
	m.UpsertedGuildConfig = &cfg
	return m.UpsertGuildConfigError
}

// ListGuildConfigs implements store.Interface.
func (m *MockStore) ListGuildConfigs(ctx context.Context, guildID string) ([]store.GuildConfig, error) {
	return m.GuildConfigs, m.ListGuildConfigsError
}

// DeleteGuildConfig implements store.Interface.
func (m *MockStore) DeleteGuildConfig(ctx context.Context, guildID, channelID string) error {
	m.DeletedGuildConfig = &[2]string{guildID, channelID}
	return m.DeleteGuildConfigError
}

// GetReleaseChannel implements store.Interface.
func (m *MockStore) GetReleaseChannel(_ context.Context, guildID string) (string, error) {
	for _, sub := range m.ReleaseSubscriptions {
		if sub.GuildID == guildID {
			return sub.ChannelID, m.ReleaseError
		}
	}
	return "", m.ReleaseError
}

// SetReleaseChannel implements store.Interface.
func (m *MockStore) SetReleaseChannel(_ context.Context, guildID, channelID, currentVersion string) error {
	if m.ReleaseError != nil {
		return m.ReleaseError
	}
	for i, sub := range m.ReleaseSubscriptions {
		if sub.GuildID != guildID {
			continue
		}
		if channelID == "" {
			m.ReleaseSubscriptions = append(m.ReleaseSubscriptions[:i], m.ReleaseSubscriptions[i+1:]...)
		} else {
			m.ReleaseSubscriptions[i].ChannelID = channelID
		}
		return nil
	}
	if channelID != "" {
		m.ReleaseSubscriptions = append(m.ReleaseSubscriptions, store.ReleaseSubscription{GuildID: guildID, ChannelID: channelID, LastAnnouncedVersion: currentVersion})
	}
	return nil
}

// ListReleaseSubscriptions implements store.Interface.
func (m *MockStore) ListReleaseSubscriptions(context.Context) ([]store.ReleaseSubscription, error) {
	return m.ReleaseSubscriptions, m.ReleaseError
}

// MarkReleaseAnnounced implements store.Interface.
func (m *MockStore) MarkReleaseAnnounced(_ context.Context, guildID, version string) error {
	for i := range m.ReleaseSubscriptions {
		if m.ReleaseSubscriptions[i].GuildID == guildID {
			m.ReleaseSubscriptions[i].LastAnnouncedVersion = version
		}
	}
	return m.ReleaseError
}

// CreateAdminSession implements store.Interface.
func (m *MockStore) CreateAdminSession(_ context.Context, tokenHash string, sess store.AdminSession) error {
	if m.AdminSessions == nil {
		m.AdminSessions = make(map[string]store.AdminSession)
	}
	m.AdminSessions[tokenHash] = sess
	return m.CreateAdminSessionError
}

// GetAdminSession implements store.Interface.
func (m *MockStore) GetAdminSession(_ context.Context, tokenHash string) (store.AdminSession, error) {
	sess, ok := m.AdminSessions[tokenHash]
	if !ok || !sess.ExpiresAt.After(time.Now()) {
		return store.AdminSession{}, pgx.ErrNoRows
	}
	return sess, nil
}

// DeleteAdminSession implements store.Interface.
func (m *MockStore) DeleteAdminSession(_ context.Context, tokenHash string) error {
	delete(m.AdminSessions, tokenHash)
	return nil
}

// DeleteExpiredAdminSessions implements store.Interface.
func (m *MockStore) DeleteExpiredAdminSessions(_ context.Context) error { return nil }

// EnsureGuild implements store.Interface.
func (m *MockStore) EnsureGuild(ctx context.Context, guildID string) error {
	return m.EnsureGuildError
}

// TournamentStillReferenced implements store.Interface.
func (m *MockStore) TournamentStillReferenced(ctx context.Context, tournamentID int) (bool, error) {
	return m.TournamentStillReferencedResult, m.TournamentStillReferencedError
}

// ListTrackedTournamentIDs implements store.Interface.
func (m *MockStore) ListTrackedTournamentIDs(ctx context.Context) ([]int, error) {
	return m.ListTrackedTournamentIDsResult, m.ListTrackedTournamentIDsError
}

// ListTournamentNames implements store.Interface, deriving distinct names from
// the seeded Tournaments slice.
func (m *MockStore) ListTournamentNames(_ context.Context) ([]string, error) {
	if m.ListTournamentNamesError != nil {
		return nil, m.ListTournamentNamesError
	}
	seen := map[string]bool{}
	var names []string
	for _, t := range m.Tournaments {
		if !seen[t.Name] {
			seen[t.Name] = true
			names = append(names, t.Name)
		}
	}
	return names, nil
}

// ListRoundsForTournament implements store.Interface, returning the non-empty
// rounds of seeded tournaments sharing the given name.
func (m *MockStore) ListRoundsForTournament(_ context.Context, name string) ([]string, error) {
	if m.ListRoundsError != nil {
		return nil, m.ListRoundsError
	}
	var rounds []string
	for _, t := range m.Tournaments {
		if t.Name == name && t.Round != "" {
			rounds = append(rounds, t.Round)
		}
	}
	return rounds, nil
}

// GetTournamentByNameAndRound implements store.Interface, resolving a (name, round)
// pair against the seeded Tournaments slice.
func (m *MockStore) GetTournamentByNameAndRound(_ context.Context, name, round string) (store.Tournament, error) {
	if m.GetTournamentError != nil {
		return store.Tournament{}, m.GetTournamentError
	}
	for _, t := range m.Tournaments {
		if t.Name == name && t.Round == round {
			return t, nil
		}
	}
	return store.Tournament{}, fmt.Errorf("tournament not found: %s / %s: %w", name, round, pgx.ErrNoRows)
}

// GetTournament implements store.Interface, resolving by internal id against the
// seeded Tournaments slice.
func (m *MockStore) GetTournament(_ context.Context, id int) (store.Tournament, error) {
	if m.GetTournamentError != nil {
		return store.Tournament{}, m.GetTournamentError
	}
	for _, t := range m.Tournaments {
		if t.ID == id {
			return t, nil
		}
	}
	return store.Tournament{}, fmt.Errorf("tournament not found: id=%d", id)
}

// SyncTournaments implements store.Interface, recording the active set it was
// given and returning the configured SyncTournamentsNewlyFinished ids.
func (m *MockStore) SyncTournaments(_ context.Context, active []store.TournamentCatalogEntry) ([]int, error) {
	if m.SyncTournamentsError != nil {
		return nil, m.SyncTournamentsError
	}
	m.SyncedTournaments = active
	return m.SyncTournamentsNewlyFinished, nil
}

// SetTournamentFormat implements store.Interface, recording the last (id, format) set.
func (m *MockStore) SetTournamentFormat(_ context.Context, id int, format string) error {
	if m.SetTournamentFormatError != nil {
		return m.SetTournamentFormatError
	}
	m.SetFormatID, m.SetFormatValue = id, format
	return nil
}

// EnsureScheduledMatches implements store.Interface.
func (m *MockStore) EnsureScheduledMatches(ctx context.Context, tournamentID int) error {
	if m.EnsureScheduledMatchesError != nil {
		return m.EnsureScheduledMatchesError
	}
	if len(m.ScheduledMatches) == 0 {
		return fmt.Errorf("no scheduled matches found")
	}
	return nil
}

// ListValidTeams implements store.Interface.
func (m *MockStore) ListValidTeams(ctx context.Context, tournamentID int, round string) ([]string, tournament.Kind, error) {
	if m.ListValidTeamsError != nil {
		return nil, "", m.ListValidTeamsError
	}
	return m.ValidTeams, m.Format, nil
}

// GetMatchResults implements store.Interface.
func (m *MockStore) GetMatchResults(ctx context.Context, tournamentID int, round string) (tournament.MatchResult, error) {
	if m.GetMatchResultsError != nil {
		return nil, m.GetMatchResultsError
	}
	if m.MatchResults == nil {
		return tournament.SwissResult{Teams: make(map[string]string)}, nil
	}
	return m.MatchResults, nil
}

// UpsertMatchResults implements store.Interface.
func (m *MockStore) UpsertMatchResults(ctx context.Context, tournamentID int, result tournament.MatchResult) error {
	return m.UpsertMatchResultsError
}

// FetchAndSaveMatchResults implements store.Interface.
func (m *MockStore) FetchAndSaveMatchResults(ctx context.Context, tournamentID int, round string) error {
	m.FetchAndSaveMatchResultsCallCount++
	return m.FetchAndSaveMatchResultsError
}

// GetMatchNodes implements store.Interface.
func (m *MockStore) GetMatchNodes(ctx context.Context, tournamentID int, round string) ([]sources.MatchNode, tournament.Kind, error) {
	if m.GetMatchNodesError != nil {
		return nil, "", m.GetMatchNodesError
	}
	return m.MatchNodes, m.MatchKind, nil
}

// GetMatchSchedule implements store.Interface.
func (m *MockStore) GetMatchSchedule(ctx context.Context, tournamentID int) ([]sources.ScheduledMatch, error) {
	if m.GetMatchScheduleError != nil {
		return nil, m.GetMatchScheduleError
	}
	return m.ScheduledMatches, nil
}

// UpsertMatchSchedule implements store.Interface.
func (m *MockStore) UpsertMatchSchedule(ctx context.Context, tournamentID int, matches []sources.ScheduledMatch) error {
	m.StoreMatchScheduleCallCount++
	if m.UpsertMatchScheduleError != nil {
		return m.UpsertMatchScheduleError
	}
	m.ScheduledMatches = matches
	return nil
}

// FetchAndSaveSchedule implements store.Interface.
func (m *MockStore) FetchAndSaveSchedule(ctx context.Context, tournamentID int) error {
	return m.FetchAndSaveScheduleError
}

// UpsertPrediction implements store.Interface.
func (m *MockStore) UpsertPrediction(ctx context.Context, guildID string, tournamentID int, prediction models.Prediction) error {
	if m.UpsertPredictionError != nil {
		return m.UpsertPredictionError
	}
	m.Predictions[prediction.UserID] = prediction
	return nil
}

// ScorePrediction implements store.Interface.
func (m *MockStore) ScorePrediction(ctx context.Context, guildID string, tournamentID int, round string, prediction models.Prediction) error {
	m.ScoredPredictions = append(m.ScoredPredictions, prediction)
	return m.ScorePredictionError
}

// GetPrediction implements store.Interface.
func (m *MockStore) GetPrediction(ctx context.Context, userID, guildID string, tournamentID int, round string) (models.Prediction, error) {
	if m.GetPredictionError != nil {
		return models.Prediction{}, m.GetPredictionError
	}
	pred, ok := m.Predictions[userID]
	if !ok {
		return models.Prediction{}, fmt.Errorf("prediction not found for user %s", userID)
	}
	return pred, nil
}

// GetPredictionByUsername implements store.Interface.
func (m *MockStore) GetPredictionByUsername(ctx context.Context, username, guildID string, tournamentID int, round string) (models.Prediction, error) {
	if m.GetPredictionByUsernameError != nil {
		return models.Prediction{}, m.GetPredictionByUsernameError
	}
	lower := strings.ToLower(username)
	for _, pred := range m.Predictions {
		if strings.ToLower(pred.Username) == lower {
			return pred, nil
		}
	}
	return models.Prediction{}, fmt.Errorf("prediction not found for username %s", username)
}

// ListPredictions implements store.Interface.
func (m *MockStore) ListPredictions(ctx context.Context, guildID string, tournamentID int, round string) ([]models.Prediction, error) {
	if m.ListPredictionsError != nil {
		return nil, m.ListPredictionsError
	}
	var out []models.Prediction
	for _, p := range m.Predictions {
		out = append(out, p)
	}
	return out, nil
}

// GetLeaderboard implements store.Interface.
func (m *MockStore) GetLeaderboard(ctx context.Context, guildID string, tournamentID int) ([]store.LeaderboardEntry, error) {
	if m.GetLeaderboardError != nil {
		return nil, m.GetLeaderboardError
	}
	return m.Leaderboard, nil
}

// ListVRSRankings implements store.Interface.
func (m *MockStore) ListVRSRankings(ctx context.Context) ([]store.VRSEntry, error) {
	if m.ListVRSRankingsError != nil {
		return nil, m.ListVRSRankingsError
	}
	return m.VRSEntries, nil
}

// SyncStandings implements store.Interface, recording the entries it was given.
func (m *MockStore) SyncStandings(_ context.Context, entries []store.VRSEntry) (bool, error) {
	if m.SyncStandingsError != nil {
		return false, m.SyncStandingsError
	}
	m.SyncedStandings = entries
	return m.SyncStandingsResult, nil
}

// --- Test setup helpers ---

// SetSwissResults configures the mock to return a SwissResult for GetMatchResults calls.
func (m *MockStore) SetSwissResults(scores map[string]string) {
	round := ""
	if m.GuildConfig.Round != nil {
		round = *m.GuildConfig.Round
	}
	m.MatchResults = tournament.SwissResult{Round: round, Teams: scores}
}

// SetEliminationResults configures the mock to return an EliminationResult for GetMatchResults calls.
func (m *MockStore) SetEliminationResults(progression map[string]models.TeamProgress) {
	round := ""
	if m.GuildConfig.Round != nil {
		round = *m.GuildConfig.Round
	}
	m.MatchResults = tournament.EliminationResult{Round: round, Teams: progression}
	m.Format = tournament.SingleElim
	m.ValidTeams = make([]string, 0, len(progression))
	for team := range progression {
		m.ValidTeams = append(m.ValidTeams, team)
	}
}

// SetScheduledMatches sets the scheduled matches returned by GetMatchSchedule and EnsureScheduledMatches.
func (m *MockStore) SetScheduledMatches(matches []sources.ScheduledMatch) {
	m.ScheduledMatches = matches
}

// SetVRSEntries sets the VRS entries returned by ListVRSRankings.
func (m *MockStore) SetVRSEntries(entries []store.VRSEntry) {
	m.VRSEntries = entries
}

// NewTestApp creates a minimal App for unit tests with unlimited rate limiters.
func NewTestApp(s store.Interface) *App {
	return &App{
		Store:             s,
		pandaScoreLimiter: rate.NewLimiter(rate.Inf, 1),
		liquipediaLimiter: rate.NewLimiter(rate.Inf, 1),
		MonitoringPool:    newMonitoringPool(),
	}
}
