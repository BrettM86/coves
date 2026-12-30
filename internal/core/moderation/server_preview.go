package moderation

import (
	"net/url"
	"strings"

	"Coves/internal/validation"
)

// ServerBanPreview describes a local rule's current impact without writing it.
type ServerBanPreview struct {
	Hostname                string `json:"hostname"`
	Scope                   string `json:"scope"`
	KnownAccountCount       int    `json:"knownAccountCount"`
	PDSAccountCount         int    `json:"pdsAccountCount"`
	ActivityPubAccountCount int    `json:"activityPubAccountCount"`
	SharedBridge            bool   `json:"sharedBridge"`
}

// NormalizeServerHostname is for exact comparisons only. Local PDS endpoints
// can use localhost. Nothing here connects to the supplied host.
func NormalizeServerHostname(host string) (string, error) {
	host = strings.TrimSuffix(host, ".")
	// EqualFold alone would also accept a non-ASCII long s.
	if len(host) == len("localhost") && strings.EqualFold(host, "localhost") {
		return "localhost", nil
	}
	return validation.NormalizeDomain(host)
}

// ServerPDSHostname extracts the hostname, regardless of the endpoint port.
func ServerPDSHostname(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return ""
	}
	host, err := NormalizeServerHostname(u.Hostname())
	if err != nil {
		return ""
	}
	return host
}
