package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/rs/zerolog"
	"golang.org/x/time/rate"

	"github.com/archaditya/bytevault/internal/config"
	"github.com/archaditya/bytevault/internal/logger"
	appMiddleware "github.com/archaditya/bytevault/internal/middleware"
	"github.com/archaditya/bytevault/internal/monitoring"
)

// Server holds the Echo instance and all dependencies.
type Server struct {
	echo   *echo.Echo
	config *config.Config
	db     *pgxpool.Pool
}

// New functon creates a server. This is a dependency injection:
// pass the config in, rather than reading it from a global
func New(cfg *config.Config, db *pgxpool.Pool) *Server {
	e := echo.New()
	e.HideBanner = true

	extractor, err := appMiddleware.NewClientIPExtractor(cfg.Server.TrustedProxyCIDRs, cfg.Server.ClientIPHeader)
	if err != nil {
		logger.Log.Fatal().Err(err).Msg("Invalid client IP configuration")
	}
	extractor, err = appMiddleware.WithFrontendClientIP(extractor, cfg.Server.FrontendProxySecret)
	if err != nil {
		logger.Log.Fatal().Err(err).Msg("Invalid frontend proxy configuration")
	}
	e.IPExtractor = extractor
	if cfg.Server.TrustedProxyCIDRs == "" {
		logger.Log.Warn().Msg("No trusted proxy CIDRs configured; requests without authenticated frontend IPs use direct peers")
	}

	// Middleware = functions that run BEFORE handler
	// Request → RequestID → RequestLogger → RateLimit → Recover → CORS → Handler

	// IDs and logging must wrap the limiter so rejected requests are observable.
	e.Use(middleware.RequestID())

	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		Skipper: func(c echo.Context) bool {
			return c.Request().URL.Path == "/api/v1/health"
		},
		LogStatus:   true,
		LogURI:      true,
		LogMethod:   true,
		LogLatency:  true,
		LogError:    true,
		LogRemoteIP: true,
		HandleError: true,
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			monitoring.GlobalTelemetry.Record(c.Path(), v.Status, v.Latency)

			var event *zerolog.Event
			if v.Status >= 500 {
				event = logger.Log.Error()
				if v.Error != nil {
					event = event.Err(v.Error)
				}
			} else if v.Status >= 400 {
				event = logger.Log.Warn()
				if v.Error != nil {
					event = event.Err(v.Error)
				}
			} else {
				event = logger.Log.Info()
			}

			loggedURI := v.URI
			if qIdx := strings.Index(loggedURI, "?"); qIdx != -1 {
				loggedURI = loggedURI[:qIdx] + "?[REDACTED]"
			}

			event.
				Int("status", v.Status).
				Str("method", v.Method).
				Str("uri", loggedURI).
				Str("ip", v.RemoteIP).
				Str("peer_ip", echo.ExtractIPDirect()(c.Request())).
				Str("request_id", c.Response().Header().Get(echo.HeaderXRequestID)).
				Str("user_agent", c.Request().UserAgent()).
				Str("route", c.Path()).
				Bool("slow_request", v.Latency >= 400*time.Millisecond).
				Str("latency", v.Latency.String()).
				Msg("request")
			return nil
		},
	}))
	e.Use(middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: middleware.NewRateLimiterMemoryStore(rate.Limit(20)),
		DenyHandler: func(c echo.Context, identifier string, err error) error {
			c.Response().Header().Set("Retry-After", "1")
			return echo.NewHTTPError(http.StatusTooManyRequests, "rate limit exceeded")
		},
	}))

	e.Use(middleware.Recover()) // Catches panics and return 500 error instead of crashing the server

	allowedOrigins := []string{
		"http://localhost:3000",
		"http://localhost:8080",
		"https://pushpostvault.com",
		"https://www.pushpostvault.com",
	}
	if cfg.Server.AllowedOrigins != "" {
		for _, o := range strings.Split(cfg.Server.AllowedOrigins, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				allowedOrigins = append(allowedOrigins, trimmed)
			}
		}
	}
	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		AllowOriginFunc: func(origin string) (bool, error) {
			for _, allowed := range allowedOrigins {
				if origin == allowed {
					return true, nil
				}
			}
			if strings.HasSuffix(origin, ".pushpostvault.com") || origin == "https://pushpostvault.com" {
				return true, nil
			}
			return false, nil
		},
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With"},
		AllowCredentials: true,
	}))

	s := &Server{
		echo:   e,
		config: cfg,
		db:     db,
	}

	s.registerRoutes()

	return s
}

func (s *Server) Start() error {
	port := s.config.Server.Port
	if port == "" {
		port = "8080"
	}

	logger.Log.Info().Str("port", port).Str("env", s.config.App.Env).Msg("🚀 PushPort server starting")

	return s.echo.Start(":" + port)
}
