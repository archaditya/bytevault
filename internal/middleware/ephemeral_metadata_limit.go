package middleware

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/archaditya/bytevault/internal/logger"
	"github.com/labstack/echo/v4"
)

const metadataWindow = 5 * time.Minute
const metadataRequestLimit = 120
const maxMetadataVisitors = 4096

type metadataVisitor struct {
	start time.Time
	count int
}

// EphemeralMetadataLimit bounds sustained polling per client and share. Like the
// global Echo limiter, its counters are per API process, not shared across replicas.
// notify is throttled globally to one alert per minute to avoid notification floods.
func EphemeralMetadataLimit(notify func(context.Context, string, string) error) echo.MiddlewareFunc {
	var mu sync.Mutex
	visitors := make(map[string]metadataVisitor)
	var lastCleanup, lastAlert time.Time
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			now := time.Now()
			ip := c.RealIP()
			shareRef := fmt.Sprintf("%x", sha256.Sum256([]byte(c.Param("token"))))[:16]
			key := ip + ":" + shareRef
			mu.Lock()
			if now.Sub(lastCleanup) >= time.Minute {
				for k, v := range visitors {
					if now.Sub(v.start) >= metadataWindow {
						delete(visitors, k)
					}
				}
				lastCleanup = now
			}
			visitor, exists := visitors[key]
			if now.Sub(visitor.start) >= metadataWindow {
				visitor = metadataVisitor{start: now}
			}
			capacityReached := !exists && len(visitors) >= maxMetadataVisitors
			allowed := !capacityReached && visitor.count < metadataRequestLimit
			if allowed {
				visitor.count++
				visitors[key] = visitor
			}
			alert := !allowed && now.Sub(lastAlert) >= time.Minute
			if alert {
				lastAlert = now
			}
			retryAfter := int(metadataWindow.Seconds())
			if !capacityReached {
				retryAfter = int(visitor.start.Add(metadataWindow).Sub(now).Seconds()) + 1
			}
			mu.Unlock()
			if allowed {
				return next(c)
			}
			if alert {
				logger.Log.Warn().Str("event", "ephemeral_metadata_rate_limit").Str("ip", ip).
					Str("share_ref", shareRef).Msg("Sustained instant-share metadata traffic blocked")
				if notify != nil {
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						if err := notify(ctx, ip, shareRef); err != nil {
							logger.Log.Error().Err(err).Msg("Failed to deliver instant-share traffic alert")
						}
					}()
				}
			}
			c.Response().Header().Set("Retry-After", strconv.Itoa(retryAfter))
			return echo.NewHTTPError(http.StatusTooManyRequests, "Too many transfer checks. Please wait before trying again.")
		}
	}
}
