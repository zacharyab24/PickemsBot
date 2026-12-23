package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"pickems-bot/app"
	"pickems-bot/metrics"
	"pickems-bot/models"
	"pickems-bot/sources"
	"pickems-bot/tournament"
	"sort"
	"strconv"
	"strings"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5"
)

// predictionErrorMessage returns the message to show for a prediction-command
// error: err's own text verbatim when predictions aren't supported for the
// format, otherwise logMsg is logged at Error level (with logArgs and err) and
// fallbackMsg is returned.
func (b *Bot) predictionErrorMessage(err error, logMsg, fallbackMsg string, logArgs ...any) string {
	if errors.Is(err, app.ErrFormatDoesNotSupportPredictions) {
		return err.Error()
	}
	b.logger().Error(logMsg, append(logArgs, "error", err)...)
	return fallbackMsg
}

// respondCheckPredictionError maps a CheckPrediction error to the right
// user-facing message: notSetMsg for a missing prediction (worded differently
// for /check self vs /check @user by the caller), or predictionErrorMessage's
// result otherwise.
func (b *Bot) respondCheckPredictionError(session DiscordSession, i *discordgo.Interaction, username, notSetMsg string, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		respondError(session, i, notSetMsg)
		return
	}
	respondError(session, i, b.predictionErrorMessage(err, "failed to check prediction", fmt.Sprintf("An error occurred checking %s's Pick'Ems.", username), "user", username))
}

func (b *Bot) checkInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	var user models.User
	var report tournament.ScoreReport

	options := i.ApplicationCommandData().Options
	if len(options) == 0 {
		user = models.User{UserID: i.Member.User.ID, Username: i.Member.User.Username}
		var err error
		report, err = b.APIPtr.CheckPrediction(context.Background(), i.GuildID, i.ChannelID, user)
		if err != nil {
			b.respondCheckPredictionError(session, i.Interaction, user.Username,
				fmt.Sprintf("%s does not have any Pick'Ems stored. Use `/set` to set your predictions.", user.Username), err)
			return
		}
	} else {
		userID := options[0].Value.(string)
		target := i.ApplicationCommandData().Resolved.Users[userID]
		displayName := target.GlobalName
		if displayName == "" {
			displayName = target.Username
		}
		user = models.User{UserID: target.ID, Username: displayName}
		var err error
		report, err = b.APIPtr.CheckPrediction(context.Background(), i.GuildID, i.ChannelID, user)
		if err != nil {
			b.respondCheckPredictionError(session, i.Interaction, user.Username,
				fmt.Sprintf("No Pick'Ems found for **%s**.", user.Username), err)
			return
		}
	}

	score := report.GetScore()
	var fields []*discordgo.MessageEmbedField

	switch r := report.(type) {
	case tournament.SwissReport:
		fields = append(fields, swissBucketField("**3-0**", r.WinPicks))
		fields = append(fields, swissBucketField("**Advance**", r.AdvancePicks))
		fields = append(fields, swissBucketField("**0-3**", r.LosePicks))
	case tournament.SingleElimReport:
		fields = append(fields, singleElimField(r.Predictions))
	}

	info, err := b.APIPtr.GetTournamentInfo(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get tournament info", "error", fmt.Errorf("checkInteractionHandler: %w", err))
		respondError(session, i.Interaction, "An unexpected error occurred.")
		return
	}

	embed := &discordgo.MessageEmbed{
		Title:       fmt.Sprintf("%s's Pick'Ems", user.Username),
		Description: fmt.Sprintf("**%d/%d Correct** (%d Pending)", score.Successes, info.NumTeams, score.Pending),
		Color:       green,
		Fields:      fields,
	}

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed},
		},
	}); err != nil {
		b.logger().Error("failed to respond to check interaction", "user", user.Username, "error", fmt.Errorf("checkInteractionHandler: %w", err))
	}
}

func (b *Bot) setInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	// Defer before the DB calls - they may exceed Discord's 3s response window.
	if err := deferEphemeral(session, i.Interaction); err != nil {
		b.logger().Error("failed to defer set", "error", fmt.Errorf("setInteractionHandler: %w", err))
		return
	}

	info, err := b.APIPtr.GetTournamentInfo(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get tournament info", "error", fmt.Errorf("setInteractionHandler: %w", err))
		b.finalizeDeferred(session, i.Interaction, "setInteractionHandler", "An error occurred loading the tournament.")
		return
	}

	teams, err := b.APIPtr.GetTeams(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get teams", "error", fmt.Errorf("setInteractionHandler: %w", err))
		b.finalizeDeferred(session, i.Interaction, "setInteractionHandler", "An error occurred loading the team list.")
		return
	}

	var teamOptions []discordgo.SelectMenuOption
	for _, t := range teams {
		teamOptions = append(teamOptions, discordgo.SelectMenuOption{
			Label: t.Name,
			Value: t.Name,
		})
	}

	minVal := 0
	var rows []discordgo.MessageComponent
	switch tournament.Kind(info.Format) {
	case tournament.Swiss:
		rows = []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_win", Placeholder: "3-0 picks (pick 2)", MinValues: &minVal, MaxValues: 2, Options: teamOptions},
			}},
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_advance", Placeholder: "Top 8 advance picks (pick 6)", MinValues: &minVal, MaxValues: 6, Options: teamOptions},
			}},
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_lose", Placeholder: "0-3 picks (pick 2)", MinValues: &minVal, MaxValues: 2, Options: teamOptions},
			}},
		}
	case tournament.SingleElim:
		rows = []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_third", Placeholder: "3rd/4th place (pick 2)", MinValues: &minVal, MaxValues: 2, Options: teamOptions},
			}},
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_runnerup", Placeholder: "Runner-up (pick 1)", MinValues: &minVal, MaxValues: 1, Options: teamOptions},
			}},
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{CustomID: "set_select_winner", Placeholder: "Winner (pick 1)", MinValues: &minVal, MaxValues: 1, Options: teamOptions},
			}},
		}
	default:
		if info.SupportsPredictions {
			b.logger().Error("format supports predictions but has no /set UI case", "format", info.Format)
			b.finalizeDeferred(session, i.Interaction, "setInteractionHandler", "An error occurred loading the prediction form for this tournament format.")
			return
		}
		b.finalizeDeferred(session, i.Interaction, "setInteractionHandler", app.FormatNotSupportedMessage(info.Format))
		return
	}

	rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{CustomID: "set_submit", Label: "Submit Pick'Ems", Style: discordgo.PrimaryButton},
	}})

	stateKey := i.GuildID + ":" + i.Member.User.ID
	b.setPredictionMu.Lock()
	b.setPredictionState[stateKey] = setPredictionSession{format: tournament.Kind(info.Format), selections: make(map[string][]string)}
	b.setPredictionMu.Unlock()

	content := fmt.Sprintf("Set your Pick'Ems for **%s** - %s", info.TournamentName, info.Round)
	if _, err := session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content:    &content,
		Components: &rows,
	}); err != nil {
		b.logger().Error("failed to edit set response", "error", fmt.Errorf("setInteractionHandler: %w", err))
	}
}

func (b *Bot) teamInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	teamName := i.ApplicationCommandData().Options[0].StringValue()

	entry, err := b.APIPtr.GetTeam(context.Background(), teamName)
	if err != nil {
		b.logger().Error("failed to get team", "team", teamName, "error", fmt.Errorf("teamInteractionHandler: %w", err))
		respondError(session, i.Interaction, fmt.Sprintf("No VRS data found for **%s**.", teamName))
		return
	}

	var rosterLines strings.Builder
	for _, player := range entry.Roster {
		fmt.Fprintf(&rosterLines, "• %s\n", player)
	}

	footerText := "VRS Rankings"
	if !entry.StandingsDate.IsZero() {
		footerText = "Rankings as of " + entry.StandingsDate.Format("02 Jan 2006")
	}

	embed := &discordgo.MessageEmbed{
		Title:       entry.TeamName,
		Description: fmt.Sprintf("**#%d** world ranking\n**%d** VRS Points", entry.Standing, entry.Points),
		Color:       green,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Roster", Value: rosterLines.String(), Inline: false},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: footerText},
	}

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed},
		},
	}); err != nil {
		b.logger().Error("failed to respond to team interaction", "error", fmt.Errorf("teamInteractionHandler: %w", err))
	}
}

func (b *Bot) teamsInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	teams, err := b.APIPtr.GetTeams(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get teams", "error", fmt.Errorf("teamsInteractionHandler: %w", err))
		session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: "An error occurred getting the teams list.",
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}

	sort.Slice(teams, func(a, b int) bool {
		ra, rb := teams[a].VRSRanking, teams[b].VRSRanking
		if ra == 0 {
			return false
		}
		if rb == 0 {
			return true
		}
		return ra < rb
	})

	formatEntry := func(name string, ranking int) string {
		if ranking == 0 {
			return fmt.Sprintf("-  %s\n", name)
		}
		return fmt.Sprintf("`#%d`  %s\n", ranking, name)
	}

	mid := (len(teams) + 1) / 2
	var left, right strings.Builder
	for _, t := range teams[:mid] {
		left.WriteString(formatEntry(t.Name, t.VRSRanking))
	}
	for _, t := range teams[mid:] {
		right.WriteString(formatEntry(t.Name, t.VRSRanking))
	}

	embed := &discordgo.MessageEmbed{
		Title: "Teams in this Stage",
		Color: green,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "\u200b", Value: left.String(), Inline: true},
			{Name: "\u200b", Value: right.String(), Inline: true},
		},
		Footer: &discordgo.MessageEmbedFooter{
			Text: fmt.Sprintf("%d teams • VRS world ranking shown", len(teams)),
		},
	}

	session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds: []*discordgo.MessageEmbed{embed},
		},
	})
}

const (
	// Discord caps the total text across a Components V2 message's components.
	maxMessageText     = 4000
	leaderboardHeading = "## Leaderboard"
	leaderboardFooter  = "-# Scoring: 3pts correct · 1pt pending · 0pts incorrect • No tiebreakers"
)

// leaderboardText renders as many top rows as fit in budget bytes. When rows
// are cut, the caller's own row (if cut) and a count of hidden rows follow.
func leaderboardText(users []app.LeaderboardUser, callerID string, budget int) string {
	rows := make([]string, len(users))
	caller := -1
	for i, u := range users {
		rows[i] = fmt.Sprintf("%d. **%s** - %d correct, %d incorrect\n", u.Rank, u.Username, u.Successes, u.Failures)
		if callerID != "" && u.UserID == callerID {
			caller = i
		}
	}

	// tail is what follows the first shown rows.
	tail := func(shown int) string {
		if shown == len(rows) {
			return ""
		}
		hidden := len(rows) - shown
		var t string
		if caller >= shown {
			t = rows[caller]
			hidden--
		}
		if hidden > 0 {
			t += fmt.Sprintf("-# %d more not shown\n", hidden)
		}
		return t
	}

	shown, used := 0, 0
	for shown < len(rows) && used+len(rows[shown])+len(tail(shown+1)) <= budget {
		used += len(rows[shown])
		shown++
	}
	return strings.Join(rows[:shown], "") + tail(shown)
}

func (b *Bot) leaderboardInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	leaderboard, err := b.APIPtr.GetLeaderboard(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		respondError(session, i.Interaction, b.predictionErrorMessage(err, "failed to get leaderboard", "An error occurred getting the leaderboard."))
		return
	}
	if len(leaderboard) == 0 {
		respondError(session, i.Interaction, "There are currently no rankings. Try again later.")
		return
	}

	var callerID string
	if i.Member != nil && i.Member.User != nil {
		callerID = i.Member.User.ID
	}
	body := leaderboardText(leaderboard, callerID, maxMessageText-len(leaderboardHeading)-len(leaderboardFooter))

	accentColor := green
	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsIsComponentsV2,
			Components: []discordgo.MessageComponent{
				discordgo.Container{
					AccentColor: &accentColor,
					Components: []discordgo.MessageComponent{
						discordgo.TextDisplay{Content: leaderboardHeading},
						discordgo.TextDisplay{Content: body},
						discordgo.Separator{},
						discordgo.TextDisplay{Content: leaderboardFooter},
					},
				},
			},
		},
	}); err != nil {
		b.logger().Error("failed to respond to leaderboard interaction", "error", fmt.Errorf("leaderboardInteractionHandler: %w", err))
	}
}

func (b *Bot) upcomingInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	matches, err := b.APIPtr.GetUpcomingMatches(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get upcoming matches", "error", fmt.Errorf("upcomingInteractionHandler: %w", err))
		respondError(session, i.Interaction, "An error occurred getting upcoming matches.")
		return
	}

	var liveTexts, upcomingTexts []string
	for _, match := range matches {
		if match.Team1 == "TBD" || match.Team2 == "TBD" || match.BestOf == "" {
			continue
		}
		line := fmt.Sprintf("**%s** vs **%s** (Bo%s)", match.Team1, match.Team2, match.BestOf)
		if match.Live {
			line += "\nLIVE"
		} else {
			line += fmt.Sprintf("\n<t:%d:F> - <t:%d:R>", match.EpochTime, match.EpochTime)
		}
		if match.StreamURL != "" {
			line += fmt.Sprintf("\n\U0001f4fa [Watch live](%s)", match.StreamURL)
		}
		if match.Live {
			liveTexts = append(liveTexts, line)
		} else {
			upcomingTexts = append(upcomingTexts, line)
		}
	}

	var inner []discordgo.MessageComponent

	if len(liveTexts) == 0 && len(upcomingTexts) == 0 {
		inner = append(inner, discordgo.TextDisplay{Content: "No upcoming matches at this time."})
	} else {
		if len(liveTexts) > 0 {
			inner = append(inner, discordgo.TextDisplay{Content: "## Live Now"})
			for _, t := range liveTexts {
				inner = append(inner, discordgo.TextDisplay{Content: t})
			}
		}
		if len(upcomingTexts) > 0 {
			if len(liveTexts) > 0 {
				divider := true
				spacing := discordgo.SeparatorSpacingSizeSmall
				inner = append(inner, discordgo.Separator{Divider: &divider, Spacing: &spacing})
			}
			inner = append(inner, discordgo.TextDisplay{Content: "## Upcoming"})
			for _, t := range upcomingTexts {
				inner = append(inner, discordgo.TextDisplay{Content: t})
			}
		}
	}

	accentColor := green
	components := []discordgo.MessageComponent{
		discordgo.Container{
			AccentColor: &accentColor,
			Components:  inner,
		},
	}

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags:      discordgo.MessageFlagsIsComponentsV2,
			Components: components,
		},
	}); err != nil {
		b.logger().Error("failed to respond to upcoming matches interaction", "error", fmt.Errorf("upcomingInteractionHandler: %w", err))
	}
}

// resultPages fetches the channel's results and splits them into pages that fit
// Discord's component cap.
func (b *Bot) resultPages(i *discordgo.InteractionCreate) ([][]resultGroup, error) {
	nodes, kind, err := b.APIPtr.GetResults(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		return nil, err
	}
	return paginateResultGroups(resultGroups(kind, nodes)), nil
}

func (b *Bot) resultsInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	pages, err := b.resultPages(i)
	if err != nil {
		b.logger().Error("failed to get results", "error", fmt.Errorf("resultsInteractionHandler: %w", err))
		respondEphemeral(session, i.Interaction, "An error occurred fetching the results.")
		return
	}

	// Open on the last page so the most recent rounds show first.
	resp := &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags:      discordgo.MessageFlagsIsComponentsV2,
			Components: renderResultsPage(pages, len(pages)-1),
		},
	}
	if err := session.InteractionRespond(i.Interaction, resp); err != nil {
		b.logger().Error("failed to respond to results interaction", "error", fmt.Errorf("resultsInteractionHandler: %w", err))
	}
}

// resultsPageHandler handles the Previous/Next buttons on a /results message by
// re-fetching results and editing the message in place.
func (b *Bot) resultsPageHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	page, err := strconv.Atoi(strings.TrimPrefix(i.MessageComponentData().CustomID, resultsPagePrefix))
	if err != nil {
		b.logger().Error("invalid results page button", "error", fmt.Errorf("resultsPageHandler: %w", err))
		return
	}

	pages, err := b.resultPages(i)
	if err != nil {
		b.logger().Error("failed to get results", "error", fmt.Errorf("resultsPageHandler: %w", err))
		respondEphemeral(session, i.Interaction, "An error occurred fetching the results.")
		return
	}

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Flags:      discordgo.MessageFlagsIsComponentsV2,
			Components: renderResultsPage(pages, page),
		},
	}); err != nil {
		b.logger().Error("failed to update results page", "error", fmt.Errorf("resultsPageHandler: %w", err))
	}
}

func (b *Bot) guildConfigInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	// /config is guild-scoped. Discord enforces DefaultMemberPermissions in its UI;
	// this is the second-layer server-side gate in case that's misconfigured.
	if i.Member == nil {
		respondEphemeral(session, i.Interaction, "`/config` can only be used in a server.")
		return
	}
	if i.Member.Permissions&(discordgo.PermissionManageGuild|discordgo.PermissionAdministrator) == 0 {
		respondEphemeral(session, i.Interaction, "You need the **Manage Server** permission to use `/config`.")
		return
	}

	sub := i.ApplicationCommandData().Options[0] // exactly one subcommand per invocation
	switch sub.Name {
	case "view":
		b.configView(session, i)
	case "set-tournament":
		b.configSetTournament(session, i, sub)
	case "set-round":
		b.configSetRound(session, i, sub)
	case "release-notes":
		b.configReleaseNotes(session, i, sub)
	default:
		respondEphemeral(session, i.Interaction, "Unknown `/config` subcommand.")
	}
}

func (b *Bot) configView(session DiscordSession, i *discordgo.InteractionCreate) {
	cfg, err := b.APIPtr.GetConfig(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			respondEphemeral(session, i.Interaction, "No configuration set for this channel yet.\nUse `/config set-tournament` to get started, then `/config set-round` to switch rounds.")
			return
		}
		b.logger().Error("failed to get config", "error", fmt.Errorf("configView: %w", err))
		respondEphemeral(session, i.Interaction, "An error occurred loading the configuration.")
		return
	}

	tournamentName := "*not set*"
	if cfg.TournamentName != nil {
		tournamentName = *cfg.TournamentName
	}
	round := "*not set*"
	if cfg.Round != nil {
		round = *cfg.Round
	}
	releaseNotes := "*off*"
	channelID, err := b.APIPtr.ReleaseChannel(context.Background(), i.GuildID)
	if err != nil {
		b.logger().Error("failed to get release notes channel", "error", fmt.Errorf("configView: %w", err))
		releaseNotes = "*unavailable*"
	} else if channelID != "" {
		releaseNotes = "<#" + channelID + ">"
	}
	respondEphemeral(session, i.Interaction, fmt.Sprintf("**Configuration for this channel**\nTournament: %s\nRound: %s\n\n**For the whole server**\nRelease notes: %s", tournamentName, round, releaseNotes))
}

// configReleaseNotes turns release notes on in the given channel, or off when
// no channel is given.
func (b *Bot) configReleaseNotes(session DiscordSession, i *discordgo.InteractionCreate, sub *discordgo.ApplicationCommandInteractionDataOption) {
	var channelID string
	for _, opt := range sub.Options {
		if opt.Name == "channel" {
			channelID = opt.ChannelValue(nil).ID
		}
	}
	if err := b.APIPtr.SetReleaseChannel(context.Background(), i.GuildID, channelID); err != nil {
		b.logger().Error("failed to set release notes channel", "error", fmt.Errorf("configReleaseNotes: %w", err))
		respondEphemeral(session, i.Interaction, "Could not change release notes. Try again in a moment.")
		return
	}
	if channelID == "" {
		respondEphemeral(session, i.Interaction, "Release notes are off for this server.")
		return
	}
	respondEphemeral(session, i.Interaction, fmt.Sprintf("Release notes will be posted in <#%s>, starting with the next update. Make sure I can send messages and embed links there.", channelID))
}

func (b *Bot) configSetTournament(session DiscordSession, i *discordgo.InteractionCreate, sub *discordgo.ApplicationCommandInteractionDataOption) {
	// Both values come from autocomplete, but Discord doesn't restrict a user to the
	// offered choices, so the (name, round) pair is validated by resolving it to a row.
	name := subOptionString(sub, "tournament")
	round := subOptionString(sub, "round")

	// Defer before the DB call - SetConfigTournament may take longer than
	// Discord's 3s window for an undeferred response.
	if err := deferPublic(session, i.Interaction); err != nil {
		b.logger().Error("failed to defer config set-tournament", "error", fmt.Errorf("configSetTournament: %w", err))
		return
	}

	t, err := b.APIPtr.SetConfigTournament(context.Background(), i.GuildID, i.ChannelID, name, round)
	if err != nil {
		b.logger().Error("failed to set config tournament", "tournament", name, "round", round, "error", fmt.Errorf("configSetTournament: %w", err))
		b.failDeferredPrivately(session, i.Interaction, "configSetTournament", "Could not set that tournament - please pick a tournament and round from the lists.")
		return
	}
	b.finalizeDeferred(session, i.Interaction, "configSetTournament", fmt.Sprintf("Tournament set to **%s - %s** for this channel.", t.Name, t.Round))
}

func (b *Bot) configSetRound(session DiscordSession, i *discordgo.InteractionCreate, sub *discordgo.ApplicationCommandInteractionDataOption) {
	round := subOptionString(sub, "round")

	// See configSetTournament - same defer-before-DB-work reasoning.
	if err := deferPublic(session, i.Interaction); err != nil {
		b.logger().Error("failed to defer config set-round", "error", fmt.Errorf("configSetRound: %w", err))
		return
	}

	t, err := b.APIPtr.SetConfigRound(context.Background(), i.GuildID, i.ChannelID, round)
	if err != nil {
		b.logger().Error("failed to set config round", "round", round, "error", fmt.Errorf("configSetRound: %w", err))
		b.failDeferredPrivately(session, i.Interaction, "configSetRound", "Could not set that round - set a tournament first, then pick a round from the list.")
		return
	}
	b.finalizeDeferred(session, i.Interaction, "configSetRound", fmt.Sprintf("Round set to **%s** for **%s**.", t.Round, t.Name))
}

// subOptionString returns the string value of a named option under a subcommand,
// or "" if absent. Options aren't positional, so look up by name.
func subOptionString(sub *discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, opt := range sub.Options {
		if opt.Name == name {
			return opt.StringValue()
		}
	}
	return ""
}

// isDecidedWinner reports whether winner is a real, resolved winner for team -
// "TBD" is used as a placeholder for both an unresolved bracket slot and an
// undecided match, so it never counts as a winner even if team is also "TBD".
func isDecidedWinner(winner, team string) bool {
	return winner != "" && winner != "TBD" && winner == team
}

// buildResultMatchSection returns a Section component for a single match node.
// The text shows the Swiss record (if any) and the winner bolded (if known); the
// button accessory shows the score.
func buildResultMatchSection(n sources.MatchNode, record string, buttonID int) discordgo.Section {
	text := resultTeamText(n.Team1, isDecidedWinner(n.Winner, n.Team1)) +
		" vs " + resultTeamText(n.Team2, isDecidedWinner(n.Winner, n.Team2))
	if record != "" {
		text = record + ": " + text
	}

	label := "-"
	style := discordgo.SecondaryButton
	switch n.Status {
	case "completed":
		score := n.Score
		if parts := strings.SplitN(score, "-", 2); len(parts) == 2 {
			score = parts[0] + " - " + parts[1]
		}
		label = score
		style = discordgo.SuccessButton
	case "in_progress":
		label = "Live"
		style = discordgo.PrimaryButton
	}

	return discordgo.Section{
		Components: []discordgo.MessageComponent{
			discordgo.TextDisplay{Content: text},
		},
		Accessory: discordgo.Button{
			Label:    label,
			Style:    style,
			Disabled: true,
			CustomID: fmt.Sprintf("result_%d", buttonID),
		},
	}
}

func resultTeamText(team string, won bool) string {
	if won {
		return "**" + team + "**"
	}
	return team
}

// buildRoundContainer wraps a result group into a Container.
func buildRoundContainer(g resultGroup, idxOffset int) discordgo.Container {
	grey := 0x2b2d31
	comps := []discordgo.MessageComponent{
		discordgo.TextDisplay{Content: "## " + g.label},
		discordgo.Separator{},
	}
	for j, n := range g.nodes {
		comps = append(comps, buildResultMatchSection(n, g.record(j), idxOffset+j))
	}
	return discordgo.Container{AccentColor: &grey, Components: comps}
}

// resultGroup is a labelled run of matches rendered as one Container.
type resultGroup struct {
	label string
	nodes []sources.MatchNode
	// records parallels nodes for Swiss groups with the teams' shared record
	// going into each match; nil otherwise.
	records []string
}

func (g resultGroup) record(i int) string {
	if g.records == nil {
		return ""
	}
	return g.records[i]
}

const (
	// Discord caps a message at 40 components, counting nested ones.
	maxMessageComponents = 40
	// ActionsRow + Previous, page indicator, Next.
	resultsNavComponents = 4
	// Container + heading TextDisplay + Separator.
	resultsContainerComponents = 3
	// Section + TextDisplay + accessory Button.
	resultsMatchComponents = 3
	resultsPagePrefix      = "results_page:"
)

func resultGroups(kind tournament.Kind, nodes []sources.MatchNode) []resultGroup {
	switch kind {
	case tournament.Swiss:
		return swissResultGroups(nodes)
	case tournament.SingleElim:
		return singleElimResultGroups(nodes)
	default:
		return chronologicalResultGroups(nodes)
	}
}

// orderedResultGroups returns one group per round label in order, skipping
// labels with no matches.
func orderedResultGroups(byRound map[string][]sources.MatchNode, order []string) []resultGroup {
	var groups []resultGroup
	for _, round := range order {
		if matches, ok := byRound[round]; ok {
			groups = append(groups, resultGroup{label: round, nodes: matches})
		}
	}
	return groups
}

func singleElimResultGroups(nodes []sources.MatchNode) []resultGroup {
	byRound := make(map[string][]sources.MatchNode)
	for _, n := range nodes {
		label := tournament.CanonicalElimRound(n.Section)
		byRound[label] = append(byRound[label], n)
	}
	return orderedResultGroups(byRound, tournament.ElimRoundOrder)
}

// chronologicalResultGroups is the fallback for formats without a dedicated
// renderer: one ungrouped list in the order nodes were given.
func chronologicalResultGroups(nodes []sources.MatchNode) []resultGroup {
	return []resultGroup{{label: "Results", nodes: nodes}}
}

// paginateResultGroups packs groups into pages that fit under Discord's
// component cap, splitting any group too large for a page on its own.
func paginateResultGroups(groups []resultGroup) [][]resultGroup {
	budget := maxMessageComponents - resultsNavComponents
	perContainer := (budget - resultsContainerComponents) / resultsMatchComponents

	var pages [][]resultGroup
	var page []resultGroup
	used := 0
	for _, g := range groups {
		for start := 0; start < len(g.nodes); start += perContainer {
			end := min(start+perContainer, len(g.nodes))
			chunk := resultGroup{label: g.label, nodes: g.nodes[start:end]}
			if g.records != nil {
				chunk.records = g.records[start:end]
			}
			if start > 0 {
				chunk.label += " (cont.)"
			}
			cost := resultsContainerComponents + resultsMatchComponents*len(chunk.nodes)
			if used+cost > budget && len(page) > 0 {
				pages = append(pages, page)
				page, used = nil, 0
			}
			page = append(page, chunk)
			used += cost
		}
	}
	if len(page) > 0 {
		pages = append(pages, page)
	}
	return pages
}

// renderResultsPage renders one page (clamped to range), plus a nav row when
// there is more than one page.
func renderResultsPage(pages [][]resultGroup, page int) []discordgo.MessageComponent {
	if len(pages) == 0 {
		return []discordgo.MessageComponent{discordgo.TextDisplay{Content: "No results available."}}
	}
	page = max(0, min(page, len(pages)-1))

	var comps []discordgo.MessageComponent
	idx := 0
	for _, g := range pages[page] {
		comps = append(comps, buildRoundContainer(g, idx))
		idx += len(g.nodes)
	}
	if len(pages) > 1 {
		comps = append(comps, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Previous",
				Style:    discordgo.SecondaryButton,
				CustomID: fmt.Sprintf("%s%d", resultsPagePrefix, page-1),
				Disabled: page == 0,
			},
			discordgo.Button{
				Label:    fmt.Sprintf("Page %d/%d", page+1, len(pages)),
				Style:    discordgo.SecondaryButton,
				CustomID: "results_page_indicator",
				Disabled: true,
			},
			discordgo.Button{
				Label:    "Next",
				Style:    discordgo.SecondaryButton,
				CustomID: fmt.Sprintf("%s%d", resultsPagePrefix, page+1),
				Disabled: page == len(pages)-1,
			},
		}})
	}
	return comps
}

// swissResultGroups groups Swiss results by round, sorted numerically, with
// each team's record from earlier rounds.
func swissResultGroups(nodes []sources.MatchNode) []resultGroup {
	byRound := make(map[string][]sources.MatchNode)
	var roundOrder []string
	seen := make(map[string]bool)
	for _, n := range nodes {
		if !seen[n.Section] {
			seen[n.Section] = true
			roundOrder = append(roundOrder, n.Section)
		}
		byRound[n.Section] = append(byRound[n.Section], n)
	}

	sort.Slice(roundOrder, func(a, b int) bool {
		var na, nb int
		fmt.Sscanf(roundOrder[a], "Round %d", &na)
		fmt.Sscanf(roundOrder[b], "Round %d", &nb)
		return na < nb
	})

	groups := orderedResultGroups(byRound, roundOrder)
	var played []sources.MatchNode
	for i := range groups {
		before := tournament.SwissRecords(played)
		groups[i].records = make([]string, len(groups[i].nodes))
		for j, n := range groups[i].nodes {
			groups[i].records[j] = cmp.Or(recordBefore(before, n.Team1), recordBefore(before, n.Team2))
		}
		played = append(played, groups[i].nodes...)
	}
	return groups
}

// recordBefore returns a team's record from earlier rounds, "0-0" if it has
// none, or "" for a TBD placeholder.
func recordBefore(records map[string]string, team string) string {
	if team == "" || team == "TBD" {
		return ""
	}
	if r, ok := records[team]; ok {
		return r
	}
	return "0-0"
}

func (b *Bot) newAutocompleteInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	switch i.ApplicationCommandData().Name {
	case "team":
		b.teamNameAutocomplete(session, i)
	case "config":
		b.configAutocomplete(session, i)
	}
}

// configAutocomplete serves both autocompleted options on /config: the tournament
// option offers distinct names, and round is scoped to the tournament in context.
func (b *Bot) configAutocomplete(session DiscordSession, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()
	if len(data.Options) == 0 {
		b.respondAutocomplete(session, i, nil)
		return
	}
	sub := data.Options[0] // Options[0] is the subcommand; its Options are the args.

	var focused, tournamentName string
	for _, opt := range sub.Options {
		if opt.Focused {
			focused = opt.Name
		}
		if opt.Name == "tournament" {
			tournamentName = opt.StringValue()
		}
	}

	var values []string
	var err error
	switch {
	case focused == "tournament":
		values, err = b.APIPtr.ListTournamentNames(context.Background())
	case focused == "round" && sub.Name == "set-tournament":
		if tournamentName == "" {
			b.respondAutocomplete(session, i, nil) // no tournament chosen yet - nothing to scope to
			return
		}
		values, err = b.APIPtr.ListRoundsForTournament(context.Background(), tournamentName)
	case focused == "round" && sub.Name == "set-round":
		values, err = b.APIPtr.RoundsForConfiguredTournament(context.Background(), i.GuildID, i.ChannelID)
	default:
		b.respondAutocomplete(session, i, nil)
		return
	}
	if err != nil {
		b.logger().Error("config autocomplete failed", "option", focused, "subcommand", sub.Name, "error", fmt.Errorf("configAutocomplete: %w", err))
		b.respondAutocomplete(session, i, nil)
		return
	}

	typed := strings.ToLower(subOptionString(sub, focused))
	var choices []*discordgo.ApplicationCommandOptionChoice
	for _, v := range values {
		if typed == "" || strings.Contains(strings.ToLower(v), typed) {
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: v, Value: v})
			if len(choices) == 25 {
				break
			}
		}
	}
	b.respondAutocomplete(session, i, choices)
}

// respondAutocomplete sends autocomplete choices, logging (but not surfacing) a
// send failure - Discord just shows no suggestions.
func (b *Bot) respondAutocomplete(session DiscordSession, i *discordgo.InteractionCreate, choices []*discordgo.ApplicationCommandOptionChoice) {
	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	}); err != nil {
		b.logger().Error("failed to respond to config autocomplete", "error", fmt.Errorf("respondAutocomplete: %w", err))
	}
}

func (b *Bot) teamNameAutocomplete(session DiscordSession, i *discordgo.InteractionCreate) {
	var typed string
	for _, opt := range i.ApplicationCommandData().Options {
		if opt.Focused {
			typed = strings.ToLower(opt.StringValue())
			break
		}
	}

	teams, err := b.APIPtr.GetTeams(context.Background(), i.GuildID, i.ChannelID)
	if err != nil {
		b.logger().Error("failed to get teams for autocomplete", "error", fmt.Errorf("teamNameAutocomplete: %w", err))
		session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionApplicationCommandAutocompleteResult,
			Data: &discordgo.InteractionResponseData{Choices: []*discordgo.ApplicationCommandOptionChoice{}},
		})
		return
	}

	var choices []*discordgo.ApplicationCommandOptionChoice
	for _, t := range teams {
		if typed == "" || strings.Contains(strings.ToLower(t.Name), typed) {
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{
				Name:  t.Name,
				Value: t.Name,
			})
			if len(choices) == 25 {
				break
			}
		}
	}

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	}); err != nil {
		b.logger().Error("failed to respond to team autocomplete", "error", fmt.Errorf("teamNameAutocomplete: %w", err))
	}
}

func (b *Bot) newComponentHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	customID := i.MessageComponentData().CustomID
	switch {
	case strings.HasPrefix(customID, "set_select_"):
		b.setSelectHandler(session, i)
	case customID == "set_submit":
		b.setSubmitHandler(session, i)
	case strings.HasPrefix(customID, resultsPagePrefix):
		b.resultsPageHandler(session, i)
	}
}

func (b *Bot) setSelectHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	stateKey := i.GuildID + ":" + i.Member.User.ID
	customID := i.MessageComponentData().CustomID
	values := i.MessageComponentData().Values

	b.setPredictionMu.Lock()
	state, ok := b.setPredictionState[stateKey]
	if ok {
		state.selections[customID] = values
		b.setPredictionState[stateKey] = state
	}
	b.setPredictionMu.Unlock()

	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	}); err != nil {
		b.logger().Error("failed to ack select interaction", "error", fmt.Errorf("setSelectHandler: %w", err))
	}
}

func (b *Bot) setSubmitHandler(session DiscordSession, i *discordgo.InteractionCreate) {
	stateKey := i.GuildID + ":" + i.Member.User.ID

	b.setPredictionMu.Lock()
	state, ok := b.setPredictionState[stateKey]
	b.setPredictionMu.Unlock()

	ephemeralError := func(msg string) {
		session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Flags:   discordgo.MessageFlagsEphemeral,
				Content: msg,
			},
		})
	}

	if !ok {
		ephemeralError("Session expired - please run `/set` again.")
		return
	}

	var userPreds []string
	switch state.format {
	case tournament.Swiss:
		userPreds = append(userPreds, state.selections["set_select_win"]...)
		userPreds = append(userPreds, state.selections["set_select_advance"]...)
		userPreds = append(userPreds, state.selections["set_select_lose"]...)
	case tournament.SingleElim:
		userPreds = append(userPreds, state.selections["set_select_third"]...)
		userPreds = append(userPreds, state.selections["set_select_runnerup"]...)
		userPreds = append(userPreds, state.selections["set_select_winner"]...)
	}

	seen := make(map[string]bool)
	for _, p := range userPreds {
		if seen[p] {
			ephemeralError(fmt.Sprintf("**%s** appears in multiple buckets - each team can only be picked once.", p))
			return
		}
		seen[p] = true
	}

	// All local validation passed - defer before the DB call
	if err := session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		b.logger().Error("failed to defer set submit", "error", fmt.Errorf("setSubmitHandler: %w", err))
		return
	}

	user := models.User{UserID: i.Member.User.ID, Username: i.Member.User.Username}
	prediction, err := b.APIPtr.SetUserPrediction(context.Background(), i.GuildID, i.ChannelID, user, userPreds)
	if err != nil {
		msg := b.predictionErrorMessage(err, "failed to set user prediction", fmt.Sprintf("Failed to save Pick'Ems: %s", err.Error()), "user", user.Username)
		b.finalizeDeferred(session, i.Interaction, "setSubmitHandler", msg)
		return
	}

	b.setPredictionMu.Lock()
	delete(b.setPredictionState, stateKey)
	b.setPredictionMu.Unlock()

	fields, err := predictionFields(prediction)
	if err != nil {
		b.logger().Error("failed to build prediction fields", "user", user.Username, "error", fmt.Errorf("setSubmitHandler: %w", err))
		b.finalizeDeferred(session, i.Interaction, "setSubmitHandler", "An error occurred displaying your Pick'Ems.")
		return
	}

	embed := &discordgo.MessageEmbed{
		Title:       "Pick'Ems Updated",
		Description: fmt.Sprintf("%s's Pick'Ems have been saved.", user.Username),
		Color:       green,
		Fields:      fields,
	}
	embeds := []*discordgo.MessageEmbed{embed}
	if _, err := session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Embeds: &embeds,
	}); err != nil {
		b.logger().Error("failed to edit set submit response", "error", fmt.Errorf("setSubmitHandler: %w", err))
	}
}

func (b *Bot) newInteractionHandler(session DiscordSession, i *discordgo.InteractionCreate) {

	switch i.Type {
	case discordgo.InteractionApplicationCommandAutocomplete:
		b.newAutocompleteInteractionHandler(session, i)
		return
	case discordgo.InteractionMessageComponent:
		b.newComponentHandler(session, i)
		return
	}

	// Route to appropriate handler
	switch i.ApplicationCommandData().Name {
	case "check":
		metrics.DiscordCommandsTotal.WithLabelValues("check").Inc()
		b.checkInteractionHandler(session, i)
	case "set":
		metrics.DiscordCommandsTotal.WithLabelValues("set").Inc()
		b.setInteractionHandler(session, i)
	case "team":
		metrics.DiscordCommandsTotal.WithLabelValues("team").Inc()
		b.teamInteractionHandler(session, i)
	case "teams":
		metrics.DiscordCommandsTotal.WithLabelValues("teams").Inc()
		b.teamsInteractionHandler(session, i)
	case "leaderboard":
		metrics.DiscordCommandsTotal.WithLabelValues("leaderboard").Inc()
		b.leaderboardInteractionHandler(session, i)
	case "upcoming":
		metrics.DiscordCommandsTotal.WithLabelValues("upcoming").Inc()
		b.upcomingInteractionHandler(session, i)
	case "results":
		metrics.DiscordCommandsTotal.WithLabelValues("results").Inc()
		b.resultsInteractionHandler(session, i)
	case "config":
		metrics.DiscordCommandsTotal.WithLabelValues("config").Inc()
		b.guildConfigInteractionHandler(session, i)
	}
}

func predictionFields(p models.Prediction) ([]*discordgo.MessageEmbedField, error) {
	f, err := tournament.Get(tournament.Kind(p.Format))
	if err != nil {
		return nil, fmt.Errorf("unknown prediction format %q", p.Format)
	}
	pFields, err := f.PredictionFields(p)
	if err != nil {
		return nil, err
	}
	out := make([]*discordgo.MessageEmbedField, len(pFields))
	for i, pf := range pFields {
		out[i] = &discordgo.MessageEmbedField{Name: pf.Name, Value: pf.Value}
	}
	return out, nil
}
