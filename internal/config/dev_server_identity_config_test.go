package config

import (
	"net"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// devServerDID is the dev stack's own server identity: a dev-only did:web
// whose document the dev stack serves, never production's coves.social.
const devServerDID = "did:web:dev-server.coves.dev"

// devServerDocumentTarget is where DID_WEB_HOSTS sends the dev DID's document
// fetch: the plain-http listener the dev document server publishes on the host.
const devServerDocumentTarget = "127.0.0.1:3003" // coves:allow-host-literal: the expected DID_WEB_HOSTS target, a config value asserted on, never dialled

// devServerDocumentPath is the committed SERVER_DID_DOCUMENT_PATH: the
// gitignored directory the dev document server bind-mounts.
const devServerDocumentPath = "data/dev-server-did/did.json"

var urlInValue = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^,\s"']+`)

// isCovesSocial reports whether host is coves.social or one of its subdomains.
func isCovesSocial(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "coves.social" || strings.HasSuffix(host, ".coves.social")
}

// firstServiceHandleDomain mirrors the PDS's choice of service domain for a
// handle: the FIRST entry of PDS_SERVICE_HANDLE_DOMAINS the handle ends in
// (serviceHandleDomains.find(d => handle.endsWith(d))). The PDS then refuses the
// handle if what is left in front of that entry is not exactly one label, so
// this returns "" in that case and when no entry matches.
func firstServiceHandleDomain(domains []string, handle string) string {
	for _, domain := range domains {
		prefix, found := strings.CutSuffix(handle, domain)
		if !found {
			continue
		}
		if prefix == "" || strings.Contains(prefix, ".") {
			return ""
		}
		return domain
	}
	return ""
}

// mappingTargetHost returns the host part of a host:port mapping target.
func mappingTargetHost(target string) string {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return target
	}
	return host
}

// isLoopbackTarget reports whether a host:port mapping target names localhost
// or a loopback IP address.
func isLoopbackTarget(target string) bool {
	host := strings.ToLower(mappingTargetHost(target))
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// TestDevEnvFiles_ServerIdentityIsTheDevDIDWeb pins the dev stack's server
// identity in both committed dev env files: config loads them with the dev
// did:web, its document resolves to the dev document server, new dev
// community handles fall under a PDS service domain, and nothing names
// production's coves.social as a URL host or a resolution target.
func TestDevEnvFiles_ServerIdentityIsTheDevDIDWeb(t *testing.T) {
	for _, file := range []string{".env.dev", ".env.dev.example"} {
		t.Run(file, func(t *testing.T) {
			values := committedEnvValues(t, file)

			ClearEnvForTest(t)
			for key, value := range values {
				t.Setenv(key, value)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load with %s: %v", file, err)
			}

			if cfg.Instance.DID != devServerDID {
				t.Errorf("Instance.DID = %q, want %q", cfg.Instance.DID, devServerDID)
			}

			documentURL := values["SERVER_DID_DOCUMENT_URL"]
			parsedDocumentURL, err := url.Parse(documentURL)
			if documentURL == "" || err != nil {
				t.Errorf("SERVER_DID_DOCUMENT_URL = %q does not parse as a URL (err %v)", documentURL, err)
			} else if parsedDocumentURL.Host != devServerDocumentTarget {
				t.Errorf("SERVER_DID_DOCUMENT_URL host:port = %q, want %q", parsedDocumentURL.Host, devServerDocumentTarget)
			}
			devHost := strings.TrimPrefix(devServerDID, "did:web:")
			if got := cfg.Identity.DIDWebHosts[devHost]; got != devServerDocumentTarget {
				t.Errorf("DID_WEB_HOSTS[%q] = %q, want %q (the host:port of SERVER_DID_DOCUMENT_URL)", devHost, got, devServerDocumentTarget)
			} else if parsedDocumentURL != nil && got != parsedDocumentURL.Host {
				t.Errorf("DID_WEB_HOSTS[%q] = %q, but SERVER_DID_DOCUMENT_URL is served from %q", devHost, got, parsedDocumentURL.Host)
			}

			var serviceDomains []string
			for _, domain := range strings.Split(values["PDS_SERVICE_HANDLE_DOMAINS"], ",") {
				if domain = strings.TrimSpace(domain); domain != "" {
					serviceDomains = append(serviceDomains, domain)
				}
			}
			listed := false
			for _, domain := range serviceDomains {
				if domain == "."+cfg.Instance.Domain {
					listed = true
				}
			}
			if !listed {
				t.Errorf("PDS_SERVICE_HANDLE_DOMAINS %q does not list %q (\".\" + Instance.Domain)", serviceDomains, "."+cfg.Instance.Domain)
			}
			// The PDS (describeServer availableUserDomains, which sign-up
			// shows) and tests/testkit take the FIRST entry as the user handle
			// domain, so it must be the user domain, not the dev DID domain.
			if len(serviceDomains) == 0 || serviceDomains[0] != ".local.coves.dev" {
				t.Errorf("first PDS_SERVICE_HANDLE_DOMAINS entry of %q is not %q (the user handle domain)", serviceDomains, ".local.coves.dev")
			}
			for _, firstMatch := range []struct{ handle, want string }{
				{"news.dev-server.coves.dev", ".dev-server.coves.dev"},
				{"testuser123.local.coves.dev", ".local.coves.dev"},
			} {
				if got := firstServiceHandleDomain(serviceDomains, firstMatch.handle); got != firstMatch.want {
					t.Errorf("first PDS_SERVICE_HANDLE_DOMAINS entry for %q = %q, want %q (domains %q)",
						firstMatch.handle, got, firstMatch.want, serviceDomains)
				}
			}

			if isCovesSocial(strings.TrimPrefix(cfg.Instance.DID, "did:web:")) {
				t.Errorf("SERVER_DID %q names coves.social", cfg.Instance.DID)
			}
			for key, value := range values {
				for _, raw := range urlInValue.FindAllString(value, -1) {
					parsed, err := url.Parse(raw)
					if err != nil {
						continue
					}
					if isCovesSocial(parsed.Hostname()) {
						t.Errorf("%s names a coves.social URL: %q", key, raw)
					}
				}
			}
			for host, target := range cfg.Identity.DIDWebHosts {
				if isCovesSocial(host) || isCovesSocial(mappingTargetHost(target)) {
					t.Errorf("DID_WEB_HOSTS maps %q=%q, which names coves.social", host, target)
				}
			}
			// Legacy .coves.social suffix keys stay for dev communities created
			// before the dev server identity; only fetch targets are forbidden
			// from naming coves.social, so those keys must resolve locally.
			for suffix, target := range cfg.Identity.WellKnownHosts {
				if isCovesSocial(mappingTargetHost(target)) {
					t.Errorf("HANDLE_WELL_KNOWN_HOSTS sends %q to %q, which is coves.social", suffix, target)
				}
				if isCovesSocial(suffix) && !isLoopbackTarget(target) {
					t.Errorf("HANDLE_WELL_KNOWN_HOSTS sends legacy %q to %q, want a loopback target", suffix, target)
				}
			}
			// New communities get <name>.dev-server.coves.dev handles; the
			// AppView must verify them at the local PDS, never publicly.
			const newCommunityHandle = "news.dev-server.coves.dev"
			const localPDS = "localhost:3001" // coves:allow-host-literal: the expected HANDLE_WELL_KNOWN_HOSTS target, a config value asserted on, never dialled
			communityHandleTarget, matchedSuffix := "", ""
			for suffix, target := range cfg.Identity.WellKnownHosts {
				// config requires a leading dot, so a suffix match is a
				// label-boundary match; the longest match wins, deterministically.
				if strings.HasPrefix(suffix, ".") && strings.HasSuffix(newCommunityHandle, suffix) && len(suffix) > len(matchedSuffix) {
					communityHandleTarget, matchedSuffix = target, suffix
				}
			}
			if communityHandleTarget != localPDS {
				t.Errorf("HANDLE_WELL_KNOWN_HOSTS sends %q to %q, want %q (the local PDS); entries %v",
					newCommunityHandle, communityHandleTarget, localPDS, cfg.Identity.WellKnownHosts)
			}

			for _, key := range []string{"SERVER_HANDLE", "SERVER_REPO_PASSWORD"} {
				if values[key] == "" {
					t.Errorf("%s does not set %s", file, key)
				}
			}
			if got := values["SERVER_DID_DOCUMENT_PATH"]; got != devServerDocumentPath {
				t.Errorf("SERVER_DID_DOCUMENT_PATH = %q, want %q", got, devServerDocumentPath)
			}
			// The setup command writes these two into the gitignored
			// .env.dev.server-account; config requires both or neither.
			for _, key := range []string{"LABEL_SIGNING_KEY", "SERVER_ATPROTO_PUBLIC_KEY"} {
				if value, set := values[key]; set {
					t.Errorf("%s sets %s=%q; it must stay unset in the committed file", file, key, value)
				}
			}
		})
	}
}
