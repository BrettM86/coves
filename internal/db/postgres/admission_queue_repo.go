package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"Coves/internal/core/accountbans"
	"Coves/internal/core/posts"
)

// maxPendingSubjectsPerPass caps what one backlog scan may return, whatever a
// caller asks for.
//
// The bound belongs here rather than only at the call site because the caller
// is a periodic job and the table grows with every submission the instance has
// ever seen: a driver misconfigured with an enormous batch would hold one
// transaction open across the whole backlog and then try to settle all of it
// inside a single bounded cycle.
const maxPendingSubjectsPerPass = 500

// defaultPendingSubjectsPerPass is what a non-positive limit means.
//
// A zero limit reads as "no bound" to a LIMIT clause author and as "no work" to
// everyone else, and neither is a useful answer to give a queue. Substituting a
// modest page keeps a driver built without an explicit batch size working
// rather than silently idle.
const defaultPendingSubjectsPerPass = 100

// ListPendingSubjects returns the acceptance engine's backlog: subjects this
// AppView can actually settle, oldest first.
//
// The exclusions are documented on the interface
// (posts.AdmissionRepository); what belongs here is how they are SPELLED. The
// first two are joins, and a join written the obvious way gets one of them
// wrong:
//
//   - HOSTED is a credential test — communities.pds_refresh_token_encrypted IS
//     NOT NULL — and never communities.hosted_by_did, which is a claim copied
//     out of a firehose-indexed community's own profile record and is therefore
//     attacker-controlled (see posts.NewCommunityRepoFactory).
//   - THE POST MUST STAND, which is an INNER JOIN on posts plus a
//     deleted_at IS NULL predicate. Both halves are needed and they exclude
//     different rows: an admission can legitimately exist with NO post row at
//     all (an acceptance that arrived before its subject), and a LEFT JOIN would
//     let those through as decidable when there is nothing to decide about.
//   - NO AUTHOR UNDER AN ACCOUNT BAN IN FORCE, a NOT EXISTS over the author's
//     active instance-scope removal by accountBanAuthorityDID whose action
//     records the account subject kind, the same predicate AccountBanReader
//     uses, plus the expiry. With no authority
//     configured the empty DID matches no decision and nothing is excluded.
//   - NO COMMUNITY UNDER A REMOVAL, communityRemovedSQL on the admission's
//     community by the same authority. The decider defers these subjects
//     (ErrCommunityRemovedDeferred) until the community is restored, so listing
//     them would only crowd the batch window; with no authority nothing is
//     excluded.
func (r *postgresAdmissionRepo) ListPendingSubjects(ctx context.Context, limit int) ([]posts.PendingSubject, error) {
	switch {
	case limit <= 0:
		limit = defaultPendingSubjectsPerPass
	case limit > maxPendingSubjectsPerPass:
		limit = maxPendingSubjectsPerPass
	}

	// Both joins are INNER, and those two exclusions are spelled as a join
	// rather than as a NOT EXISTS so the planner can use the ordinary primary
	// keys on posts and communities. The ban probe is served by
	// moderation_decisions_active_subject (subject_uri, authority_did) WHERE
	// active and the moderation_actions primary key. Expiry is judged on the
	// database clock: Ban.InForce uses the server's, and a skew of seconds only
	// shifts which pass first lists a lapsed ban's rows; the decider still
	// re-checks every subject. ORDER BY created_at is the queue discipline: a
	// queue served newest-first starves its own backlog, and the post that has
	// waited longest is the one whose author is already wondering where it went.
	resolved, err := r.resolvePendingAuthor(ctx)
	if err != nil {
		return nil, err
	}
	query := `
		SELECT admissions.community_did, admissions.post_uri, admissions.created_at
		FROM community_post_admissions AS admissions
		JOIN posts
		  ON posts.uri = admissions.post_uri
		 AND posts.deleted_at IS NULL
		JOIN communities
		  ON communities.did = admissions.community_did
		 AND communities.pds_refresh_token_encrypted IS NOT NULL
		WHERE admissions.status IN ('pending', 'pending_reacceptance')
		  AND NOT ` + accountbans.IndividualBanSQL("posts.author_did", "now()", "$2") + `
          AND COALESCE(server_ban_reason($2, posts.author_did) = '', posts.author_did = $3)
          AND NOT ` + communityRemovedSQL("admissions.community_did", "$2") + `
		ORDER BY admissions.created_at ASC
		LIMIT $1
	`

	rows, err := r.db.QueryContext(ctx, query, limit, r.accountBanAuthorityDID, resolved)
	if err != nil {
		return nil, fmt.Errorf("listing the acceptance engine's pending subjects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	subjects := make([]posts.PendingSubject, 0, limit)
	for rows.Next() {
		var subject posts.PendingSubject
		if err := rows.Scan(&subject.CommunityDID, &subject.PostURI, &subject.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning a pending subject: %w", err)
		}
		subjects = append(subjects, subject)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the pending subjects: %w", err)
	}
	return subjects, nil
}

// CountRecentAdmissions counts this author's admitted posts in one community
// since a point in time.
//
// The author is matched by AT-URI prefix rather than by joining posts: under
// author-owned posts the URI's authority IS the author, and an admission can
// legitimately exist with no posts row at all (an acceptance that arrived before
// its subject). A join would silently exempt exactly those from the quota.
func (r *postgresAdmissionRepo) CountRecentAdmissions(
	ctx context.Context, communityDID, authorDID string, since time.Time,
) (int, error) {
	// starts_with on the authority segment, the same shape userRepo.Delete uses
	// to sweep an author's admissions. The trailing "/" matters: without it
	// did:plc:abc would also match did:plc:abcdef, and one author would consume
	// another's quota.
	//
	// accepted and pending together, and NOTHING else. §8 is explicit that a
	// refusal consumes no quota — counting rejected or removed rows would let an
	// author past their limit extend their own lockout every time they tried
	// again. pending_reacceptance counts too: the post is admitted and visible
	// history, merely awaiting a re-decision on an edit.
	const query = `
		SELECT count(*)
		FROM community_post_admissions
		WHERE community_did = $1
		  AND starts_with(post_uri, 'at://' || $2 || '/')
		  AND status IN ('accepted', 'pending', 'pending_reacceptance')
		  AND created_at >= $3
	`

	var count int
	if err := r.db.QueryRowContext(ctx, query, communityDID, authorDID, since).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting recent admissions for %s in %s: %w", authorDID, communityDID, err)
	}
	return count, nil
}

// resolvePendingAuthor gives a pre-rule submission without a users row a
// chance to recover. Try one missing author per pass outside the ordinary
// window, so one unreachable directory entry cannot block eligible posts.
func (r *postgresAdmissionRepo) resolvePendingAuthor(ctx context.Context) (string, error) {
	if r.admissionIdentity == nil {
		return "", nil
	}
	var actor string
	err := r.db.QueryRowContext(ctx, `
        SELECT p.author_did FROM community_post_admissions a
        JOIN posts p ON p.uri=a.post_uri AND p.deleted_at IS NULL
        JOIN communities c ON c.did=a.community_did AND c.pds_refresh_token_encrypted IS NOT NULL
        WHERE a.status IN ('pending','pending_reacceptance')
          AND EXISTS (SELECT 1 FROM instance_server_bans WHERE authority_did=$1)
          AND NOT EXISTS (SELECT 1 FROM account_identities WHERE did=p.author_did AND paired)
          AND server_ban_reason($1,p.author_did) IS NULL
          AND NOT `+accountbans.IndividualBanSQL("p.author_did", "now()", "$1")+`
          AND NOT `+communityRemovedSQL("a.community_did", "$1")+`
        ORDER BY random() LIMIT 1`, r.accountBanAuthorityDID).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find unverified pending author: %w", err)
	}
	reason, err := resolveServerBan(ctx, r.db, r.accountBanAuthorityDID, actor, r.admissionIdentity)
	if err != nil {
		if !errors.Is(err, accountbans.ErrServerUnresolved) {
			slog.Warn("pending submission deferred after server identity lookup failed")
		}
		return "", nil
	}
	if reason != "" {
		return "", nil
	}
	return actor, nil
}
