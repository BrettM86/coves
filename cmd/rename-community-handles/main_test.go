package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/core/users"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const renameDomain = "coves.example.com"

// fakeInstance is the hosted communities, the indexed users and the PDS'
// handle table over memory. A PDS rename lands in the AppView row
// appViewLag GetByDID calls later, as the identity event would; a negative lag
// means the event never arrives.
type fakeInstance struct {
	order       []string
	communities map[string]*communities.Community
	userHandles map[string]string // handle -> user DID
	usersErr    error
	pdsHandles  map[string]string // handle -> account DID
	// pdsLag is how many ResolveHandle calls after an update the PDS starts
	// answering with the new handle; a negative lag means never.
	pdsLag      int
	pdsReads    int
	resolveErrs []error // returned, one per call, before answering
	appViewLag  int
	pending     map[string]*pendingRename
	updates     []string // session renames (UpdateHandle), "<did> <handle>"
	// adminUpdates are admin renames (SetHandleAsAdmin), "<did> <handle>".
	adminUpdates []string
	updateErr    error
	sleeps       []time.Duration
	out          []string
}

type pendingRename struct {
	handle string
	reads  int
}

func newFakeInstance(rows ...*communities.Community) *fakeInstance {
	f := &fakeInstance{
		communities: map[string]*communities.Community{},
		userHandles: map[string]string{},
		pdsHandles:  map[string]string{},
		pending:     map[string]*pendingRename{},
	}
	for _, row := range rows {
		f.order = append(f.order, row.DID)
		f.communities[row.DID] = row
		f.pdsHandles[row.Handle] = row.DID
	}
	return f
}

func (f *fakeInstance) HostedCommunityDIDs(context.Context) ([]string, error) { return f.order, nil }

func (f *fakeInstance) GetByDID(_ context.Context, did string) (*communities.Community, error) {
	row, ok := f.communities[did]
	if !ok {
		return nil, communities.ErrCommunityNotFound
	}
	if p, ok := f.pending[did]; ok && f.appViewLag >= 0 {
		if p.reads >= f.appViewLag {
			row.Handle = p.handle
			delete(f.pending, did)
		} else {
			p.reads++
		}
	}
	copied := *row
	return &copied, nil
}

func (f *fakeInstance) GetDIDByHandle(_ context.Context, handle string) (string, error) {
	for _, row := range f.communities {
		if strings.EqualFold(row.Handle, handle) {
			return row.DID, nil
		}
	}
	return "", communities.ErrCommunityNotFound
}

func (f *fakeInstance) GetByHandle(_ context.Context, handle string) (*users.User, error) {
	if f.usersErr != nil {
		return nil, f.usersErr
	}
	if did, ok := f.userHandles[handle]; ok {
		return &users.User{DID: did, Handle: handle}, nil
	}
	return nil, users.ErrUserNotFound
}

func (f *fakeInstance) ResolveHandle(_ context.Context, _, handle string) (string, error) {
	if len(f.resolveErrs) > 0 {
		err := f.resolveErrs[0]
		f.resolveErrs = f.resolveErrs[1:]
		return "", err
	}
	if len(f.updates)+len(f.adminUpdates) > 0 && (f.pdsLag < 0 || f.pdsReads < f.pdsLag) {
		f.pdsReads++
		return "", nil
	}
	return f.pdsHandles[handle], nil
}

func (f *fakeInstance) UpdateHandle(_ context.Context, community *communities.Community, newHandle string) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.updates = append(f.updates, community.DID+" "+newHandle)
	f.applyPDSHandle(community, newHandle)
	return nil
}

// SetHandleAsAdmin is the admin route (com.atproto.admin.updateAccountHandle),
// which the PDS lets past its reserved-name list.
func (f *fakeInstance) SetHandleAsAdmin(_ context.Context, community *communities.Community, newHandle string) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.adminUpdates = append(f.adminUpdates, community.DID+" "+newHandle)
	f.applyPDSHandle(community, newHandle)
	return nil
}

func (f *fakeInstance) applyPDSHandle(community *communities.Community, newHandle string) {
	f.pdsReads = 0
	for handle, did := range f.pdsHandles {
		if did == community.DID {
			delete(f.pdsHandles, handle)
		}
	}
	f.pdsHandles[newHandle] = community.DID
	f.pending[community.DID] = &pendingRename{handle: newHandle}
}

func (f *fakeInstance) deps() renameDeps {
	return renameDeps{
		Hosted: f, Communities: f, Users: f, PDS: f,
		Sleep: func(_ context.Context, d time.Duration) error {
			f.sleeps = append(f.sleeps, d)
			return nil
		},
		Out: func(format string, args ...any) { f.out = append(f.out, fmt.Sprintf(format, args...)) },
	}
}

func (f *fakeInstance) pauses(d time.Duration) int {
	n := 0
	for _, slept := range f.sleeps {
		if slept == d {
			n++
		}
	}
	return n
}

func hosted(did, handle string) *communities.Community {
	return &communities.Community{
		DID: did, Handle: handle, PDSURL: "https://pds.example",
		PDSEmail: "c-x@" + renameDomain, PDSPassword: "pw",
	}
}

func applyOptions() renameOptions {
	return renameOptions{
		InstanceDomain: renameDomain, Apply: true,
		Pause: 10 * time.Second, Wait: 6 * time.Second, Poll: 2 * time.Second,
	}
}

func TestRenameHandles_DryRunWritesNothing(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	opts := applyOptions()
	opts.Apply = false

	report, err := renameHandles(context.Background(), f.deps(), opts)

	require.NoError(t, err)
	assert.Equal(t, renameReport{WouldRename: 1}, report)
	assert.Empty(t, f.updates)
	assert.Equal(t, []string{"would rename did:plc:hoops c-hoops.coves.example.com -> hoops.coves.example.com"}, f.out)
}

func TestRenameHandles_RenamesLegacyHandlesOneAtATimeWithAPause(t *testing.T) {
	f := newFakeInstance(
		hosted("did:plc:hoops", "c-hoops."+renameDomain),
		hosted("did:plc:bare", "cooking."+renameDomain),              // already bare
		hosted("did:plc:remote", "c-linux.lemmy-world.tdpl.example"), // another domain
		hosted("did:plc:deep", "c-a.b."+renameDomain),                // not one label
		hosted("did:plc:garden", "c-gardening."+renameDomain),
	)
	f.appViewLag = 1

	report, err := renameHandles(context.Background(), f.deps(), applyOptions())

	require.NoError(t, err)
	assert.Equal(t, renameReport{Renamed: 2}, report)
	assert.Equal(t, []string{"did:plc:hoops hoops.coves.example.com", "did:plc:garden gardening.coves.example.com"}, f.updates)
	assert.Equal(t, "hoops.coves.example.com", f.communities["did:plc:hoops"].Handle)
	assert.Equal(t, "cooking.coves.example.com", f.communities["did:plc:bare"].Handle)
	assert.Contains(t, f.out, "renamed did:plc:hoops c-hoops.coves.example.com -> hoops.coves.example.com",
		"the rollback record is printed")
	assert.Equal(t, 1, f.pauses(10*time.Second), "one pause between two renames, none before the first")
}

func TestRenameHandles_Skips(t *testing.T) {
	t.Run("a user holds the bare handle", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
		f.userHandles["hoops."+renameDomain] = "did:plc:fan"

		report, err := renameHandles(context.Background(), f.deps(), applyOptions())

		require.NoError(t, err)
		assert.Equal(t, renameReport{Skipped: 1}, report)
		assert.Empty(t, f.updates)
	})

	t.Run("another community holds the bare handle", func(t *testing.T) {
		f := newFakeInstance(
			hosted("did:plc:hoops", "c-hoops."+renameDomain),
			hosted("did:plc:newer", "hoops."+renameDomain),
		)
		f.pdsHandles["hoops."+renameDomain] = "" // not on this PDS, only in the index

		report, err := renameHandles(context.Background(), f.deps(), applyOptions())

		require.NoError(t, err)
		assert.Equal(t, renameReport{Skipped: 1}, report)
		assert.Empty(t, f.updates)
	})

	t.Run("the PDS resolves the bare handle to another account", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
		f.pdsHandles["hoops."+renameDomain] = "did:plc:unindexed"

		report, err := renameHandles(context.Background(), f.deps(), applyOptions())

		require.NoError(t, err)
		assert.Equal(t, renameReport{Skipped: 1}, report)
		assert.Empty(t, f.updates)
	})

	t.Run("a bare name the PDS refuses", func(t *testing.T) {
		f := newFakeInstance(
			hosted("did:plc:ab", "c-ab."+renameDomain),                          // too short
			hosted("did:plc:long", "c-abcdefghijklmnopqrstuvwxy."+renameDomain), // 25, too long
			hosted("did:plc:nba", "c-nba."+renameDomain),                        // reserved by the PDS
			hosted("did:plc:max", "c-abcdefghijklmnopqrstuvwx."+renameDomain),   // 24, accepted
		)

		report, err := renameHandles(context.Background(), f.deps(), applyOptions())

		require.NoError(t, err)
		assert.Equal(t, renameReport{Skipped: 3, Renamed: 1}, report)
		assert.Equal(t, []string{"did:plc:max abcdefghijklmnopqrstuvwx.coves.example.com"}, f.updates)
	})
}

func TestRenameHandles_AUserLookupErrorFailsTheCommunity(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	f.usersErr = errors.New("database is down")

	report, err := renameHandles(context.Background(), f.deps(), applyOptions())

	require.Error(t, err)
	assert.Equal(t, renameReport{Failed: 1}, report)
	assert.Empty(t, f.updates)
}

func TestRenameHandles_OnlyLimitsTheRun(t *testing.T) {
	f := newFakeInstance(
		hosted("did:plc:hoops", "c-hoops."+renameDomain),
		hosted("did:plc:garden", "c-gardening."+renameDomain),
	)
	opts := applyOptions()
	opts.Only = parseOnly(" C-Gardening ,")

	report, err := renameHandles(context.Background(), f.deps(), opts)

	require.NoError(t, err)
	assert.Equal(t, renameReport{Renamed: 1}, report)
	assert.Equal(t, []string{"did:plc:garden gardening.coves.example.com"}, f.updates)
}

func TestRenameHandles_AnOnlyNameThatMatchesNothingFails(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	opts := applyOptions()
	opts.Only = parseOnly("hoops,hopos")

	report, err := renameHandles(context.Background(), f.deps(), opts)

	require.Error(t, err)
	assert.Equal(t, renameReport{Renamed: 1, Failed: 1}, report)
	assert.Contains(t, f.out, `not found hopos: no hosted community named "hopos" on coves.example.com`)
}

// The PDS took the rename but the AppView never applied the identity event:
// the community is pending, the run exits non-zero, and a rerun does not call
// updateHandle a second time.
func TestRenameHandles_PendingWhenTheAppViewNeverCatchesUp(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	f.appViewLag = -1

	report, err := renameHandles(context.Background(), f.deps(), applyOptions())

	require.Error(t, err)
	assert.Equal(t, renameReport{Pending: 1}, report)
	assert.Len(t, f.updates, 1)

	// Rerun while the row is still stale: the event lands during the wait.
	f.appViewLag = 1
	report, err = renameHandles(context.Background(), f.deps(), applyOptions())

	require.NoError(t, err)
	assert.Equal(t, renameReport{AlreadyRenamed: 1}, report)
	assert.Len(t, f.updates, 1, "the rerun must not rename again")
	assert.Equal(t, "hoops.coves.example.com", f.communities["did:plc:hoops"].Handle)
}

func TestRenameHandles_PendingWhenThePDSDoesNotResolveTheNewHandleInTime(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	f.pdsLag = -1

	report, err := renameHandles(context.Background(), f.deps(), applyOptions())

	require.Error(t, err)
	assert.Equal(t, renameReport{Pending: 1}, report, "the PDS accepted the update, so it is not a failure")
	assert.Len(t, f.updates, 1)
}

func TestRenameHandles_AWaitRetriesATransientError(t *testing.T) {
	f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
	f.appViewLag = 0
	// The first resolve is the preflight; the second, in the PDS wait, fails once.
	deps := f.deps()
	calls := 0
	deps.PDS = resolveFlake{fakeInstance: f, failOn: 2, calls: &calls}

	report, err := renameHandles(context.Background(), deps, applyOptions())

	require.NoError(t, err)
	assert.Equal(t, renameReport{Renamed: 1}, report)
}

// resolveFlake fails the failOn-th ResolveHandle call once.
type resolveFlake struct {
	*fakeInstance
	failOn int
	calls  *int
}

func (r resolveFlake) ResolveHandle(ctx context.Context, pdsURL, handle string) (string, error) {
	*r.calls++
	if *r.calls == r.failOn {
		return "", errors.New("502 from the PDS")
	}
	return r.fakeInstance.ResolveHandle(ctx, pdsURL, handle)
}

func TestRenameHandles_AFailureIsCountedPacedAndTheRunContinues(t *testing.T) {
	f := newFakeInstance(
		hosted("did:plc:hoops", "c-hoops."+renameDomain),
		hosted("did:plc:garden", "c-gardening."+renameDomain),
	)
	f.updateErr = errors.New("PDS said no")

	report, err := renameHandles(context.Background(), f.deps(), applyOptions())

	require.Error(t, err)
	assert.Equal(t, renameReport{Failed: 2}, report)
	assert.Equal(t, "c-hoops.coves.example.com", f.communities["did:plc:hoops"].Handle)
	assert.Equal(t, 1, f.pauses(10*time.Second), "a failed updateHandle may have reached the PDS, so the next one waits")
	assert.Contains(t, f.out, "unconfirmed did:plc:hoops c-hoops.coves.example.com -> hoops.coves.example.com: PDS said no")
}

func TestRenameHandles_Revert(t *testing.T) {
	t.Run("needs -only", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:hoops", "hoops."+renameDomain))
		opts := applyOptions()
		opts.Revert = true

		_, err := renameHandles(context.Background(), f.deps(), opts)

		require.Error(t, err)
		assert.Empty(t, f.updates)
	})

	t.Run("moves only the named communities back", func(t *testing.T) {
		f := newFakeInstance(
			hosted("did:plc:hoops", "hoops."+renameDomain),
			hosted("did:plc:cooking", "cooking."+renameDomain),
			hosted("did:plc:garden", "c-gardening."+renameDomain),
		)
		opts := applyOptions()
		opts.Revert = true
		opts.Only = parseOnly("hoops,gardening")

		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{Renamed: 1, AlreadyRenamed: 1}, report, "gardening is already on c-")
		assert.Equal(t, []string{"did:plc:hoops c-hoops.coves.example.com"}, f.updates)
	})

	// The forward rename reached the PDS but the AppView row never followed.
	// The row still shows c-hoops; the PDS holds hoops. Revert must move the
	// PDS back, and the row already matches.
	t.Run("undoes a rename the AppView never saw", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
		f.appViewLag = -1
		_, err := renameHandles(context.Background(), f.deps(), applyOptions())
		require.Error(t, err, "pending")
		require.Equal(t, "c-hoops.coves.example.com", f.communities["did:plc:hoops"].Handle)

		opts := applyOptions()
		opts.Revert = true
		opts.Only = parseOnly("hoops")
		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{Renamed: 1}, report)
		assert.Equal(t, "did:plc:hoops c-hoops.coves.example.com", f.updates[len(f.updates)-1])
		assert.Equal(t, "did:plc:hoops", f.pdsHandles["c-hoops."+renameDomain])
	})
}

func TestParseFlags(t *testing.T) {
	_, _, err := parseFlags([]string{"-apply", "hoops"}, io.Discard)
	require.Error(t, err, "a stray argument must not widen the run to every community")

	_, _, err = parseFlags([]string{"-apply", "-only", "c-,"}, io.Discard)
	require.Error(t, err, "an -only that names nothing must not widen the run")

	_, _, err = parseFlags([]string{"-wait", "0s"}, io.Discard)
	require.Error(t, err)

	opts, timeout, err := parseFlags([]string{"-apply", "-only", "hoops"}, io.Discard)
	require.NoError(t, err)
	assert.True(t, opts.Apply)
	assert.Equal(t, map[string]bool{"hoops": true}, opts.Only)
	assert.Equal(t, time.Hour, timeout)
}

// fakePDSServer answers createSession, updateHandle, deleteSession and
// resolveHandle the way the PDS does, and records the bearer each call sent.
type fakePDSServer struct {
	mu          sync.Mutex
	sessionDID  string
	resolveBody string
	resolveCode int
	calls       []string
}

func (s *fakePDSServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	method := strings.TrimPrefix(r.URL.Path, "/xrpc/")
	detail := r.Header.Get("Authorization")
	if method == "com.atproto.server.createSession" {
		var in struct{ Identifier string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		detail = "as " + in.Identifier
	}
	if method == "com.atproto.admin.updateAccountHandle" {
		var in struct{ DID, Handle string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		detail += " " + in.DID + " " + in.Handle
	}
	s.calls = append(s.calls, method+" "+detail)
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "com.atproto.server.createSession":
		_ = json.NewEncoder(w).Encode(map[string]string{
			"did": s.sessionDID, "handle": "c-hoops.coves.example.com", "accessJwt": "access", "refreshJwt": "refresh",
		})
	case "com.atproto.identity.updateHandle", "com.atproto.server.deleteSession", "com.atproto.admin.updateAccountHandle":
		w.WriteHeader(http.StatusOK)
	case "com.atproto.identity.resolveHandle":
		w.WriteHeader(s.resolveCode)
		_, _ = io.WriteString(w, s.resolveBody)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newFakePDSServer(t *testing.T, s *fakePDSServer) *communities.Community {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(server.Close)
	community := hosted("did:plc:hoops", "c-hoops."+renameDomain)
	community.PDSURL = server.URL
	return community
}

// The session is opened with the DID, which a rename never changes, and
// revoked with the refresh token, which deleteSession requires.
func TestXRPCHandlePDS_UpdateHandleRevokesTheSessionWithTheRefreshToken(t *testing.T) {
	s := &fakePDSServer{sessionDID: "did:plc:hoops"}
	community := newFakePDSServer(t, s)
	pds := &xrpcHandlePDS{httpClient: http.DefaultClient}

	require.NoError(t, pds.UpdateHandle(context.Background(), community, "hoops.coves.example.com"))

	assert.Equal(t, []string{
		"com.atproto.server.createSession as did:plc:hoops",
		"com.atproto.identity.updateHandle Bearer access",
		"com.atproto.server.deleteSession Bearer refresh",
	}, s.calls)
}

func TestXRPCHandlePDS_ASessionForAnotherAccountRenamesNothing(t *testing.T) {
	s := &fakePDSServer{sessionDID: "did:plc:someone-else"}
	community := newFakePDSServer(t, s)
	pds := &xrpcHandlePDS{httpClient: http.DefaultClient}

	err := pds.UpdateHandle(context.Background(), community, "hoops.coves.example.com")

	require.Error(t, err)
	assert.Equal(t, []string{
		"com.atproto.server.createSession as did:plc:hoops",
		"com.atproto.server.deleteSession Bearer refresh",
	}, s.calls, "no updateHandle, and the stray session is still revoked")
}

func TestXRPCHandlePDS_ResolveHandle(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		body    string
		want    string
		wantErr bool
	}{
		{"found", 200, `{"did":"did:plc:hoops"}`, "did:plc:hoops", false},
		{"HandleNotFound is free", 400, `{"error":"HandleNotFound","message":"Unable to resolve handle"}`, "", false},
		{"another 400 is an error", 400, `{"error":"InvalidRequest","message":"bad"}`, "", true},
		{"a 500 is an error", 500, `{"error":"InternalServerError"}`, "", true},
		{"an empty DID is an error", 200, `{"did":""}`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakePDSServer{resolveCode: tc.code, resolveBody: tc.body}
			community := newFakePDSServer(t, s)
			pds := &xrpcHandlePDS{httpClient: http.DefaultClient}

			got, err := pds.ResolveHandle(context.Background(), community.PDSURL, "hoops.coves.example.com")

			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A reserved bare name (news, nba, ...) is one the PDS refuses through
// identity.updateHandle; only com.atproto.admin.updateAccountHandle takes it.
// With the admin route configured for the community's PDS, the forward rename
// goes that way. Everything else keeps the session route and its skips.
func TestRenameHandles_ReservedNamesUseTheAdminRoute(t *testing.T) {
	const adminPDS = "https://pds.example"

	t.Run("a reserved name is renamed with the admin route", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:news", "c-news."+renameDomain))
		opts := applyOptions()
		opts.AdminPDSURL = adminPDS

		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{Renamed: 1}, report)
		assert.Equal(t, []string{"did:plc:news news.coves.example.com"}, f.adminUpdates)
		assert.Empty(t, f.updates, "identity.updateHandle refuses a reserved name")
		assert.Equal(t, "news.coves.example.com", f.communities["did:plc:news"].Handle)
	})

	t.Run("a dry run reports the reserved name as one it would rename", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:news", "c-news."+renameDomain))
		opts := applyOptions()
		opts.Apply = false
		opts.AdminPDSURL = adminPDS

		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{WouldRename: 1}, report)
		assert.Empty(t, f.adminUpdates)
		assert.Empty(t, f.updates)
	})

	skipped := []struct {
		name        string
		community   *communities.Community
		adminPDSURL string
	}{
		{
			name:        "without the admin route a reserved name is still skipped",
			community:   hosted("did:plc:news", "c-news."+renameDomain),
			adminPDSURL: "",
		},
		{
			name: "a reserved name on another PDS is skipped",
			community: func() *communities.Community {
				c := hosted("did:plc:news", "c-news."+renameDomain)
				c.PDSURL = "https://other.example"
				return c
			}(),
			adminPDSURL: adminPDS,
		},
		{
			name:        "a reserved name shorter than 3 characters is skipped",
			community:   hosted("did:plc:at", "c-at."+renameDomain),
			adminPDSURL: adminPDS,
		},
	}
	for _, tc := range skipped {
		for _, apply := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s (apply=%t)", tc.name, apply), func(t *testing.T) {
				row := *tc.community
				f := newFakeInstance(&row)
				opts := applyOptions()
				opts.Apply = apply
				opts.AdminPDSURL = tc.adminPDSURL

				report, err := renameHandles(context.Background(), f.deps(), opts)

				require.NoError(t, err)
				assert.Equal(t, renameReport{Skipped: 1}, report)
				assert.Empty(t, f.adminUpdates)
				assert.Empty(t, f.updates)
			})
		}
	}

	t.Run("a revert of a reserved name uses the session route", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:news", "news."+renameDomain))
		opts := applyOptions()
		opts.AdminPDSURL = adminPDS
		opts.Revert = true
		opts.Only = parseOnly("news")

		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{Renamed: 1}, report)
		assert.Equal(t, []string{"did:plc:news c-news.coves.example.com"}, f.updates)
		assert.Empty(t, f.adminUpdates)
	})

	t.Run("an unreserved name uses the session route", func(t *testing.T) {
		f := newFakeInstance(hosted("did:plc:hoops", "c-hoops."+renameDomain))
		opts := applyOptions()
		opts.AdminPDSURL = adminPDS

		report, err := renameHandles(context.Background(), f.deps(), opts)

		require.NoError(t, err)
		assert.Equal(t, renameReport{Renamed: 1}, report)
		assert.Equal(t, []string{"did:plc:hoops hoops.coves.example.com"}, f.updates)
		assert.Empty(t, f.adminUpdates)
	})
}

// The admin route sends the PDS admin password as basic auth, without a
// community session, and only to the PDS the provisioner is configured for.
func TestXRPCHandlePDS_SetHandleAsAdmin(t *testing.T) {
	const adminPassword = "pds-admin-secret"

	t.Run("calls admin.updateAccountHandle on the configured PDS", func(t *testing.T) {
		s := &fakePDSServer{sessionDID: "did:plc:news"}
		community := newFakePDSServer(t, s)
		community.DID = "did:plc:news"
		provisioner := communities.NewPDSAccountProvisioner(renameDomain, community.PDSURL,
			append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword(adminPassword))...)
		pds := &xrpcHandlePDS{httpClient: http.DefaultClient, provisioner: provisioner}

		require.NoError(t, pds.SetHandleAsAdmin(context.Background(), community, "news.coves.example.com"))

		assert.Equal(t, []string{
			// base64("admin:pds-admin-secret")
			"com.atproto.admin.updateAccountHandle Basic YWRtaW46cGRzLWFkbWluLXNlY3JldA== did:plc:news news.coves.example.com",
		}, s.calls, "one admin call and no createSession")
	})

	t.Run("refuses a community on another PDS without sending the password", func(t *testing.T) {
		configured := &fakePDSServer{sessionDID: "did:plc:news"}
		configuredCommunity := newFakePDSServer(t, configured)
		other := &fakePDSServer{sessionDID: "did:plc:news"}
		community := newFakePDSServer(t, other)
		community.DID = "did:plc:news"
		provisioner := communities.NewPDSAccountProvisioner(renameDomain, configuredCommunity.PDSURL,
			append(communities.PrivateHostOptions(true), communities.WithPDSAdminPassword(adminPassword))...)
		pds := &xrpcHandlePDS{httpClient: http.DefaultClient, provisioner: provisioner}

		err := pds.SetHandleAsAdmin(context.Background(), community, "news.coves.example.com")

		require.Error(t, err)
		for _, call := range other.calls {
			assert.NotContains(t, call, "Basic", "the other PDS was sent the admin password")
		}
		assert.Empty(t, configured.calls)
	})
}
