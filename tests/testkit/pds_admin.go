package testkit

import (
	"context"
	"encoding/base64"
)

// PDS administration: the operator actions a PDS host takes against a repo it
// hosts, through the PDS' own admin API (basic auth "admin" with the PDS admin
// password).
//
// The hermetic stack's PDS containers are configured with PDS_ADMIN_PASSWORD
// "admin" in docker-compose.ci.yml; the runner may override it through the
// same variable.

// updateSubjectStatusMethod is the PDS admin procedure that applies and
// reverses a repo takedown.
const updateSubjectStatusMethod = "com.atproto.admin.updateSubjectStatus"

// PDSAdminPassword is the test PDS' admin password: PDS_ADMIN_PASSWORD, or
// the hermetic stack's "admin". Tests that wire a production component needing
// the admin password (the community provisioner mints invites with it) take it
// from here so they agree with AdminClient.
func PDSAdminPassword() string { return envOr("PDS_ADMIN_PASSWORD", "admin") }

// AdminClient returns a client authenticated against this PDS' admin API.
func (p *PDS) AdminClient() *XRPCClient {
	credential := base64.StdEncoding.EncodeToString(
		[]byte("admin:" + PDSAdminPassword()))
	return p.Anon.WithHeader("Authorization", "Basic "+credential)
}

// TakeDownRepo applies a takedown to did's repo on this PDS, as the PDS
// operator would. reference is recorded as the takedown's ref. The PDS emits
// an #account event with status "takendown" for the repo.
func (p *PDS) TakeDownRepo(t TestingT, did, reference string) {
	t.Helper()
	p.setRepoTakedown(t, did, map[string]any{"applied": true, "ref": reference})
}

// RestoreRepo reverses a takedown on did's repo on this PDS. The PDS emits an
// #account event with the repo active again.
func (p *PDS) RestoreRepo(t TestingT, did string) {
	t.Helper()
	p.setRepoTakedown(t, did, map[string]any{"applied": false})
}

func (p *PDS) setRepoTakedown(t TestingT, did string, takedown map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), defaultXRPCTimeout)
	defer cancel()
	err := p.AdminClient().Procedure(ctx, updateSubjectStatusMethod, map[string]any{
		"subject": map[string]any{
			"$type": "com.atproto.admin.defs#repoRef",
			"did":   did,
		},
		"takedown": takedown,
	}, nil)
	if err != nil {
		t.Fatalf("%s on %s for %s (takedown %v): %v", updateSubjectStatusMethod, p.URL(), did, takedown, err)
	}
}

// MintInviteCode creates a single-use invite code through this PDS' admin API.
func (p *PDS) MintInviteCode(t TestingT) string {
	t.Helper()
	var resp struct {
		Code string `json:"code"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultXRPCTimeout)
	defer cancel()
	if err := p.AdminClient().Procedure(ctx, "com.atproto.server.createInviteCode",
		map[string]int{"useCount": 1}, &resp); err != nil {
		t.Fatalf("testkit: minting an invite code on %s: %v", p.URL(), err)
		return ""
	}
	if resp.Code == "" {
		t.Fatalf("testkit: minting an invite code on %s: response carried no code", p.URL())
	}
	return resp.Code
}

// inviteCodeRequired reports whether this PDS' describeServer says account
// creation needs an invite code.
func (p *PDS) inviteCodeRequired(t TestingT) bool {
	t.Helper()
	var resp struct {
		InviteCodeRequired bool `json:"inviteCodeRequired"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultXRPCTimeout)
	defer cancel()
	if err := p.Anon.Query(ctx, "com.atproto.server.describeServer", nil, &resp); err != nil {
		t.Fatalf("testkit: describing %s: %v", p.URL(), err)
		return false
	}
	return resp.InviteCodeRequired
}
