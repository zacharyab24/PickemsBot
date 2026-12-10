/* server.go
 * Contains the HTTP server Start function that listens for incoming connections.
 * Excluded from test coverage as it blocks and requires real network binding.
 * Author: Zachary Bower
 */

package web

import (
	"log/slog"
	"net/http"
	"pickems-bot/app"
	"time"
)

// Config holds the configuration for the web server
type Config struct {
	Addr         string
	API          *app.App
	Page         string // Liquipedia page path, used for webhook filtering; empty disables the webhook route
	TournamentID int    // tournament ID the Liquipedia webhook handles
	Round        string // active round for the Liquipedia webhook tournament
	Logger       *slog.Logger
	Admin        *AdminConfig // nil leaves the admin pages disabled
}

// Server is the HTTP server that handles webhook requests
type Server struct {
	api          *app.App
	page         string // Liquipedia page path, used for webhook filtering
	tournamentID int
	round        string
	log          *slog.Logger
	admin        *adminState
}

// logger returns the server's logger, falling back to the global default when none was injected.
func (s *Server) logger() *slog.Logger {
	if s.log == nil {
		return slog.Default()
	}
	return s.log
}

// newHandler builds the server's routes. The Liquipedia webhook is only
// registered when cfg.Page is set, and the admin pages only when cfg.Admin is.
func newHandler(cfg Config) (http.Handler, error) {
	_, h, err := buildServer(cfg)
	return h, err
}

func buildServer(cfg Config) (*Server, http.Handler, error) {
	var serverLog *slog.Logger
	if cfg.Logger != nil {
		serverLog = cfg.Logger.With("component", "web")
	}
	s := &Server{
		api:          cfg.API,
		page:         cfg.Page,
		tournamentID: cfg.TournamentID,
		round:        cfg.Round,
		log:          serverLog,
	}

	mux := http.NewServeMux()
	if cfg.Page != "" {
		mux.HandleFunc("/webhooks/liquipedia", s.LiquipediaWebhookHandler)
	}
	if cfg.Admin != nil {
		if err := s.registerAdminRoutes(mux, cfg.Admin); err != nil {
			return nil, nil, err
		}
	}
	return s, mux, nil
}

// Start initializes and starts the HTTP server with the given configuration
func Start(cfg Config) error {
	handler, err := newHandler(cfg)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:         cfg.Addr,
		Handler:      handler,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 20 * time.Second, // the OAuth callback makes several Discord calls
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("HTTP server listening", "addr", cfg.Addr)
	return srv.ListenAndServe()
}
