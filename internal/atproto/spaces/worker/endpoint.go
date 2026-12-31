// Package worker validates private Jetstream Spaces listeners. These rules
// never apply to public PDS or Space authority endpoints.
package worker

import (
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

type Network uint8

const (
	Loopback Network = iota
	Private
)

var errRoot = errors.New("invalid private Spaces worker root")

// Root accepts literal addresses only. A broker must not resolve a name
// differently between configuration, authorization and archive delivery.
func (network Network) Root(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		strings.ContainsAny(raw, "?#") || (u.EscapedPath() != "" && u.EscapedPath() != "/") || strings.HasSuffix(u.Host, ":") {
		return nil, errRoot
	}
	ip, err := netip.ParseAddr(u.Hostname())
	allowed := ip.IsLoopback() || (network == Private && (ip.IsPrivate() || ip.IsLinkLocalUnicast()))
	if err != nil || ip.Zone() != "" || !allowed {
		return nil, errRoot
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errRoot
		}
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}
