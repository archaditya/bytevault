package middleware_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/archaditya/bytevault/internal/middleware"
	"github.com/labstack/echo/v4"
)

func TestFrontendClientIPAuthentication(t *testing.T) {
	secret := strings.Repeat("s", 64)
	fallback := echo.ExtractIPDirect()
	extract, err := middleware.WithFrontendClientIP(fallback, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, suppliedSecret, ip, want string }{
		{"valid", secret, "203.0.113.8", "203.0.113.8"},
		{"missing secret", "", "203.0.113.8", "192.0.2.1"},
		{"wrong secret", strings.Repeat("x", 64), "203.0.113.8", "192.0.2.1"},
		{"invalid IP", secret, "invalid", "192.0.2.1"},
		{"multiple IPs", secret, "203.0.113.8,198.51.100.77", "192.0.2.1"},
		{"IPv6", secret, "2001:db8::8", "2001:db8::8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "192.0.2.1:80"
			req.Header.Set("X-Forwarded-For", "198.51.100.77")
			req.Header.Set("X-ByteVault-Client-IP", tc.ip)
			req.Header.Set("X-ByteVault-Proxy-Secret", tc.suppliedSecret)
			if got := extract(req); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
	if _, err := middleware.WithFrontendClientIP(fallback, "short"); err == nil {
		t.Fatal("accepted short secret")
	}
	disabled, err := middleware.WithFrontendClientIP(fallback, "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.1:80"
	req.Header.Set("X-ByteVault-Client-IP", "203.0.113.8")
	req.Header.Set("X-ByteVault-Proxy-Secret", secret)
	if got := disabled(req); got != "192.0.2.1" {
		t.Fatalf("disabled attestation accepted %s", got)
	}
}

func TestClientIPTrustBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, proxies, header, peer, xff, cf, want string
	}{
		{"direct ignores spoofed headers", "", "", "192.0.2.4:80", "198.51.100.1", "198.51.100.2", "192.0.2.4"},
		{"trusted XFF chain", "127.0.0.1/32,192.0.2.0/24", "X-Forwarded-For", "127.0.0.1:80", "203.0.113.1, 198.51.100.4, 192.0.2.7", "", "198.51.100.4"},
		{"untrusted private peer", "127.0.0.1/32", "", "10.0.0.1:80", "198.51.100.4", "", "10.0.0.1"},
		{"CF spoof ignored", "127.0.0.1/32", "CF-Connecting-IP", "192.0.2.4:80", "", "198.51.100.4", "192.0.2.4"},
		{"invalid CF ignored", "127.0.0.1/32", "CF-Connecting-IP", "127.0.0.1:80", "", "invalid", "127.0.0.1"},
		{"IPv6 chain", "::1/128", "", "[::1]:80", "2001:db8::7", "", "2001:db8::7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extract, err := middleware.NewClientIPExtractor(tc.proxies, tc.header)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", tc.xff)
			req.Header.Set("CF-Connecting-IP", tc.cf)
			if got := extract(req); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	for _, cidrs := range []string{"invalid", "0.0.0.0/0", "::/0"} {
		if _, err := middleware.NewClientIPExtractor(cidrs, ""); err == nil {
			t.Fatalf("accepted %q", cidrs)
		}
	}
}

func TestMetadataLimitIsolationAndAlertThrottle(t *testing.T) {
	e := echo.New()
	e.IPExtractor = echo.ExtractIPDirect()
	var alerts atomic.Int32
	alerted := make(chan struct{}, 2)
	limit := middleware.EphemeralMetadataLimit(func(_ context.Context, _, ref string) error {
		if len(ref) != 16 {
			t.Errorf("unexpected share reference %q", ref)
		}
		alerts.Add(1)
		alerted <- struct{}{}
		return nil
	})
	var handled atomic.Int32
	e.GET("/metadata/:token", func(c echo.Context) error { handled.Add(1); return c.NoContent(http.StatusOK) }, limit)
	request := func(peer, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/metadata/"+token, nil)
		req.RemoteAddr = peer
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < 120; i++ {
		if rec := request("192.0.2.1:80", "share-a"); rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	for i := 0; i < 10; i++ {
		rec := request("192.0.2.1:80", "share-a")
		if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("missing rate limit: %d", rec.Code)
		}
	}
	if handled.Load() != 120 {
		t.Fatal("blocked request reached handler")
	}
	if request("192.0.2.2:80", "share-a").Code != 200 || request("192.0.2.1:80", "share-b").Code != 200 {
		t.Fatal("limit leaked across clients or shares")
	}
	select {
	case <-alerted:
	case <-time.After(time.Second):
		t.Fatal("no admin alert")
	}
	if alerts.Load() != 1 {
		t.Fatalf("alert flood: %d", alerts.Load())
	}
}
