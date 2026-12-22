package api

import (
	"time"

	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httprate"
	"go.uber.org/zap"

	"github.com/warriorguo/ozx_apm/server/internal/api/handlers"
	"github.com/warriorguo/ozx_apm/server/internal/api/middleware"
	"github.com/warriorguo/ozx_apm/server/internal/config"
	"github.com/warriorguo/ozx_apm/server/internal/storage"
)

// NewRouter creates the SDK ingestion API router (separate from admin API)
func NewRouter(cfg *config.Config, repo *storage.Repository, logger *zap.Logger, opts ...RouterOption) *chi.Mux {
	o := applyOptions(cfg, repo, logger, opts)
	r := chi.NewRouter()

	// Global middleware
	r.Use(chiMiddleware.RequestID)
	r.Use(chiMiddleware.RealIP)
	r.Use(middleware.Logger(logger))
	r.Use(chiMiddleware.Recoverer)
	r.Use(middleware.Decompress)

	// Rate limiting
	if cfg.RateLimit.Enabled {
		r.Use(httprate.LimitByIP(cfg.RateLimit.RequestsPerMin, time.Minute))
	}

	// Health check (no auth required)
	healthHandler := handlers.NewHealthHandler(repo)
	r.Get("/health", healthHandler.Health)

	// API v1 routes (SDK ingestion)
	r.Route("/v1", func(r chi.Router) {
		// Auth middleware for v1 routes
		if cfg.Auth.Enabled {
			r.Use(middleware.Auth(cfg.Auth.AppKeys))
		}

		// Ingest handler
		ingestHandler := handlers.NewIngestHandlerWithOps(repo, logger, cfg.Ops)
		r.Post("/events", ingestHandler.IngestEvents)

		// Session files of development builds (APM-13): the upload key
		// (and the app key above) authenticate; 503 while not configured.
		sessionFileHandler := handlers.NewSessionFileHandler(o.sessionFiles, cfg.SessionFiles.UploadKey, logger)
		if !sessionFileHandler.Enabled() {
			logger.Info("session file upload disabled: OZX_S3_* or OZX_SESSION_FILES_UPLOAD_KEY not configured")
		}
		r.Post("/session-files", sessionFileHandler.Create)
		r.Put("/session-files/{id}/parts/{n}", sessionFileHandler.Part)
		r.Post("/session-files/{id}/commit", sessionFileHandler.Commit)
		r.Post("/session-files/live", sessionFileHandler.CreateLive)
		r.Put("/session-files/{id}/segments/{n}", sessionFileHandler.Segment)
		r.Post("/session-files/{id}/finish", sessionFileHandler.Finish)

		// Query handlers
		queryHandler := handlers.NewQueryHandler(repo, logger)
		r.Get("/metrics/fps", queryHandler.GetFPSMetrics)
		r.Get("/metrics/startup", queryHandler.GetStartupMetrics)
		r.Get("/metrics/jank", queryHandler.GetJankMetrics)
		r.Get("/exceptions", queryHandler.GetExceptions)
		r.Get("/crashes", queryHandler.GetCrashes)
	})

	return r
}
