package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
)

// WithFrontendClientIP accepts an IP attested by our frontend server, never a
// raw XFF entry. The secret authenticates this hop; it grants no user permissions.
// Invalid/missing attestations use the normal configured proxy/direct fallback.
func WithFrontendClientIP(fallback echo.IPExtractor, secret string) (echo.IPExtractor, error) {
	if secret == "" {
		return fallback, nil
	}
	if len(secret) < 32 {
		return nil, fmt.Errorf("frontend proxy secret must contain at least 32 characters")
	}
	expected := sha256.Sum256([]byte(secret))
	return func(req *http.Request) string {
		provided := sha256.Sum256([]byte(req.Header.Get("X-ByteVault-Proxy-Secret")))
		if subtle.ConstantTimeCompare(expected[:], provided[:]) == 1 {
			if ip := net.ParseIP(strings.TrimSpace(req.Header.Get("X-ByteVault-Client-IP"))); ip != nil {
				return ip.String()
			}
		}
		return fallback(req)
	}, nil
}
