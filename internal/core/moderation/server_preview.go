package moderation

import (
	"net/url"
	"strings"

	"Coves/internal/validation"
)

const (
	ServerKindPDS         = "pds"
	ServerKindActivityPub = "activitypub"
)

// ServerBanPreview describes a local rule's current impact without writing it.
type ServerBanPreview struct {
	Kind              string `json:"kind"`
	Hostname          string `json:"hostname"`
	Scope             string `json:"scope"`
	KnownAccountCount int    `json:"knownAccountCount"`
	SharedBridge      bool   `json:"sharedBridge"`
}

// NormalizeServerHostname is for exact comparisons only. Local PDS endpoints
// can use localhost. Nothing here connects to the supplied host.
func NormalizeServerHostname(kind, host string) (string, error) {
	host = strings.TrimSuffix(host, ".")
	if kind == ServerKindPDS && strings.EqualFold(host, "localhost") {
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
	host, err := NormalizeServerHostname(ServerKindPDS, u.Hostname())
	if err != nil {
		return ""
	}
	return host
}
