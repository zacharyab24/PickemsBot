/* models.go
 * This file contain the interfaces, structs and helper functions that are used by api consumers
 * Authors: Zachary Bower
 */

package app

// ScoreResult represents the outcome of score calculation for a user's predictions
type ScoreResult struct {
	Successes int
	Pending   int
	Failed    int
}

// TournamentInfo provides metadata for the configured tournament
type TournamentInfo struct {
	TournamentName      string
	Round               string
	Format              string
	NumTeams            int
	SupportsPredictions bool
}

// LeaderboardUser represents a single user on the leaderboard
type LeaderboardUser struct {
	UserID    string
	Username  string
	Rank      int
	Successes int
	Failures  int
}

// Team represents a tournament team with its associated VRS world ranking.
type Team struct {
	Name       string
	VRSRanking int
}

// GuildRef identifies a Discord guild by id and display name.
type GuildRef struct {
	ID   string
	Name string
}

// ChannelInfo is a Discord channel or thread a config can be attached to.
type ChannelInfo struct {
	ID       string
	Name     string
	IsThread bool
}
