package config

import (
	"net/url"
	"strings"
)

// CleanGatewayURL is a gateway_url as the bridge keeps it, ws:// or wss://
// with a host and nothing after its path, without a trailing slash; ok false
// for anything else.
func CleanGatewayURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "wss" && u.Scheme != "ws") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	return strings.TrimRight(u.String(), "/"), true
}

// GatewayHTTPS is gateway_url's https:// form (http:// for a ws:// one),
// where its plain HTTP routes are.
func GatewayHTTPS(gatewayURL string) string {
	u, ok := CleanGatewayURL(gatewayURL)
	if !ok {
		return ""
	}
	if rest, found := strings.CutPrefix(u, "wss://"); found {
		return "https://" + rest
	}
	return "http://" + strings.TrimPrefix(u, "ws://")
}
