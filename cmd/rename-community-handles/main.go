// Command rename-community-handles moves hosted communities from the legacy
// c-{name}.{domain} handle to the bare {name}.{domain} handle.
//
// New communities are provisioned with the bare handle; this renames the ones
// created before that. For each community this AppView hosts whose handle is
// c-{name}.{instance domain}, it signs in to the community's PDS account with
// its DID and stored password, calls com.atproto.identity.updateHandle, and then waits: first for
// the PDS to resolve the new handle to the community's DID, then for the
// AppView's own row to carry the new handle. The AppView row is never written
// here: the PDS emits an identity event and the AppView's consumer applies it,
// the same path any handle change takes.
//
// It is slow on purpose. Communities are renamed one at a time with a pause in
// between (-pause), because each rename is a PLC write from a budget the PDS
// shares with everything else.
//
// A forward rename is skipped, and reported, when the bare handle is not one
// the PDS would give a hosted account (3 to 24 characters, not on the PDS'
// reserved-name list), when an indexed user or another community holds it, or
// when the PDS already resolves it to another account.
//
// A name on the PDS' reserved list (news, nba, ...) is refused by
// identity.updateHandle. With PDS_ADMIN_PASSWORD set, a community on the
// configured PDS_URL is renamed with com.atproto.admin.updateAccountHandle
// instead, which skips the list and needs no community session; without it, or
// for a community on another PDS, the name is skipped with that reason. A
// -revert always uses the session route, since c- handles are never reserved.
//
// The PDS, not the AppView row, decides whether a write is needed: a community
// whose target handle the PDS already resolves to its own DID is not renamed
// again, and with -apply the command only waits for the AppView row. A
// community named in -only is a candidate whichever handle its AppView row
// shows, so a community whose PDS rename went through while the AppView row
// stayed on the old handle can still be moved either way.
//
// Nothing is written without -apply: the default run lists what it would do.
// Every rename prints "renamed <did> <old> -> <new>", which is the record to
// keep for a rollback; an updateHandle call whose outcome is unknown prints
// "unconfirmed <did> <old> -> <new>". -revert renames the communities named in
// -only back to their c- handles.
//
// Records, AT URIs and /c/{name} links are unaffected: communities are
// referenced by DID and linked by name, never by handle.
//
// Usage (the AppView's environment: DATABASE_URL, ENCRYPTION_KEY, PDS_URL, ...):
//
//	rename-community-handles                          # dry run
//	rename-community-handles -apply [-pause 10s] [-only nba,tech]
//	rename-community-handles -apply -revert -only nba
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	covesoauth "Coves/internal/atproto/oauth"
	"Coves/internal/config"
	"Coves/internal/core/communities"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher"
	"Coves/internal/db/postgres"

	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/xrpc" //nolint:staticcheck // SA1019: atclient changes error formatting and URL handling; migration tracked separately
	_ "github.com/lib/pq"
)

const (
	legacyPrefix = "c-"
	// The derived PDS (docker/pds) accepts a first handle label of 3 to 24
	// characters for an account it hosts.
	pdsLabelMinLength = 3
	pdsLabelMaxLength = 24
	// revokeTimeout bounds the best-effort session revocation, which runs
	// detached from the run's cancellation.
	revokeTimeout = 10 * time.Second
)

var errWaitTimedOut = errors.New("timed out")

// handlePDS is the part of the community's PDS the rename uses.
type handlePDS interface {
	// ResolveHandle returns the DID the PDS resolves handle to, or "" when
	// the PDS knows no such handle.
	ResolveHandle(ctx context.Context, pdsURL, handle string) (string, error)
	// UpdateHandle signs in to the community's account and sets its handle.
	UpdateHandle(ctx context.Context, community *communities.Community, newHandle string) error
	// SetHandleAsAdmin sets the handle with com.atproto.admin.updateAccountHandle,
	// the one route the PDS lets past its reserved-name list.
	SetHandleAsAdmin(ctx context.Context, community *communities.Community, newHandle string) error
}

type renameDeps struct {
	Hosted interface {
		HostedCommunityDIDs(ctx context.Context) ([]string, error)
	}
	Communities interface {
		GetByDID(ctx context.Context, did string) (*communities.Community, error)
		GetDIDByHandle(ctx context.Context, handle string) (string, error)
	}
	Users interface {
		GetByHandle(ctx context.Context, handle string) (*users.User, error)
	}
	PDS   handlePDS
	Sleep func(ctx context.Context, d time.Duration) error
	Out   func(format string, args ...any)
}

// holderCheckCommunities is the community repository with GetDIDByHandle
// counting unhosted communities: an unhosted community still holds its handle,
// so no other community may be renamed onto it.
type holderCheckCommunities struct {
	communities.Repository
	holders communities.NameHolderLookup
}

func (c holderCheckCommunities) GetDIDByHandle(ctx context.Context, handle string) (string, error) {
	return c.holders.GetDIDByHandleIncludingUnhosted(ctx, handle)
}

type renameOptions struct {
	InstanceDomain string
	// AdminPDSURL is the PDS the admin route (admin.updateAccountHandle) may
	// be used on: the configured PDS when PDS_ADMIN_PASSWORD is set, else "".
	AdminPDSURL string
	Apply       bool
	Revert      bool
	// Only, when non-empty, limits the run to these community names
	// (lower-case, without the c- prefix). Required with Revert.
	Only map[string]bool
	// Pause is the wait between two renames.
	Pause time.Duration
	// Wait bounds each of the two waits after a rename: the PDS resolving the
	// new handle, and the AppView row carrying it. It is counted in Poll
	// intervals, so the injected Sleep keeps tests deterministic.
	Wait time.Duration
	// Poll is the interval between checks during a wait.
	Poll time.Duration
}

type renameReport struct {
	Renamed        int
	WouldRename    int
	AlreadyRenamed int
	Skipped        int
	// Pending counts communities the PDS took the new handle for whose
	// AppView row (or PDS resolution) had not caught up when the wait ended.
	// A rerun picks them up without writing again.
	Pending int
	// Failed counts communities that could not be checked or renamed, and
	// -only names that matched no hosted community. An updateHandle error
	// whose outcome is unknown is printed as "unconfirmed" and counted here.
	Failed int
}

// renameOutcome is what the run did with one candidate community. The zero
// value is outcomeFailed, so an error path never reads as a rename.
type renameOutcome int

const (
	outcomeFailed renameOutcome = iota
	outcomeRenamed
	outcomeWouldRename
	outcomeAlreadyRenamed
	outcomeSkipped
	outcomePending
)

// renameTarget returns the community's name and the handle the community
// should have under opts, and false when the community is not a candidate:
// not on the instance domain, not named in Only, or, without Only, not on a
// legacy c- handle.
func renameTarget(community *communities.Community, opts renameOptions) (name, target string, ok bool) {
	handle := strings.ToLower(community.Handle)
	suffix := "." + strings.ToLower(opts.InstanceDomain)
	if opts.InstanceDomain == "" || !strings.HasSuffix(handle, suffix) {
		return "", "", false
	}
	label := strings.TrimSuffix(handle, suffix)
	if label == "" || strings.Contains(label, ".") || label == legacyPrefix {
		return "", "", false
	}
	legacy := strings.HasPrefix(label, legacyPrefix)
	name = strings.TrimPrefix(label, legacyPrefix)

	if len(opts.Only) > 0 {
		if !opts.Only[name] {
			return "", "", false
		}
	} else if !legacy {
		// Without -only only legacy rows are candidates (-revert requires -only).
		return "", "", false
	}
	if opts.Revert {
		return name, legacyPrefix + name + suffix, true
	}
	return name, name + suffix, true
}

// renameHandles renames every candidate hosted community, one at a time. A
// community that fails is counted and logged, the run moves on, and the
// returned error says how many failed or are still waiting.
func renameHandles(ctx context.Context, deps renameDeps, opts renameOptions) (renameReport, error) {
	var report renameReport
	if opts.Revert && len(opts.Only) == 0 {
		return report, errors.New("-revert needs -only: name the communities to move back to c- handles")
	}
	dids, err := deps.Hosted.HostedCommunityDIDs(ctx)
	if err != nil {
		return report, fmt.Errorf("listing hosted communities: %w", err)
	}

	matched := map[string]bool{}
	wrote := false
	for _, did := range dids {
		if err := ctx.Err(); err != nil {
			return report, fmt.Errorf("run stopped (%d failed, %d pending so far): %w", report.Failed, report.Pending, err)
		}
		community, err := deps.Communities.GetByDID(ctx, did)
		if err != nil {
			report.Failed++
			log.Printf("rename-community-handles: community %s failed: reading the community: %v", did, err)
			continue
		}
		name, target, ok := renameTarget(community, opts)
		if !ok {
			continue
		}
		matched[name] = true
		if wrote && opts.Apply && opts.Pause > 0 {
			if err := deps.Sleep(ctx, opts.Pause); err != nil {
				return report, fmt.Errorf("run stopped (%d failed, %d pending so far): %w", report.Failed, report.Pending, err)
			}
		}
		outcome, err := renameCommunity(ctx, deps, opts, community, target)
		if err != nil {
			report.Failed++
			// A failed rename may still have reached the PDS, so pace the next.
			wrote = wrote || opts.Apply
			log.Printf("rename-community-handles: community %s (%s) failed: %v", did, community.Handle, err)
			continue
		}
		switch outcome {
		case outcomeRenamed:
			report.Renamed++
			wrote = true
		case outcomeWouldRename:
			report.WouldRename++
		case outcomeAlreadyRenamed:
			report.AlreadyRenamed++
		case outcomeSkipped:
			report.Skipped++
		case outcomePending:
			report.Pending++
			wrote = true
		default:
			report.Failed++
			log.Printf("rename-community-handles: community %s (%s) failed: unexpected outcome %d", did, community.Handle, outcome)
		}
	}

	for _, name := range sortedNames(opts.Only) {
		if !matched[name] {
			report.Failed++
			deps.Out("not found %s: no hosted community named %q on %s", name, name, opts.InstanceDomain)
		}
	}
	if report.Failed > 0 || report.Pending > 0 {
		return report, fmt.Errorf("%d failed, %d renamed on the PDS but not yet shown everywhere (rerun to check them)",
			report.Failed, report.Pending)
	}
	return report, nil
}

// renameCommunity moves one candidate community to target, or says why not.
func renameCommunity(
	ctx context.Context, deps renameDeps, opts renameOptions, community *communities.Community, target string,
) (renameOutcome, error) {
	did, old := community.DID, community.Handle
	if reason := targetRefusal(target, community.PDSURL, opts); reason != "" {
		deps.Out("skipped %s %s: %s", did, old, reason)
		return outcomeSkipped, nil
	}

	holder, err := deps.Users.GetByHandle(ctx, target)
	switch {
	case err == nil:
		deps.Out("skipped %s %s: user %s holds %s", did, old, holder.DID, target)
		return outcomeSkipped, nil
	case !errors.Is(err, users.ErrUserNotFound):
		return outcomeFailed, fmt.Errorf("checking whether a user holds %s: %w", target, err)
	}

	holderDID, err := deps.Communities.GetDIDByHandle(ctx, target)
	switch {
	case err == nil && holderDID != did:
		deps.Out("skipped %s %s: community %s holds %s", did, old, holderDID, target)
		return outcomeSkipped, nil
	case err != nil && !communities.IsNotFound(err):
		return outcomeFailed, fmt.Errorf("checking whether another community holds %s: %w", target, err)
	}

	resolved, err := deps.PDS.ResolveHandle(ctx, community.PDSURL, target)
	if err != nil {
		return outcomeFailed, fmt.Errorf("asking the PDS who holds %s: %w", target, err)
	}
	switch {
	case resolved == did:
		// The PDS already holds target: an earlier run renamed it, or it was
		// never moved. Only the AppView row can be left.
		if strings.EqualFold(old, target) {
			deps.Out("already at %s %s", did, target)
			return outcomeAlreadyRenamed, nil
		}
		if !opts.Apply {
			deps.Out("already renamed on the PDS %s %s -> %s (the AppView row still shows the old handle)", did, old, target)
			return outcomeAlreadyRenamed, nil
		}
		return awaitAppViewHandle(ctx, deps, opts, community, target, outcomeAlreadyRenamed)
	case resolved != "":
		deps.Out("skipped %s %s: the PDS resolves %s to another account, %s", did, old, target, resolved)
		return outcomeSkipped, nil
	}

	if !opts.Apply {
		deps.Out("would rename %s %s -> %s", did, old, target)
		return outcomeWouldRename, nil
	}

	update := deps.PDS.UpdateHandle
	if useAdmin, _ := adminRoute(target, community.PDSURL, opts); useAdmin {
		// targetRefusal let a reserved target through only with the admin
		// route available on this community's PDS.
		update = deps.PDS.SetHandleAsAdmin
	}
	if err := update(ctx, community, target); err != nil {
		// The PDS may have applied it before the error; a dry run shows
		// whether it did.
		deps.Out("unconfirmed %s %s -> %s: %v", did, old, target, err)
		return outcomeFailed, fmt.Errorf("updateHandle to %s: %w", target, err)
	}
	deps.Out("renamed %s %s -> %s", did, old, target)

	err = waitFor(ctx, deps, opts, func() (bool, error) {
		now, err := deps.PDS.ResolveHandle(ctx, community.PDSURL, target)
		return now == did, err
	})
	if err != nil {
		// The PDS accepted the update, so this is pending, not failed.
		deps.Out("pending %s: the PDS took %s but does not resolve it to the community yet: %v; rerun with -only %s",
			did, target, err, communityName(target))
		return outcomePending, nil
	}
	return awaitAppViewHandle(ctx, deps, opts, community, target, outcomeRenamed)
}

// adminRoute decides how a rename to target reaches the PDS. useAdmin is true
// for a forward target whose label is on the PDS' reserved list, which only
// com.atproto.admin.updateAccountHandle can set; refusal, when non-empty, says
// why that route cannot be used for this community (no PDS_ADMIN_PASSWORD, or
// the community is not on opts.AdminPDSURL). A -revert target is never
// reserved, since the PDS' reserved names never start with c-.
func adminRoute(target, communityPDSURL string, opts renameOptions) (useAdmin bool, refusal string) {
	label, _, _ := strings.Cut(target, ".")
	if opts.Revert || !users.IsPDSReservedHandleName(label) {
		return false, ""
	}
	switch {
	case opts.AdminPDSURL == "":
		return true, fmt.Sprintf("%q is reserved on the PDS, which sets %s only through the admin route, and PDS_ADMIN_PASSWORD is not set",
			label, target)
	case strings.TrimSuffix(communityPDSURL, "/") != strings.TrimSuffix(opts.AdminPDSURL, "/"):
		return true, fmt.Sprintf("%q is reserved on the PDS, and the admin route is only used on the configured PDS, not %s",
			label, communityPDSURL)
	}
	return true, ""
}

// targetRefusal says why the PDS would refuse target, or "" when it would
// not. A -revert (c-) target is checked for length only. A forward target on
// the PDS' reserved list is refused when adminRoute cannot use the admin route
// for this community, and otherwise checked for length only. Any other forward
// target must be a handle the PDS gives a hosted account.
func targetRefusal(target, communityPDSURL string, opts renameOptions) string {
	label, _, _ := strings.Cut(target, ".")
	lengthRefusal := func() string {
		if len(label) < pdsLabelMinLength || len(label) > pdsLabelMaxLength {
			return fmt.Sprintf("%q is not %d to %d characters, so the PDS would refuse %s",
				label, pdsLabelMinLength, pdsLabelMaxLength, target)
		}
		return ""
	}
	if opts.Revert {
		return lengthRefusal()
	}
	if useAdmin, refusal := adminRoute(target, communityPDSURL, opts); useAdmin {
		if refusal != "" {
			return refusal
		}
		return lengthRefusal()
	}
	if err := users.ValidateHostedHandle(target, opts.InstanceDomain); err != nil {
		return fmt.Sprintf("the PDS would refuse %s: %v", target, err)
	}
	return ""
}

// awaitAppViewHandle waits for the AppView's row to carry target, the sign
// that its consumer applied the PDS' identity event. A row that does not get
// there in time, or a wait cut short by the run stopping, is pending, not
// failed: the rename itself is done.
func awaitAppViewHandle(
	ctx context.Context, deps renameDeps, opts renameOptions, community *communities.Community, target string, done renameOutcome,
) (renameOutcome, error) {
	err := waitFor(ctx, deps, opts, func() (bool, error) {
		row, err := deps.Communities.GetByDID(ctx, community.DID)
		if err != nil {
			return false, err
		}
		return strings.EqualFold(row.Handle, target), nil
	})
	if err != nil {
		deps.Out("pending %s: the PDS holds %s but the AppView row still shows %s: %v; rerun with -only %s",
			community.DID, target, community.Handle, err, communityName(target))
		return outcomePending, nil
	}
	if done == outcomeAlreadyRenamed {
		deps.Out("already renamed %s -> %s", community.DID, target)
	}
	return done, nil
}

// waitFor polls check every opts.Poll until it reports true or opts.Wait has
// passed. A check error is retried like a false answer; the last one is
// returned with the timeout. A stopped run ends the wait at once.
func waitFor(ctx context.Context, deps renameDeps, opts renameOptions, check func() (bool, error)) error {
	var lastErr error
	for waited := time.Duration(0); ; waited += opts.Poll {
		ok, err := check()
		if ok {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		if waited >= opts.Wait || opts.Poll <= 0 {
			if lastErr != nil {
				return fmt.Errorf("%w after %s (last error: %w)", errWaitTimedOut, opts.Wait, lastErr)
			}
			return fmt.Errorf("%w after %s", errWaitTimedOut, opts.Wait)
		}
		if err := deps.Sleep(ctx, opts.Poll); err != nil {
			return err
		}
	}
}

// xrpcHandlePDS is handlePDS over the community's real PDS.
type xrpcHandlePDS struct {
	httpClient  *http.Client
	provisioner *communities.PDSAccountProvisioner
}

// SetHandleAsAdmin sets the handle with com.atproto.admin.updateAccountHandle,
// without a community session. The provisioner sends the admin password only
// to the PDS it is configured for, and refuses any other community.PDSURL.
func (p *xrpcHandlePDS) SetHandleAsAdmin(ctx context.Context, community *communities.Community, newHandle string) error {
	if p.provisioner == nil {
		return errors.New("no provisioner is configured for the admin route")
	}
	return p.provisioner.SetReservedHandle(ctx, community.PDSURL, community.DID, newHandle)
}

// ResolveHandle asks the PDS for handle's DID; HandleNotFound is "".
func (p *xrpcHandlePDS) ResolveHandle(ctx context.Context, pdsURL, handle string) (string, error) {
	client := &xrpc.Client{Client: p.httpClient, Host: pdsURL}
	out, err := atproto.IdentityResolveHandle(ctx, client, handle)
	if err != nil {
		var xrpcErr *xrpc.Error
		var body *xrpc.XRPCError
		if errors.As(err, &xrpcErr) && xrpcErr.StatusCode == http.StatusBadRequest &&
			errors.As(xrpcErr.Wrapped, &body) && body.ErrStr == "HandleNotFound" {
			return "", nil
		}
		return "", err
	}
	if out.Did == "" {
		return "", fmt.Errorf("the PDS resolved %s to an empty DID", handle)
	}
	return out.Did, nil
}

// UpdateHandle signs in as the community with a password session, sets its
// handle, and revokes the session on every path.
func (p *xrpcHandlePDS) UpdateHandle(ctx context.Context, community *communities.Community, newHandle string) error {
	client := &xrpc.Client{Client: p.httpClient, Host: community.PDSURL}
	// The DID, not the handle: the PDS accepts either as the login
	// identifier, and the DID does not change with the rename, even when the
	// AppView row is behind the PDS. A password session leaves the stored
	// tokens, and every database row, untouched.
	session, err := atproto.ServerCreateSession(ctx, client, &atproto.ServerCreateSession_Input{
		Identifier: community.DID,
		Password:   community.PDSPassword,
	})
	if err != nil {
		return fmt.Errorf("signing in as the community: %w", err)
	}
	defer p.revokeSession(ctx, community, session.Did, session.RefreshJwt)
	if session.Did != community.DID {
		return fmt.Errorf("the stored credentials opened a session for %s, not %s", session.Did, community.DID)
	}
	client.Auth = &xrpc.AuthInfo{AccessJwt: session.AccessJwt, Did: session.Did, Handle: session.Handle}
	return atproto.IdentityUpdateHandle(ctx, client, &atproto.IdentityUpdateHandle_Input{Handle: newHandle})
}

// revokeSession deletes the password session. deleteSession takes the
// refresh token as its bearer, and the xrpc client sends AccessJwt, so the
// refresh token goes there. It runs detached from the run's cancellation; a
// failure is logged and otherwise ignored, since the session expires on its
// own.
func (p *xrpcHandlePDS) revokeSession(ctx context.Context, community *communities.Community, sessionDID, refreshJwt string) {
	revokeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	client := &xrpc.Client{
		Client: p.httpClient,
		Host:   community.PDSURL,
		Auth:   &xrpc.AuthInfo{AccessJwt: refreshJwt, Did: sessionDID},
	}
	if err := atproto.ServerDeleteSession(revokeContext, client); err != nil {
		log.Printf("rename-community-handles: revoking the PDS session for %s failed: %v", sessionDID, err)
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// parseOnly turns the -only flag into a set of lower-cased community names,
// accepting them with or without the c- prefix. A community whose own name
// starts with c- cannot be selected.
func parseOnly(raw string) map[string]bool {
	only := map[string]bool{}
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), legacyPrefix)
		if name != "" {
			only[name] = true
		}
	}
	return only
}

// communityName is the -only name for a target handle: its first label
// without the c- prefix.
func communityName(handle string) string {
	label, _, _ := strings.Cut(strings.ToLower(handle), ".")
	return strings.TrimPrefix(label, legacyPrefix)
}

func sortedNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// parseFlags reads the command line into options. It refuses stray
// arguments, an -only that names nothing, and non-positive waits, any of
// which would otherwise widen or empty the run without saying so.
func parseFlags(args []string, stderr io.Writer) (renameOptions, time.Duration, error) {
	fs := flag.NewFlagSet("rename-community-handles", flag.ContinueOnError)
	fs.SetOutput(stderr)
	apply := fs.Bool("apply", false, "rename for real; without it the run only lists what it would do")
	revert := fs.Bool("revert", false, "move the communities named in -only back to their c- handles")
	onlyFlag := fs.String("only", "", "comma-separated community names to limit the run to")
	pause := fs.Duration("pause", 10*time.Second, "wait between two renames")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for the PDS, then the AppView, to show each new handle")
	runTimeout := fs.Duration("timeout", time.Hour, "hard deadline for the whole run")
	if err := fs.Parse(args); err != nil {
		return renameOptions{}, 0, err
	}
	onlySet := false
	fs.Visit(func(f *flag.Flag) { onlySet = onlySet || f.Name == "only" })
	only := parseOnly(*onlyFlag)
	switch {
	case fs.NArg() > 0:
		return renameOptions{}, 0, fmt.Errorf("unexpected arguments %q: name communities with -only", fs.Args())
	case onlySet && len(only) == 0:
		return renameOptions{}, 0, fmt.Errorf("-only %q names no community", *onlyFlag)
	case *wait <= 0:
		return renameOptions{}, 0, errors.New("-wait must be positive")
	case *pause < 0:
		return renameOptions{}, 0, errors.New("-pause must not be negative")
	case *runTimeout <= 0:
		return renameOptions{}, 0, errors.New("-timeout must be positive")
	}
	return renameOptions{
		Apply:  *apply,
		Revert: *revert,
		Only:   only,
		Pause:  *pause,
		Wait:   *wait,
		Poll:   2 * time.Second,
	}, *runTimeout, nil
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("rename-community-handles: %v", err)
	}
}

func run() error {
	opts, runTimeout, err := parseFlags(os.Args[1:], os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if cfg.EncryptionKeyGenerated {
		// Every stored community password was sealed under the AppView's
		// persistent key, so a generated one fails every community.
		return errors.New("ENCRYPTION_KEY is unset; set it to the AppView's key before running")
	}
	if cfg.Instance.Domain == "" {
		return errors.New("the instance domain is not configured")
	}
	opts.InstanceDomain = cfg.Instance.Domain
	if cfg.PDS.AdminPassword != "" {
		opts.AdminPDSURL = cfg.PDS.URL
	}
	cipher, err := credentialcipher.NewFromBase64(cfg.EncryptionKey)
	if err != nil {
		return fmt.Errorf("initializing credential cipher: %w", err)
	}

	db, err := sql.Open("postgres", cfg.Database.URL)
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	defer func() { _ = db.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("pinging the database: %w", err)
	}

	communityRepo := postgres.NewCommunityRepository(db, cipher)
	holders, ok := communityRepo.(communities.NameHolderLookup)
	if !ok {
		return fmt.Errorf("the community repository cannot look up unhosted communities")
	}

	deps := renameDeps{
		Hosted:      postgres.NewHostedCommunityQuery(db),
		Communities: holderCheckCommunities{Repository: communityRepo, holders: holders},
		Users:       postgres.NewUserRepository(db),
		// Dev community PDS URLs are loopback addresses the SSRF guard
		// refuses; the gate helper opens them only in dev.
		PDS: &xrpcHandlePDS{
			httpClient: covesoauth.NewSSRFSafeHTTPClient(covesoauth.PrivateAddressOptions(cfg.IsDevEnv)...),
			// The admin route for reserved names, through the same client the
			// AppView provisions communities with.
			provisioner: communities.NewPDSAccountProvisioner(cfg.Instance.Domain, cfg.PDS.URL,
				append(communities.PrivateHostOptions(cfg.IsDevEnv), communities.WithPDSAdminPassword(cfg.PDS.AdminPassword))...),
		},
		Sleep: sleepContext,
		Out: func(format string, args ...any) {
			fmt.Printf("rename-community-handles: "+format+"\n", args...)
		},
	}

	report, err := renameHandles(ctx, deps, opts)
	fmt.Printf("rename-community-handles: apply=%t revert=%t only=%v renamed=%d would-rename=%d already-renamed=%d skipped=%d pending=%d failed=%d\n",
		opts.Apply, opts.Revert, sortedNames(opts.Only), report.Renamed, report.WouldRename, report.AlreadyRenamed, report.Skipped, report.Pending, report.Failed)
	return err
}
