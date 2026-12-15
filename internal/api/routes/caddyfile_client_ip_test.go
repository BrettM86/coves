package routes

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// img.coves.social is orange-clouded, so its TCP peer is a Cloudflare edge.
// Caddy must trust CF-Connecting-IP from Cloudflare's published ranges only,
// and the media block must forward the derived {client_ip} so the AppView's
// per-IP limiter keys on the real client. Every other site block keeps the
// headers it had at 8a693dce.

var cloudflareRanges20261128 = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

// Ordered header_up lines of every site block other than img.coves.social,
// copied from the Caddyfile at 8a693dce. The global options block is keyed "".
var baseHeaderUpLines = map[string][]string{
	"":                             nil,
	"*.coves.social":               nil,
	"(tidepool_no_public_admin)":   nil,
	"(search_query_log_redaction)": nil,
	"http://coves.social, http://img.coves.social, http://tdpl.io, http://pds.coves.me, http://coves.me": nil,
	"http://*.coves.social": nil,
	"coves.social": {
		"header_up X-Real-IP {remote_host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}",
		"header_up X-Forwarded-Host {host}",
		"header_up Host {host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}",
		"header_up X-Forwarded-Host {host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}",
		"header_up X-Forwarded-Host {host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}",
		"header_up X-Forwarded-Host {host}",
	},
	"tdpl.io": {
		"header_up X-Real-IP {remote_host}",
	},
	"pds.coves.me, coves.me": {
		"header_up Host {host}",
		"header_up X-Real-IP {remote_host}",
		"header_up X-Forwarded-For {remote_host}",
		"header_up X-Forwarded-Proto {scheme}",
	},
}

// caddyLine is one Caddyfile line: code is the text before any comment,
// comment the text after the `#` that starts one.
type caddyLine struct{ code, comment string }

// caddyBlock is a `<address> {` ... `}` block; lines exclude the braces.
type caddyBlock struct {
	address string
	lines   []caddyLine
}

func splitCaddyComment(raw string) caddyLine {
	line := strings.TrimSpace(raw)
	for i := 0; i < len(line); i++ {
		if line[i] == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return caddyLine{strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])}
		}
	}
	return caddyLine{code: line}
}

// caddyBlocks splits lines into the blocks opened at depth zero, counting
// braces on the code part of each line. Placeholders like {host} balance on
// their own line, so they do not change the depth.
func caddyBlocks(t *testing.T, lines []caddyLine) []caddyBlock {
	t.Helper()
	var blocks []caddyBlock
	depth := 0
	for _, line := range lines {
		opens, closes := strings.Count(line.code, "{"), strings.Count(line.code, "}")
		if depth == 0 {
			if line.code == "" {
				continue
			}
			if !strings.HasSuffix(line.code, "{") || opens != closes+1 {
				t.Fatalf("Caddyfile line at depth 0 does not open a block: %q", line.code)
			}
			blocks = append(blocks, caddyBlock{address: strings.TrimSpace(strings.TrimSuffix(line.code, "{"))})
			depth = 1
			continue
		}
		depth += opens - closes
		if depth < 0 {
			t.Fatalf("Caddyfile has an unbalanced %q", line.code)
		}
		if depth == 0 {
			continue
		}
		blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, line)
	}
	if depth != 0 {
		t.Fatal("Caddyfile ends inside a block")
	}
	return blocks
}

func readCaddyfileLines(t *testing.T) []caddyLine {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "..", "Caddyfile"))
	if err != nil {
		t.Fatalf("opening the production Caddyfile: %v", err)
	}
	defer func() { _ = f.Close() }()
	var lines []caddyLine
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, splitCaddyComment(scanner.Text()))
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading the Caddyfile: %v", err)
	}
	return lines
}

// subBlock returns the lines of the first block anywhere inside lines whose
// opening line's code is exactly opener.
func subBlock(t *testing.T, lines []caddyLine, opener string) []caddyLine {
	t.Helper()
	for i, line := range lines {
		if line.code != opener {
			continue
		}
		depth := 1
		for j := i + 1; j < len(lines); j++ {
			depth += strings.Count(lines[j].code, "{") - strings.Count(lines[j].code, "}")
			if depth == 0 {
				return lines[i+1 : j]
			}
		}
	}
	t.Fatalf("Caddyfile has no %q block where expected", opener)
	return nil
}

func headerUpLines(lines []caddyLine) []string {
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line.code, "header_up ") {
			out = append(out, strings.Join(strings.Fields(line.code), " "))
		}
	}
	return out
}

func caddyBlocksByAddress(t *testing.T) map[string]caddyBlock {
	t.Helper()
	byAddress := map[string]caddyBlock{}
	for _, block := range caddyBlocks(t, readCaddyfileLines(t)) {
		if _, dup := byAddress[block.address]; dup {
			t.Fatalf("Caddyfile has two top-level blocks addressed %q", block.address)
		}
		byAddress[block.address] = block
	}
	return byAddress
}

func TestCaddyfile_GlobalOptionsTrustCloudflareClientIP(t *testing.T) {
	global, ok := caddyBlocksByAddress(t)[""]
	if !ok {
		t.Fatal("Caddyfile has no global options block")
	}

	var comments []string
	for _, line := range global.lines {
		comments = append(comments, line.comment)
	}
	commentText := strings.Join(comments, "\n")
	for _, want := range []string{"https://www.cloudflare.com/ips-v4", "https://www.cloudflare.com/ips-v6", "2026-11-28"} {
		if !strings.Contains(commentText, want) {
			t.Errorf("global options block has no comment naming %q", want)
		}
	}

	servers := subBlock(t, global.lines, "servers {")
	var ranges []string
	var proxiesDirectives, headerDirectives [][]string
	for i := 0; i < len(servers); i++ {
		fields := strings.Fields(servers[i].code)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "trusted_proxies":
			// A trailing backslash continues the directive on the next line.
			directive := fields
			for len(directive) > 0 && directive[len(directive)-1] == `\` && i+1 < len(servers) {
				i++
				directive = append(directive[:len(directive)-1], strings.Fields(servers[i].code)...)
			}
			proxiesDirectives = append(proxiesDirectives, directive)
		case "client_ip_headers":
			headerDirectives = append(headerDirectives, fields)
		}
	}

	if len(proxiesDirectives) != 1 {
		t.Fatalf("servers block has %d trusted_proxies directives, want 1", len(proxiesDirectives))
	}
	if proxies := proxiesDirectives[0]; len(proxies) < 2 || proxies[1] != "static" {
		t.Errorf("trusted_proxies = %q, want the static module", proxies)
	} else {
		ranges = proxies[2:]
	}
	got := slices.Clone(ranges)
	want := slices.Clone(cloudflareRanges20261128)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("trusted_proxies static ranges = %q, want exactly the 22 Cloudflare ranges %q", got, want)
	}

	if len(headerDirectives) != 1 || !slices.Equal(headerDirectives[0], []string{"client_ip_headers", "CF-Connecting-IP"}) {
		t.Errorf("client_ip_headers directives = %q, want exactly one `client_ip_headers CF-Connecting-IP`", headerDirectives)
	}
}

func TestCaddyfile_ImageHostForwardsDerivedClientIP(t *testing.T) {
	img, ok := caddyBlocksByAddress(t)["img.coves.social"]
	if !ok {
		t.Fatal("Caddyfile has no img.coves.social site block")
	}
	proxy := subBlock(t, subBlock(t, img.lines, "handle /img/* {"), "reverse_proxy appview:8080 {")
	got := headerUpLines(proxy)
	for _, want := range []string{
		"header_up X-Real-IP {client_ip}",
		"header_up X-Forwarded-For {client_ip}",
		"header_up X-Forwarded-Proto {scheme}",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("img.coves.social /img/* reverse_proxy header_up lines %q lack %q", got, want)
		}
	}
	for _, line := range img.lines {
		if strings.Contains(line.code, "{remote_host}") {
			t.Errorf("img.coves.social still uses {remote_host}: %q", line.code)
		}
	}
}

func TestCaddyfile_OtherSiteBlocksKeepBaseHeaderUpLines(t *testing.T) {
	blocks := caddyBlocksByAddress(t)
	for address, block := range blocks {
		if address == "img.coves.social" {
			continue
		}
		want, pinned := baseHeaderUpLines[address]
		if !pinned {
			t.Errorf("Caddyfile block %q is not in the pinned 8a693dce set", address)
			continue
		}
		if got := headerUpLines(block.lines); !slices.Equal(got, want) {
			t.Errorf("block %q header_up lines changed:\n got  %q\n want %q", address, got, want)
		}
	}
	for address := range baseHeaderUpLines {
		if _, ok := blocks[address]; !ok {
			t.Errorf("Caddyfile block %q from 8a693dce is missing", address)
		}
	}
}
