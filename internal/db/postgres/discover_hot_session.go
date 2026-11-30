package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"Coves/internal/core/discover"
)

// Discover Hot viewer sessions (docs/PRD_DISCOVER_SEEN.md § Viewer sessions).
//
// A request at instant `at` moves the viewer's row as follows:
//   - no row: session_start = last_request_at = at, previous_session_end = at - DiscoverHotAwayCreditCap
//   - at - last_request_at > DiscoverHotSessionGap: a new session starts at `at`,
//     and previous_session_end becomes the old last_request_at
//   - otherwise: last_request_at = at, once DiscoverHotSessionWriteThrottle has passed
//
// The snapshot build projects this transition without writing, and the page
// transaction of that request commits the projected window, but never moves a
// stored window backwards: when an overlapping request by the same viewer
// already committed a newer session, the stored window is kept. A request
// that built no snapshot, including one that reuses a snapshot after an
// earlier page failed, applies the transition at its own statement time.

// discoverHotSessionWindow returns the away window [previous_session_end,
// session_start] the viewer's row holds after a request at instant at.
// Anonymous viewers get the zero window.
func discoverHotSessionWindow(ctx context.Context, querier discoverHotQuerier, viewerDID string, at time.Time) (discover.DiscoverHotAwayWindow, error) {
	if viewerDID == "" {
		return discover.DiscoverHotAwayWindow{}, nil
	}

	var window discover.DiscoverHotAwayWindow
	err := querier.QueryRowContext(ctx, `
		SELECT
			CASE
				WHEN s.viewer_did IS NULL THEN $2::timestamptz - make_interval(secs => $3)
				WHEN $2::timestamptz - s.last_request_at > make_interval(secs => $4) THEN s.last_request_at
				ELSE s.previous_session_end
			END,
			CASE
				WHEN s.viewer_did IS NULL OR $2::timestamptz - s.last_request_at > make_interval(secs => $4) THEN $2::timestamptz
				ELSE s.session_start
			END
		FROM (SELECT 1) AS request
		LEFT JOIN discover_hot_viewer_sessions AS s ON s.viewer_did = $1
	`, viewerDID, at, discover.DiscoverHotAwayCreditCap.Seconds(), discover.DiscoverHotSessionGap.Seconds()).Scan(&window.Start, &window.End)
	if err != nil {
		return discover.DiscoverHotAwayWindow{}, fmt.Errorf("read Discover Hot viewer session: %w", err)
	}
	return window, nil
}

// recordDiscoverHotSession applies the session transition for a signed-in
// viewer inside the page transaction, which must be READ COMMITTED. A zero at
// uses the statement time. An erased viewer gets no row.
func recordDiscoverHotSession(ctx context.Context, tx *sql.Tx, viewerDID string, at time.Time) error {
	if viewerDID == "" {
		return nil
	}

	erased, err := erasureGateTx(ctx, tx, viewerDID)
	if err != nil {
		return fmt.Errorf("record Discover Hot viewer session: %w", err)
	}
	if erased {
		return nil
	}

	var instant any
	if !at.IsZero() {
		instant = at
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO discover_hot_viewer_sessions AS s (viewer_did, session_start, last_request_at, previous_session_end)
		SELECT $1, request.at, request.at, request.at - make_interval(secs => $3)
		FROM (SELECT COALESCE($2::timestamptz, statement_timestamp()) AS at) AS request
		ON CONFLICT (viewer_did) DO UPDATE SET
			session_start = CASE
				WHEN EXCLUDED.last_request_at - s.last_request_at > make_interval(secs => $4) THEN EXCLUDED.last_request_at
				ELSE s.session_start
			END,
			previous_session_end = CASE
				WHEN EXCLUDED.last_request_at - s.last_request_at > make_interval(secs => $4) THEN s.last_request_at
				ELSE s.previous_session_end
			END,
			last_request_at = EXCLUDED.last_request_at
		WHERE EXCLUDED.last_request_at - s.last_request_at >= make_interval(secs => $5)
	`, viewerDID, instant, discover.DiscoverHotAwayCreditCap.Seconds(), discover.DiscoverHotSessionGap.Seconds(), discover.DiscoverHotSessionWriteThrottle.Seconds())
	if err != nil {
		return fmt.Errorf("record Discover Hot viewer session: %w", err)
	}
	return nil
}

// recordDiscoverHotBuildSession commits, inside the page transaction of a
// request that built a snapshot, the away window the build ranked with at
// rankingTime. Neither last_request_at nor the window moves backwards: when an
// overlapping request by the same viewer already committed a newer session
// (stored session_start after the build's), the stored window is kept. The
// snapshot built here then ranks with the older window until its next
// rebuild; this happens only when two overlapping requests by one viewer
// straddle the session gap, and is accepted. Without a window change the
// write throttle applies as in recordDiscoverHotSession. The page transaction
// must be READ COMMITTED. An erased viewer gets no row.
func recordDiscoverHotBuildSession(ctx context.Context, tx *sql.Tx, viewerDID string, rankingTime time.Time, window discover.DiscoverHotAwayWindow) error {
	if viewerDID == "" {
		return nil
	}

	erased, err := erasureGateTx(ctx, tx, viewerDID)
	if err != nil {
		return fmt.Errorf("record Discover Hot viewer session from the snapshot build: %w", err)
	}
	if erased {
		return nil
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO discover_hot_viewer_sessions AS s (viewer_did, session_start, last_request_at, previous_session_end)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (viewer_did) DO UPDATE SET
			session_start = CASE
				WHEN s.session_start > EXCLUDED.session_start THEN s.session_start
				ELSE EXCLUDED.session_start
			END,
			previous_session_end = CASE
				WHEN s.session_start > EXCLUDED.session_start THEN s.previous_session_end
				ELSE EXCLUDED.previous_session_end
			END,
			last_request_at = GREATEST(s.last_request_at, EXCLUDED.last_request_at)
		WHERE (s.session_start <= EXCLUDED.session_start
				AND (s.session_start <> EXCLUDED.session_start
					OR s.previous_session_end <> EXCLUDED.previous_session_end))
			OR EXCLUDED.last_request_at - s.last_request_at >= make_interval(secs => $5)
	`, viewerDID, window.End, rankingTime, window.Start, discover.DiscoverHotSessionWriteThrottle.Seconds())
	if err != nil {
		return fmt.Errorf("record Discover Hot viewer session from the snapshot build: %w", err)
	}
	return nil
}
