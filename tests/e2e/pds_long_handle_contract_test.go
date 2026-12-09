//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"Coves/tests/testkit"
)

// TestPDSLongHandleContract is the contract for the CI PDS handle policy:
// com.atproto.server.createAccount carrying the PDS admin credentials (basic
// auth admin:<PDS admin password>, as the AppView sends when creating a
// community) and the admin updateAccountHandle take a handle label of up to 63
// characters, and that createAccount also takes a label on the PDS reserved
// list. A createAccount without the admin credentials takes labels of up to 24
// characters (the everyday cap, raised from the stock 18) and keeps the
// reserved list, with a valid invite and on a PDS with invites off alike, and
// so does the account's own updateHandle. Each subtest creates its own account.
//
// Replaced contract: without the admin credentials the cap was the stock 18,
// so the refusal rows used 19-character labels.
func TestPDSLongHandleContract(t *testing.T) {
	pds := testkit.NewPDS(t)

	// 32 is a typical long community name; 63 is the DNS label maximum the
	// patched admin path allows.
	for _, length := range []int{32, 63} {
		t.Run(fmt.Sprintf("admin updateAccountHandle sets a %d-character label that then resolves", length), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()

			account := pds.CreateAccount(t)
			label := handleLabelOfLength(t, length)
			longHandle := pds.Endpoint.Handle(label)

			err := pds.AdminClient().Procedure(ctx, "com.atproto.admin.updateAccountHandle",
				map[string]string{"did": account.DID, "handle": longHandle}, nil)
			if err != nil {
				t.Fatalf("com.atproto.admin.updateAccountHandle(%s, %s) as admin: %v",
					account.DID, longHandle, err)
			}

			var resolved struct {
				DID string `json:"did"`
			}
			if err := pds.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
				url.Values{"handle": {longHandle}}, &resolved); err != nil {
				t.Fatalf("com.atproto.identity.resolveHandle(%s): %v", longHandle, err)
			}
			if resolved.DID != account.DID {
				t.Fatalf("resolveHandle(%s) = %q, want %q", longHandle, resolved.DID, account.DID)
			}
		})
	}

	// createAccount with the admin credentials on the patched image skips the
	// reserved-name list and takes labels up to 63 characters, so the AppView
	// creates every community on its real handle in one call. The
	// service-domain handle then resolves to the new account.
	for _, tc := range []struct {
		name  string
		label func(t *testing.T) string
	}{
		{"createAccount with the admin credentials takes a 32-character label that then resolves", func(t *testing.T) string { return handleLabelOfLength(t, 32) }},
		// sitenews is on the PDS reserved list and used by no other test. A
		// kept stack still holds the account an earlier run made, so it is
		// deleted before and after.
		{"createAccount with the admin credentials takes the PDS-reserved label sitenews that then resolves", func(t *testing.T) string {
			freeReservedHandle(t, pds, pds.Endpoint.Handle("sitenews"))
			return "sitenews"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()

			label := tc.label(t)
			handle := pds.Endpoint.Handle(label)
			var created struct {
				DID string `json:"did"`
			}
			if err := pds.AdminClient().Procedure(ctx, "com.atproto.server.createAccount", map[string]string{
				"handle":     handle,
				"email":      label + "-" + testkit.UniqueID(t) + "@test.com",
				"password":   testkit.DefaultPassword,
				"inviteCode": pds.MintInviteCode(t),
			}, &created); err != nil {
				t.Fatalf("com.atproto.server.createAccount(%s) with the admin credentials: %v", handle, err)
			}
			if created.DID == "" {
				t.Fatalf("com.atproto.server.createAccount(%s) returned no did", handle)
			}

			var resolved struct {
				DID string `json:"did"`
			}
			if err := pds.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
				url.Values{"handle": {handle}}, &resolved); err != nil {
				t.Fatalf("com.atproto.identity.resolveHandle(%s): %v", handle, err)
			}
			if resolved.DID != created.DID {
				t.Fatalf("resolveHandle(%s) = %q, want %q", handle, resolved.DID, created.DID)
			}
		})
	}

	// Without the admin credentials createAccount takes a label of up to 24
	// characters; the service-domain handle then resolves to the new account.
	t.Run("createAccount with a minted invite and no admin credentials takes a 24-character label that then resolves", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()

		label := handleLabelOfLength(t, 24)
		handle := pds.Endpoint.Handle(label)
		var created struct {
			DID string `json:"did"`
		}
		if err := pds.Anon.Procedure(ctx, "com.atproto.server.createAccount", map[string]string{
			"handle":     handle,
			"email":      label + "-" + testkit.UniqueID(t) + "@test.com",
			"password":   testkit.DefaultPassword,
			"inviteCode": pds.MintInviteCode(t),
		}, &created); err != nil {
			t.Fatalf("com.atproto.server.createAccount(%s) without the admin credentials: %v", handle, err)
		}
		if created.DID == "" {
			t.Fatalf("com.atproto.server.createAccount(%s) returned no did", handle)
		}
		requireHandleResolvesTo(ctx, t, pds, handle, created.DID)
	})

	// Without the admin credentials createAccount keeps the everyday rules, even
	// with a valid minted invite. Anyone holding an invite must not be able to
	// take a reserved or over-long handle. music is on the PDS reserved list and
	// used by no other test; should a broken PDS accept it, the account is
	// deleted before and after. The invites-off PDS is covered by
	// TestPDSLongHandleFederatedRefusals.
	requireCreateAccountRefusals(t, []createAccountRefusal{
		{
			"createAccount with a minted invite and no admin credentials refuses a 25-character label", pds, true,
			func(t *testing.T, _ *testkit.PDS) string { return handleLabelOfLength(t, 25) },
			"InvalidHandle", "Handle too long",
		},
		{
			"createAccount with a minted invite and no admin credentials refuses the PDS-reserved label music", pds, true,
			func(t *testing.T, target *testkit.PDS) string {
				freeReservedHandle(t, target, target.Endpoint.Handle("music"))
				return "music"
			},
			"HandleNotAvailable", "Reserved handle",
		},
	})

	// Basic credentials that are not the PDS admin's are refused outright: they
	// neither fall back to the stock path nor reach the relaxed one.
	for _, tc := range []struct {
		name               string
		username, password string
	}{
		{"createAccount with the wrong admin password is refused with 401", "admin", "not-the-admin-password"},
		{"createAccount with the admin password under another username is refused with 401", "notadmin", testkit.PDSAdminPassword()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()

			label := handleLabelOfLength(t, 25)
			handle := pds.Endpoint.Handle(label)
			credential := base64.StdEncoding.EncodeToString([]byte(tc.username + ":" + tc.password))
			err := pds.Anon.WithHeader("Authorization", "Basic "+credential).Procedure(ctx,
				"com.atproto.server.createAccount", map[string]string{
					"handle":     handle,
					"email":      label + "-" + testkit.UniqueID(t) + "@test.com",
					"password":   testkit.DefaultPassword,
					"inviteCode": pds.MintInviteCode(t),
				}, nil)
			var status *testkit.StatusError
			if !errors.As(err, &status) {
				t.Fatalf("createAccount(%s) with Basic %s:<…>: got %v, want an HTTP 401 XRPC error", handle, tc.username, err)
			}
			if status.StatusCode != http.StatusUnauthorized {
				t.Fatalf("createAccount(%s) with Basic %s:<…>: HTTP %d, want %d (%v)", handle, tc.username, status.StatusCode, http.StatusUnauthorized, err)
			}
			if resolveErr := pds.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
				url.Values{"handle": {handle}}, &struct{}{}); resolveErr == nil {
				t.Fatalf("resolveHandle(%s) succeeded after a refused createAccount, want no such handle", handle)
			}
		})
	}

	// The account's own updateHandle keeps the reserved-name list: only
	// createAccount with the admin credentials skips it. weather is on the PDS
	// reserved list and used by no other test.
	t.Run("the account's own updateHandle refuses the PDS-reserved label weather", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()

		account := pds.CreateAccount(t)
		handle := pds.Endpoint.Handle("weather")
		err := account.XRPC().Procedure(ctx, "com.atproto.identity.updateHandle",
			map[string]string{"handle": handle}, nil)
		requireHandleRefusal(t, "com.atproto.identity.updateHandle("+handle+") as "+account.DID, err,
			"HandleNotAvailable", "Reserved handle")
	})

	t.Run("the account's own updateHandle sets a 24-character label that then resolves", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()

		account := pds.CreateAccount(t)
		handle := pds.Endpoint.Handle(handleLabelOfLength(t, 24))
		if err := account.XRPC().Procedure(ctx, "com.atproto.identity.updateHandle",
			map[string]string{"handle": handle}, nil); err != nil {
			t.Fatalf("com.atproto.identity.updateHandle(%s) as %s: %v", handle, account.DID, err)
		}
		requireHandleResolvesTo(ctx, t, pds, handle, account.DID)
	})

	t.Run("the account's own updateHandle refuses a 25-character label", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()

		account := pds.CreateAccount(t)
		handle := pds.Endpoint.Handle(handleLabelOfLength(t, 25))
		err := account.XRPC().Procedure(ctx, "com.atproto.identity.updateHandle",
			map[string]string{"handle": handle}, nil)
		requireHandleRefusal(t, "com.atproto.identity.updateHandle("+handle+") as "+account.DID, err,
			"InvalidHandle", "Handle too long")
	})
}

// requireHandleResolvesTo asserts that handle resolves to wantDID on target.
// TestPDSLongHandleFederatedRefusals pins the everyday rules on the CI's second
// PDS, which runs with invites off: without the admin credentials anyone at all
// could otherwise take a reserved or over-long handle there. Its name contains
// "Federat" so make test-e2e-dev, which has no second PDS, skips it.
func TestPDSLongHandleFederatedRefusals(t *testing.T) {
	federated := testkit.NewFederatedPDS(t)
	requireCreateAccountRefusals(t, []createAccountRefusal{
		{
			"createAccount on the invites-off federated PDS without admin credentials refuses a 25-character label", federated, false,
			func(t *testing.T, _ *testkit.PDS) string { return handleLabelOfLength(t, 25) },
			"InvalidHandle", "Handle too long",
		},
		{
			"createAccount on the invites-off federated PDS without admin credentials refuses the PDS-reserved label jobs", federated, false,
			func(t *testing.T, target *testkit.PDS) string {
				freeReservedHandle(t, target, target.Endpoint.Handle("jobs"))
				return "jobs"
			},
			"HandleNotAvailable", "Reserved handle",
		},
	})
}

// createAccountRefusal is one createAccount the PDS must refuse because the
// request carries no admin credentials.
type createAccountRefusal struct {
	name                   string
	target                 *testkit.PDS
	invite                 bool
	label                  func(t *testing.T, target *testkit.PDS) string
	wantError, wantMessage string
}

func requireCreateAccountRefusals(t *testing.T, rows []createAccountRefusal) {
	t.Helper()
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()

			label := tc.label(t, tc.target)
			handle := tc.target.Endpoint.Handle(label)
			input := map[string]string{
				"handle":   handle,
				"email":    label + "-" + testkit.UniqueID(t) + "@test.com",
				"password": testkit.DefaultPassword,
			}
			if tc.invite {
				input["inviteCode"] = tc.target.MintInviteCode(t)
			}
			err := tc.target.Anon.Procedure(ctx, "com.atproto.server.createAccount", input, nil)
			requireHandleRefusal(t, "com.atproto.server.createAccount("+handle+") on "+tc.target.URL()+
				" without the admin credentials", err, tc.wantError, tc.wantMessage)
		})
	}
}

func requireHandleResolvesTo(ctx context.Context, t *testing.T, target *testkit.PDS, handle, wantDID string) {
	t.Helper()
	var resolved struct {
		DID string `json:"did"`
	}
	if err := target.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
		url.Values{"handle": {handle}}, &resolved); err != nil {
		t.Fatalf("com.atproto.identity.resolveHandle(%s): %v", handle, err)
	}
	if resolved.DID != wantDID {
		t.Fatalf("resolveHandle(%s) = %q, want %q", handle, resolved.DID, wantDID)
	}
}

// handleLabelOfLength returns a unique handle label of exactly length
// characters: a UniqueID, a hyphen, then "x" filler. The UniqueID contains no
// hyphen, so two labels built from different IDs cannot coincide.
func handleLabelOfLength(t *testing.T, length int) string {
	t.Helper()
	id := testkit.UniqueID(t)
	fill := length - len(id) - 1
	if fill < 1 {
		t.Fatalf("UniqueID %q (%d chars) leaves no room for a %d-character label", id, len(id), length)
	}
	label := id + "-" + strings.Repeat("x", fill)
	if len(label) != length {
		t.Fatalf("label %q is %d characters, want %d", label, len(label), length)
	}
	return label
}

// freeReservedHandle deletes, through the PDS admin API, the account holding
// handle on target, now and again when the test ends. Reserved labels are fixed,
// and a kept stack (COVES_CI_KEEP_STACK) still holds the account an earlier run
// made with one.
func freeReservedHandle(t *testing.T, target *testkit.PDS, handle string) {
	t.Helper()
	deleteHolder := func() {
		ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
		defer cancel()
		var resolved struct {
			DID string `json:"did"`
		}
		err := target.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
			url.Values{"handle": {handle}}, &resolved)
		var status *testkit.StatusError
		if errors.As(err, &status) && status.StatusCode == http.StatusBadRequest {
			return // no account holds handle
		}
		if err != nil {
			t.Fatalf("com.atproto.identity.resolveHandle(%s) on %s: %v", handle, target.URL(), err)
		}
		if err := target.AdminClient().Procedure(ctx, "com.atproto.admin.deleteAccount",
			map[string]string{"did": resolved.DID}, nil); err != nil {
			t.Fatalf("com.atproto.admin.deleteAccount(%s), the holder of %s on %s: %v",
				resolved.DID, handle, target.URL(), err)
		}
	}
	deleteHolder()
	t.Cleanup(deleteHolder)
}

// requireHandleRefusal asserts err is a PDS handle refusal: HTTP 400 with the XRPC
// error wantError and a message containing wantMessage.
func requireHandleRefusal(t *testing.T, call string, err error, wantError, wantMessage string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s succeeded, want HTTP 400 %s %q", call, wantError, wantMessage)
	}
	var status *testkit.StatusError
	if !errors.As(err, &status) {
		t.Fatalf("%s failed with %T (%v), want an XRPC error response", call, err, err)
	}
	if status.StatusCode != http.StatusBadRequest {
		t.Errorf("%s: HTTP %d, want %d (%v)", call, status.StatusCode, http.StatusBadRequest, err)
	}
	if status.XRPCError != wantError {
		t.Errorf("%s: XRPC error %q, want %q (%v)", call, status.XRPCError, wantError, err)
	}
	if !strings.Contains(status.XRPCMessage, wantMessage) {
		t.Errorf("%s: message %q, want it to contain %q", call, status.XRPCMessage, wantMessage)
	}
}

// TestCommunityCreateLongNameTakesTheBareHandle: an authorized creator creates
// a community whose name is over the stock createAccount limits: 24 characters
// (the community name maximum, over the stock 18-character label cap), or a
// word on the PDS reserved list that
// the Coves deny list allows. The AppView creates the account directly on its
// bare handle <name>.coves.social with one createAccount, so the community
// answers with that handle, the PDS resolves it to the community's DID, and
// the DID's PLC log is the single genesis operation naming that handle (a
// placeholder handle followed by an admin rename would leave two operations).
func TestCommunityCreateLongNameTakesTheBareHandle(t *testing.T) {
	p := newPipeline(t)
	creator := p.IndexedAccount(t, "lnc")
	creatorClient := p.AppView.As(p.AppView.SignIn(t, creator))

	for _, tc := range []struct {
		row  string
		name func(t *testing.T) string
	}{
		// Replaced contract: this row was 32 characters, the old maximum.
		{"a 24-character name", func(t *testing.T) string { return handleLabelOfLength(t, 24) }},
		// blogs is on the PDS reserved list, not on the Coves deny list, and
		// used by no other test. A kept stack still holds the account an
		// earlier run made, so it is deleted before and after.
		{"the PDS-reserved name blogs", func(t *testing.T) string {
			freeReservedHandle(t, p.PDS, communityHandleFor("blogs"))
			return "blogs"
		}},
	} {
		t.Run(tc.row, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
			defer cancel()

			name := tc.name(t)
			if strings.HasPrefix(name, "c-") {
				t.Fatalf("name %q starts with the reserved c- prefix", name)
			}
			wantHandle := communityHandleFor(name)

			var created struct {
				DID    string `json:"did"`
				Handle string `json:"handle"`
			}
			if err := creatorClient.Procedure(ctx, "social.coves.community.create", map[string]any{
				"name": name, "description": "a community named " + name,
			}, &created); err != nil {
				t.Fatalf("social.coves.community.create(name=%q): %v", name, err)
			}
			if created.Handle != wantHandle {
				t.Fatalf("community.create handle = %q, want %q", created.Handle, wantHandle)
			}
			if created.DID == "" {
				t.Fatalf("community.create returned no did")
			}

			var resolved struct {
				DID string `json:"did"`
			}
			if err := p.PDS.Anon.Query(ctx, "com.atproto.identity.resolveHandle",
				url.Values{"handle": {wantHandle}}, &resolved); err != nil {
				t.Fatalf("com.atproto.identity.resolveHandle(%s): %v", wantHandle, err)
			}
			if resolved.DID != created.DID {
				t.Fatalf("resolveHandle(%s) = %q, want the community DID %q", wantHandle, resolved.DID, created.DID)
			}

			log := plcOperationLog(ctx, t, created.DID)
			if len(log) != 1 {
				t.Fatalf("PLC log of %s has %d operations, want 1 (the genesis on %s): %+v",
					created.DID, len(log), wantHandle, log)
			}
			if want := []string{"at://" + wantHandle}; !slices.Equal(log[0].AlsoKnownAs, want) {
				t.Fatalf("PLC genesis of %s alsoKnownAs = %q, want %q", created.DID, log[0].AlsoKnownAs, want)
			}
		})
	}
}

// plcOperation is the slice of a PLC operation the contract reads.
type plcOperation struct {
	Type        string   `json:"type"`
	AlsoKnownAs []string `json:"alsoKnownAs"`
}

// plcOperationLog reads did's operation log from the stack's PLC directory
// (GET /<did>/log), oldest first.
func plcOperationLog(ctx context.Context, t *testing.T, did string) []plcOperation {
	t.Helper()
	logURL := testkit.Endpoints().PLC.BaseURL + "/" + url.PathEscape(did) + "/log"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL, nil)
	if err != nil {
		t.Fatalf("building GET %s: %v", logURL, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", logURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d", logURL, resp.StatusCode)
	}
	var log []plcOperation
	if err := json.NewDecoder(resp.Body).Decode(&log); err != nil {
		t.Fatalf("decoding GET %s: %v", logURL, err)
	}
	return log
}
