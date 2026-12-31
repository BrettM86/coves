package spaces

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The debug endpoint has no archive ID: independent admission must establish
// that both listeners belong to one pinned process, with no hot replacement.
func (r Replay) readWriter(ctx context.Context) writerSample {
	addr, err := netip.ParseAddrPort(r.debugAddr)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return writerSample{}
	}
	u, err := url.Parse(r.root)
	if err != nil || u.Hostname() != addr.Addr().String() || u.Port() == strconv.Itoa(int(addr.Port())) {
		return writerSample{}
	}
	// coves:allow-bare-client: literal same-loopback address, no proxy, redirects or shared credentials
	transport := &http.Transport{DisableCompression: true}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr.String()+"/metrics", nil)
	if err != nil {
		return writerSample{}
	}
	req.Header.Set("Cache-Control", "no-cache, no-store")
	req.Header.Set("Accept", "text/plain; version=0.0.4")
	sent := time.Now().UTC().Truncate(time.Second)
	// coves:allow-bare-client: one direct GET only to the validated debug socket
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return writerSample{}
	}
	defer func() { _ = resp.Body.Close() }()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil || date.Before(sent) || date.After(time.Now()) || resp.StatusCode != http.StatusOK || resp.Header.Values("Age") != nil || resp.Header.Values("Via") != nil {
		return writerSample{}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || len(data) >= 1<<20 || !bytes.HasSuffix(data, []byte("\n")) {
		return writerSample{}
	}
	return parseWriter(data)
}

// CursorLag is a point observation, not a replay or readiness barrier.
func (r Replay) CursorLag(ctx context.Context) (uint64, bool) {
	if r.cursor == nil || r.archive == "" {
		return 0, false
	}
	checkpoint, err := r.cursor(ctx, r.archive)
	if err != nil || !r.serving(ctx) {
		return 0, false
	}
	writer := r.readWriter(ctx)
	if writer.next <= checkpoint || writer.started >= float64(r.admission.Unix()) {
		return 0, false
	}
	return writer.next - 1 - checkpoint, true
}

// DurableBoundary returns an exclusive post-backfill cut, or zero to wait.
func (r Replay) DurableBoundary(ctx context.Context, target uint64) uint64 {
	checkpoint, err := r.cursor(ctx, r.archive)
	if err != nil || checkpoint < target || !r.serving(ctx) {
		return 0
	}
	first := r.readWriter(ctx)
	if first.next <= checkpoint || first.started >= float64(r.admission.Unix()) {
		return 0
	}
	// Gauges are gathered independently. Wait for a later scrape to cover
	// the original N, never the moving tip. Never carry a cut across attempts.
	previous := first
	for {
		if previous.durable < first.next || checkpoint < first.next-1 {
			select {
			case <-ctx.Done():
				return 0
			case <-time.After(200 * time.Millisecond):
			}
		}
		checkpoint, err = r.cursor(ctx, r.archive)
		if err != nil {
			return 0
		}
		later := r.readWriter(ctx)
		if later.started != first.started || later.next <= checkpoint || later.next < previous.next || later.durable < previous.durable {
			return 0
		}
		if later.durable >= first.next && checkpoint >= first.next-1 {
			if !r.serving(ctx) {
				return 0
			}
			return first.next
		}
		previous = later
	}
}

// Status and debug readiness can precede private serving. Negotiate a bounded
// plan through the data gate, without fetching any segments, even at target 0.
func (r Replay) serving(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.root+"/xrpc/network.bsky.jetstream.spaces.planSnapshot", strings.NewReader(`{"beforeSeq":1}`))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	var plan struct {
		Through *uint64 `json:"plannedThroughSeq"`
		Tip     *uint64 `json:"sealedTipSeq"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return err == nil && len(data) < 1<<20 && resp.StatusCode == http.StatusOK && json.Unmarshal(data, &plan) == nil && plan.Through != nil && plan.Tip != nil && *plan.Through == *plan.Tip && *plan.Tip <= 1
}

type writerSample struct {
	started       float64
	next, durable uint64
}

// Only accept the pinned writer's singleton, untimestamped gauges. Its
// sequence ceiling (seqspace.CursorSeqMaxThreshold) fits exactly in float64.
func parseWriter(data []byte) writerSample {
	var start, next, durable float64
	var idle bool
	gauges := map[string]*float64{"process_start_time_seconds": &start, "jetstream_ingest_next_seq": &next, "jetstream_ingest_readable_log_durable_seq": &durable}
	for line := range bytes.Lines(data) {
		name, value, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
		base, _, labelled := strings.Cut(name, "{")
		if base == "jetstream_spaces_account_recovery_active" {
			if labelled || idle || value != "0" {
				return writerSample{}
			}
			idle = true
			continue
		}
		dst := gauges[base]
		if dst == nil {
			continue
		}
		v, err := strconv.ParseFloat(value, 64)
		if labelled || *dst != 0 || err != nil || !(v > 0 && v <= 1e15) || (value != strconv.FormatFloat(v, 'g', -1, 64) && value != strconv.FormatFloat(v, 'f', -1, 64)) {
			return writerSample{}
		}
		*dst = v
	}
	if !idle || start == 0 || next == 0 || durable == 0 || durable > next || next != float64(uint64(next)) || durable != float64(uint64(durable)) {
		return writerSample{}
	}
	return writerSample{start, uint64(next), uint64(durable)}
}
