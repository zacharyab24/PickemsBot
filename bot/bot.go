/* bot.go
 * Contains logic used for creating and running the bot. Requires a discord bot token, and ApiPtr both of which are
 * passed in from main.go
 * Authors: Zachary Bower
 */

package bot

import (
	"fmt"
	"log/slog"
	"pickems-bot/app"
	"pickems-bot/tournament"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// Bot represents a Discord bot instance with its token and API pointer
type Bot struct {
	BotToken           string
	APIPtr             *app.App
	session            *discordgo.Session
	restMu             sync.RWMutex
	rest               guildREST     // set alongside session in Run; guarded by restMu
	lookupSlots        chan struct{} // caps concurrent directory lookups; set with rest, guarded by restMu
	log                *slog.Logger
	devGuildID         string // optional; if set, bot will only register commands in this guild (faster for testing)
	setPredictionMu    sync.Mutex
	setPredictionState map[string]setPredictionSession // key: "guildID:userID"
}

type setPredictionSession struct {
	format     tournament.Kind
	selections map[string][]string // custom_id → []team names
}

// logger returns the bot's logger, falling back to the global default when none was injected.
func (b *Bot) logger() *slog.Logger {
	if b.log == nil {
		return slog.Default()
	}
	return b.log
}

// NewBot creates a new Bot instance with the provided token and API pointer.
// log may be nil; if so the global slog default is used.
func NewBot(botToken string, apiPtr *app.App, log *slog.Logger, devGuildID string) (*Bot, error) {
	if botToken == "" {
		return nil, fmt.Errorf("botToken is required but none was provided")
	}

	var botLog *slog.Logger
	if log != nil {
		botLog = log.With("component", "bot")
	}
	return &Bot{
		BotToken:           botToken,
		APIPtr:             apiPtr,
		log:                botLog,
		devGuildID:         devGuildID,
		setPredictionState: make(map[string]setPredictionSession),
	}, nil
}

// IsConnected reports whether the Discord gateway session is open
func (b *Bot) IsConnected() bool {
	return b.session != nil && b.session.DataReady
}
