package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The dev document server's wiring spans docker-compose.dev.yml, the nginx
// config it mounts and .env.dev. These tests check only the points where those
// files must agree; nginx itself is not run at T0.

type devComposeMount struct{ source, target string }

type devComposeService struct {
	name        string
	networks    map[string][]string // network name -> aliases
	mounts      []devComposeMount
	ports       []string
	environment map[string]string
	dependsOn   map[string]string // service -> condition
	scriptText  string            // entrypoint and command, joined
}

func loadDevComposeServices(t *testing.T) map[string]devComposeService {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.dev.yml"))
	if err != nil {
		t.Fatalf("read docker-compose.dev.yml: %v", err)
	}
	var compose struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("parse docker-compose.dev.yml: %v", err)
	}
	services := map[string]devComposeService{}
	for name, body := range compose.Services {
		service := devComposeService{
			name:        name,
			networks:    map[string][]string{},
			environment: map[string]string{},
			dependsOn:   map[string]string{},
		}
		switch networks := body["networks"].(type) {
		case []any:
			for _, network := range networks {
				service.networks[fmt.Sprint(network)] = nil
			}
		case map[string]any:
			for network, settings := range networks {
				var aliases []string
				if settingsMap, ok := settings.(map[string]any); ok {
					if list, ok := settingsMap["aliases"].([]any); ok {
						for _, alias := range list {
							aliases = append(aliases, fmt.Sprint(alias))
						}
					}
				}
				service.networks[network] = aliases
			}
		}
		if volumes, ok := body["volumes"].([]any); ok {
			for _, volume := range volumes {
				switch volume := volume.(type) {
				case string:
					parts := strings.Split(volume, ":")
					if len(parts) >= 2 {
						service.mounts = append(service.mounts, devComposeMount{source: parts[0], target: parts[1]})
					}
				case map[string]any:
					service.mounts = append(service.mounts, devComposeMount{
						source: fmt.Sprint(volume["source"]), target: fmt.Sprint(volume["target"]),
					})
				}
			}
		}
		if ports, ok := body["ports"].([]any); ok {
			for _, port := range ports {
				if port, ok := port.(string); ok {
					service.ports = append(service.ports, strings.TrimSuffix(port, "/tcp"))
				}
			}
		}
		switch environment := body["environment"].(type) {
		case map[string]any:
			for key, value := range environment {
				service.environment[key] = fmt.Sprint(value)
			}
		case []any:
			for _, entry := range environment {
				key, value, _ := strings.Cut(fmt.Sprint(entry), "=")
				service.environment[key] = value
			}
		}
		switch dependsOn := body["depends_on"].(type) {
		case []any:
			for _, dependency := range dependsOn {
				service.dependsOn[fmt.Sprint(dependency)] = "service_started"
			}
		case map[string]any:
			for dependency, settings := range dependsOn {
				condition := "service_started"
				if settingsMap, ok := settings.(map[string]any); ok && settingsMap["condition"] != nil {
					condition = fmt.Sprint(settingsMap["condition"])
				}
				service.dependsOn[dependency] = condition
			}
		}
		var script []string
		for _, key := range []string{"entrypoint", "command"} {
			switch value := body[key].(type) {
			case string:
				script = append(script, value)
			case []any:
				for _, part := range value {
					script = append(script, fmt.Sprint(part))
				}
			}
		}
		service.scriptText = strings.Join(script, "\n")
		services[name] = service
	}
	return services
}

// requiredDevEnvValue returns a .env.dev value the wiring is checked against.
func requiredDevEnvValue(t *testing.T, values map[string]string, key string) string {
	t.Helper()
	value := values[key]
	if value == "" {
		t.Fatalf(".env.dev does not set %s, which the dev document server wiring is checked against", key)
	}
	return value
}

// devServerDIDFront finds the service on the pds service's network whose
// network alias is the SERVER_DID host (point a).
func devServerDIDFront(t *testing.T, services map[string]devComposeService, didHost string) devComposeService {
	t.Helper()
	pds, ok := services["pds"]
	if !ok {
		t.Fatal("docker-compose.dev.yml has no pds service")
	}
	for name, service := range services {
		if name == "pds" {
			continue
		}
		for network, aliases := range service.networks {
			if _, shared := pds.networks[network]; !shared {
				continue
			}
			for _, alias := range aliases {
				if alias == didHost {
					return service
				}
			}
		}
	}
	t.Fatalf("no docker-compose.dev.yml service on the pds service's network %v has the network alias %q (the SERVER_DID host)",
		pds.networks, didHost)
	return devComposeService{}
}

type nginxDirective struct {
	name     string
	args     []string
	children []nginxDirective
}

// parseNginxConfig reads directives and blocks; it knows comments, quotes and
// braces and nothing of nginx semantics.
func parseNginxConfig(t *testing.T, text string) []nginxDirective {
	t.Helper()
	var tokens []string
	for _, line := range strings.Split(text, "\n") {
		for len(line) > 0 {
			line = strings.TrimLeft(line, " \t\r")
			if line == "" || line[0] == '#' {
				break
			}
			switch line[0] {
			case '{', '}', ';':
				tokens = append(tokens, line[:1])
				line = line[1:]
			case '"', '\'':
				end := strings.IndexByte(line[1:], line[0])
				if end < 0 {
					t.Fatalf("nginx config: unterminated quote in %q", line)
				}
				tokens = append(tokens, line[1:end+1])
				line = line[end+2:]
			default:
				end := strings.IndexAny(line, " \t\r{};#")
				if end < 0 {
					end = len(line)
				}
				tokens = append(tokens, line[:end])
				line = line[end:]
			}
		}
	}
	position := 0
	var parseBlock func() []nginxDirective
	parseBlock = func() []nginxDirective {
		var directives []nginxDirective
		for position < len(tokens) {
			if tokens[position] == "}" {
				position++
				return directives
			}
			directive := nginxDirective{name: tokens[position]}
			position++
			for position < len(tokens) && tokens[position] != ";" && tokens[position] != "{" {
				directive.args = append(directive.args, tokens[position])
				position++
			}
			if position < len(tokens) && tokens[position] == "{" {
				position++
				directive.children = parseBlock()
			} else {
				position++
			}
			directives = append(directives, directive)
		}
		return directives
	}
	return parseBlock()
}

type nginxServer struct {
	listens      [][]string // each listen directive's arguments
	didJSONAlias string     // alias of `location = /.well-known/did.json`, if any
}

func (s nginxServer) isSSL() bool {
	for _, listen := range s.listens {
		for _, arg := range listen[1:] {
			if arg == "ssl" {
				return true
			}
		}
	}
	return false
}

// nginxServers returns the server blocks of the config the front mounts at
// /etc/nginx/conf.d/default.conf.
func nginxServers(t *testing.T, front devComposeService) []nginxServer {
	t.Helper()
	var configSource string
	for _, mount := range front.mounts {
		if mount.target == "/etc/nginx/conf.d/default.conf" {
			configSource = mount.source
		}
	}
	if configSource == "" {
		t.Fatalf("service %s mounts no nginx config at /etc/nginx/conf.d/default.conf", front.name)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", configSource))
	if err != nil {
		t.Fatalf("read the nginx config %s mounted by %s: %v", configSource, front.name, err)
	}
	var servers []nginxServer
	var collect func([]nginxDirective)
	collect = func(directives []nginxDirective) {
		for _, directive := range directives {
			if directive.name != "server" {
				collect(directive.children)
				continue
			}
			var server nginxServer
			for _, child := range directive.children {
				switch {
				case child.name == "listen" && len(child.args) > 0:
					server.listens = append(server.listens, child.args)
				case child.name == "location" && len(child.args) == 2 &&
					child.args[0] == "=" && child.args[1] == "/.well-known/did.json":
					for _, setting := range child.children {
						if setting.name == "alias" && len(setting.args) == 1 {
							server.didJSONAlias = setting.args[0]
						}
					}
				}
			}
			servers = append(servers, server)
		}
	}
	collect(parseNginxConfig(t, string(raw)))
	return servers
}

// listenHostPort splits a listen directive's address into host and port; a
// bare port has no host.
func listenHostPort(address string) (string, string) {
	if host, port, err := net.SplitHostPort(address); err == nil {
		return host, port
	}
	return "", address
}

// devDocumentMountTarget returns where the front bind-mounts the directory of
// SERVER_DID_DOCUMENT_PATH (point b, compose half).
func devDocumentMountTarget(t *testing.T, front devComposeService, documentPath string) string {
	t.Helper()
	documentDirectory := path.Clean(path.Dir(documentPath))
	for _, mount := range front.mounts {
		if (strings.HasPrefix(mount.source, "./") || strings.HasPrefix(mount.source, "../")) &&
			path.Clean(mount.source) == documentDirectory {
			return mount.target
		}
	}
	t.Fatalf("service %s does not bind-mount ./%s (the directory of SERVER_DID_DOCUMENT_PATH); mounts %v",
		front.name, documentDirectory, front.mounts)
	return ""
}

// devCertificateGenerator finds the CA volume behind the pds service's
// NODE_EXTRA_CA_CERTS and the other service that mounts it and issues the
// certificate (the one whose script sets a subjectAltName).
func devCertificateGenerator(t *testing.T, services map[string]devComposeService) devComposeService {
	t.Helper()
	pds := services["pds"]
	caFile := pds.environment["NODE_EXTRA_CA_CERTS"]
	if caFile == "" {
		t.Fatal("the pds service does not set NODE_EXTRA_CA_CERTS")
	}
	var caVolume string
	for _, mount := range pds.mounts {
		isNamedVolume := !strings.HasPrefix(mount.source, ".") && !strings.HasPrefix(mount.source, "/")
		if isNamedVolume && strings.HasPrefix(caFile, strings.TrimSuffix(mount.target, "/")+"/") {
			caVolume = mount.source
		}
	}
	if caVolume == "" {
		t.Fatalf("NODE_EXTRA_CA_CERTS=%q is not under a named volume the pds service mounts; mounts %v", caFile, pds.mounts)
	}
	for name, service := range services {
		if name == "pds" || !strings.Contains(service.scriptText, "subjectAltName") {
			continue
		}
		for _, mount := range service.mounts {
			if mount.source == caVolume {
				return service
			}
		}
	}
	t.Fatalf("no certificate-generating service (a script setting subjectAltName) mounts %q, the volume holding the pds's NODE_EXTRA_CA_CERTS", caVolume)
	return devComposeService{}
}

// TestDevCompose_ServesTheDevServerDIDDocument pins the dev document server's
// cross-file wiring against .env.dev.
func TestDevCompose_ServesTheDevServerDIDDocument(t *testing.T) {
	env := committedEnvValues(t, ".env.dev")
	services := loadDevComposeServices(t)

	didHost := func(t *testing.T) string {
		t.Helper()
		return strings.TrimPrefix(requiredDevEnvValue(t, env, "SERVER_DID"), "did:web:")
	}

	t.Run("a front service carries the SERVER_DID host as an alias on the pds network", func(t *testing.T) {
		devServerDIDFront(t, services, didHost(t))
	})

	t.Run("b both nginx servers alias the did.json route into the bind-mounted document directory", func(t *testing.T) {
		front := devServerDIDFront(t, services, didHost(t))
		target := devDocumentMountTarget(t, front, requiredDevEnvValue(t, env, "SERVER_DID_DOCUMENT_PATH"))
		want := strings.TrimSuffix(target, "/") + "/did.json"
		servedSSL, servedPlain := false, false
		for _, server := range nginxServers(t, front) {
			if server.didJSONAlias != want {
				continue
			}
			if server.isSSL() {
				servedSSL = true
			} else if len(server.listens) > 0 {
				servedPlain = true
			}
		}
		if !servedSSL {
			t.Errorf("no ssl nginx server has `location = /.well-known/did.json` with `alias %s`", want)
		}
		if !servedPlain {
			t.Errorf("no plain nginx server has `location = /.well-known/did.json` with `alias %s`", want)
		}
	})

	t.Run("c the ssl listener is 443 on the network and the plain listener is published at the document URL port", func(t *testing.T) {
		front := devServerDIDFront(t, services, didHost(t))
		documentURL, err := url.Parse(requiredDevEnvValue(t, env, "SERVER_DID_DOCUMENT_URL"))
		if err != nil {
			t.Fatalf("SERVER_DID_DOCUMENT_URL: %v", err)
		}
		sslListeners, publishedPlain := 0, false
		var plainPorts []string
		for _, server := range nginxServers(t, front) {
			for _, listen := range server.listens {
				host, port := listenHostPort(listen[0])
				if server.isSSL() {
					sslListeners++
					if port != "443" {
						t.Errorf("ssl listen %q is not port 443", listen[0])
					}
					if host == "127.0.0.1" || host == "localhost" || host == "::1" {
						t.Errorf("ssl listen %q is bound to loopback, so the pds container cannot reach it", listen[0])
					}
					continue
				}
				plainPorts = append(plainPorts, port)
				for _, published := range front.ports {
					if published == "127.0.0.1:"+documentURL.Port()+":"+port {
						publishedPlain = true
					}
				}
			}
		}
		if sslListeners == 0 {
			t.Error("the nginx config has no ssl listener")
		}
		if !publishedPlain {
			t.Errorf("no plain listener (ports %v) is published as 127.0.0.1:%s:<port>; %s publishes %v",
				plainPorts, documentURL.Port(), front.name, front.ports)
		}
	})

	t.Run("d the pds trusts a CA from a volume shared with the cert generator and waits for the healthy front", func(t *testing.T) {
		devCertificateGenerator(t, services)
		front := devServerDIDFront(t, services, didHost(t))
		if condition := services["pds"].dependsOn[front.name]; condition != "service_healthy" {
			t.Errorf("pds depends_on %s with condition %q, want service_healthy", front.name, condition)
		}
	})

	t.Run("e the certificate names the SERVER_DID host", func(t *testing.T) {
		generator := devCertificateGenerator(t, services)
		if want := "DNS:" + didHost(t); !strings.Contains(generator.scriptText, want) {
			t.Errorf("certificate generator %s does not set subjectAltName %s", generator.name, want)
		}
	})

	t.Run("f the pds service handle domains default starts with the user domain and lists the dev DID domain", func(t *testing.T) {
		value := services["pds"].environment["PDS_SERVICE_HANDLE_DOMAINS"]
		defaultValue := value
		if _, fallback, found := strings.Cut(value, ":-"); found {
			defaultValue = strings.TrimSuffix(fallback, "}")
		}
		var domains []string
		for _, domain := range strings.Split(defaultValue, ",") {
			domains = append(domains, strings.TrimSpace(domain))
		}
		if domains[0] != ".local.coves.dev" {
			t.Errorf("pds PDS_SERVICE_HANDLE_DOMAINS default %q does not start with .local.coves.dev, the user handle domain (value %q)", defaultValue, value)
		}
		if !slices.Contains(domains, ".dev-server.coves.dev") {
			t.Errorf("pds PDS_SERVICE_HANDLE_DOMAINS default %q does not list .dev-server.coves.dev (value %q)", defaultValue, value)
		}
	})
}
