package middleware

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
)

// NewClientIPExtractor trusts forwarding headers only from explicitly configured
// proxies. The public edge must overwrite client-supplied forwarding headers.
func NewClientIPExtractor(cidrs, header string) (echo.IPExtractor, error) {
	header = strings.TrimSpace(header)
	options := []echo.TrustOption{echo.TrustLoopback(false), echo.TrustLinkLocal(false), echo.TrustPrivateNet(false)}
	var networks []*net.IPNet
	for _, value := range strings.Split(cidrs, ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		_, network, err := net.ParseCIDR(value)
		if err != nil || network == nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR %q", value)
		}
		if ones, _ := network.Mask.Size(); ones == 0 {
			return nil, fmt.Errorf("trusted proxies must not include all addresses")
		}
		networks = append(networks, network)
		options = append(options, echo.TrustIPRange(network))
	}
	direct := echo.ExtractIPDirect()
	switch strings.ToLower(strings.TrimSpace(header)) {
	case "", "x-forwarded-for":
		return echo.ExtractIPFromXFFHeader(options...), nil
	case "cf-connecting-ip", "x-real-ip":
		return func(req *http.Request) string {
			peer := direct(req)
			for _, network := range networks {
				if network.Contains(net.ParseIP(peer)) {
					if ip := net.ParseIP(strings.TrimSpace(req.Header.Get(header))); ip != nil {
						return ip.String()
					}
					break
				}
			}
			return peer
		}, nil
	default:
		return nil, fmt.Errorf("unsupported client IP header %q", header)
	}
}
