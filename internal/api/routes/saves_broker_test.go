package routes

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestBrokerDaemonBoundary(t *testing.T) {
	raw, err := os.ReadFile("../../../docker/jetstream-spaces/compose.yaml")
	require.NoError(t, err)
	var cfg struct {
		Services map[string]struct {
			NetworkMode string `yaml:"network_mode"`
			Ports       []any
			Environment map[string]string
			Secrets     []string
			Logging     struct{ Driver string }
			Command     any
			Entrypoint  any
		}
		Secrets map[string]struct{ File string }
	}
	require.NoError(t, yaml.Unmarshal(raw, &cfg))
	require.Len(t, cfg.Services, 1)
	s := cfg.Services["spaces"]
	require.Regexp(t, `^container:\$\{SPACES_NAMESPACE:\?[^}]+\}$`, s.NetworkMode)
	require.Empty(t, s.Ports)
	require.Nil(t, s.Command, "no flags overriding listener settings")
	require.Nil(t, s.Entrypoint)
	require.Equal(t, "127.0.0.1:3002", s.Environment["JETSTREAM_SPACES_ADDR"])                // coves:allow-host-literal: private archive
	require.Equal(t, "127.0.0.1:3004", s.Environment["JETSTREAM_SPACES_NOTIFICATION_LISTEN"]) // coves:allow-host-literal: private callbacks
	require.Equal(t, "none", s.Logging.Driver)
	require.Equal(t, "/run/secrets/broker", s.Environment["JETSTREAM_SPACES_BROKER_TOKEN_FILE"])
	require.NotContains(t, s.Environment, "JETSTREAM_SPACES_BROKER_TOKEN")
	require.Equal(t, []string{"broker"}, s.Secrets)
	require.Regexp(t, `^\$\{BROKER_FILE:\?[^}]+\}$`, cfg.Secrets["broker"].File)
}

// Evaluate the dedicated example's allowlist, not the production virtual hosts.
// Restrict the test parser to one named literal matcher and one direct proxy:
// widening that grammar requires checking the new routing semantics too.
func TestBrokerCallbackBoundary(t *testing.T) {
	raw, err := os.ReadFile("../../../docker/jetstream-spaces/Caddyfile")
	require.NoError(t, err)
	var lines []caddyLine
	for line := range strings.SplitSeq(string(raw), "\n") {
		if l := splitCaddyComment(line); l.code != "" {
			lines = append(lines, l)
		}
	}
	blocks := caddyBlocks(t, lines)
	require.Len(t, blocks, 2)
	require.Empty(t, blocks[0].address)
	// Caddy otherwise sorts respond ahead of reverse_proxy, shadowing both callbacks.
	var global []string
	for _, line := range blocks[0].lines {
		global = append(global, strings.Join(strings.Fields(line.code), " "))
	}
	require.Equal(t, []string{"order respond after reverse_proxy", "log {", "output discard", "}"}, global)
	site := blocks[1]
	require.Regexp(t, `^https://[a-z0-9.-]+$`, site.address)
	var methods, paths []string
	for _, l := range subBlock(t, site.lines, "@callbacks {") {
		fields := strings.Fields(l.code)
		switch fields[0] {
		case "method":
			methods = append(methods, fields[1:]...)
		case "path":
			paths = append(paths, fields[1:]...)
		default:
			t.Fatalf("unmodelled callback matcher %q", l.code)
		}
	}
	var destinations, responses []string
	for _, l := range site.lines {
		switch strings.Fields(l.code)[0] {
		case "reverse_proxy":
			fields := strings.Fields(l.code)
			require.Len(t, fields, 3)
			require.Equal(t, "@callbacks", fields[1], "no unguarded private route")
			destinations = append(destinations, fields[2])
		case "respond":
			responses = append(responses, strings.Fields(l.code)[1:]...)
		case "@callbacks", "method", "path", "}":
		default:
			t.Fatalf("unmodelled public directive %q", l.code)
		}
	}
	require.Equal(t, []string{"404"}, responses)
	require.Equal(t, []string{"127.0.0.1:3004"}, destinations) // coves:allow-host-literal: isolated notification listener
	require.Equal(t, []string{"POST"}, methods)
	require.ElementsMatch(t, []string{"/xrpc/com.atproto.space.confirmRegistration", "/xrpc/com.atproto.space.notifySpaceUpdate"}, paths)
}
