/* server.go
 * Builds the HTTP routes (webhook, admin pages) and runs the server. Start blocks while the server is running.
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

// buildServer builds the server's routes. The Liquipedia webhook is only
// registered when cfg.Page is set, and the admin pages only when cfg.Admin is
// set and valid. An invalid admin config is logged and leaves them disabled.
func buildServer(cfg Config) (*Server, http.Handler) {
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
			s.logger().Error("admin page disabled: invalid configuration", "error", err)
		}
	}
	return s, mux
}

// Start runs the HTTP server until it fails. It returns nil without opening a
// port when neither the webhook nor the admin pages are enabled.
func Start(cfg Config) error {
	s, handler := buildServer(cfg)
	if cfg.Page == "" && s.admin == nil {
		s.logger().Info("HTTP server not started", "reason", "no routes enabled")
		return nil
	}

	srv := &http.Server{
		Addr:         cfg.Addr,
		Handler:      handler,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 20 * time.Second,
	}

	s.logger().Info("HTTP server listening", "addr", cfg.Addr)
	return srv.ListenAndServe()
}
