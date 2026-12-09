package communities_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"Coves/internal/core/communities"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The validation rules that are pure functions of the request, and therefore
// have no business needing a PDS to exercise.
//
// This file is the T0 complement to two T1 files, and the split is deliberate
// rather than tidy:
//
//   - service_create_validation_test.go (integration) owns the NAME rules,
//     because a name that passes has to go on and provision a real account for
//     the accepting direction to mean anything.
//   - service_identifier_resolution_test.go (integration) owns identifier
//     resolution, because three of the four accepted syntaxes end in a database
//     lookup and a stubbed repository would answer whatever key it was handed.
//
// What is left is what neither can reach cheaply: the request fields that are
// rejected without any lookup at all, and the handle regex, which is a pure
// function that happens to hang off the service.
//
// # HOW "THE REQUEST GOT PAST VALIDATION" IS OBSERVED
//
// There is nothing between validateCreateRequest and the provisioner, so
// acceptance has no return value of its own — a request that passes goes
// straight on to ProvisionCommunityAccount. Rather than leave the provisioner
// nil and read the resulting panic (which would also swallow a nil-dereference
// regression inside validation itself, and quietly turn it into a pass), these
// services get a REAL provisioner aimed at a PDS URL that cannot be parsed. It
// fails inside net/url before any socket is opened — microseconds, no DNS, no
// dial, so this stays a T0 test — and it fails with a message no validation rule
// produces. That message is the sentinel: seeing it means validation accepted
// the request and the next step refused it; not seeing it means validation is
// still the thing that answered.

// unparseablePDSURL is a PDS host that net/url rejects, so the provisioner
// returns before it can open a connection. It is a scheme-less "://", which
// url.Parse refuses with "missing protocol scheme".
const unparseablePDSURL = "://"

// reachedProvisioning is the substring CreateCommunity wraps every provisioner
// failure in, whether the provisioner stopped at the invite mint, a handle
// check or createAccount. No validation rule in the package produces it.
const reachedProvisioning = "failed to provision PDS account"

// newValidationService wires the fake repository to the fail-fast provisioner
// described above. provisionerOptions are added to the provisioner's options
// (e.g. an admin password).
func newValidationService(t *testing.T, provisionerOptions ...communities.PDSClientOption) (communities.Service, *fakeCommunityRepo) {
	t.Helper()
	repo := newFakeCommunityRepo()
	provisioner := communities.NewPDSAccountProvisioner(fakeInstanceDomain, unparseablePDSURL,
		append(communities.PrivateHostOptions(true), provisionerOptions...)...)
	service := communities.NewCommunityServiceWithPDSFactory(
		repo, unparseablePDSURL, fakeInstanceDID, fakeInstanceDomain, provisioner, nil, nil, nil,
		append(communities.PrivateHostOptions(true), newRoleAuthorizationFixture().option())...)
	return service, repo
}

// aValidCreateRequest is a request with nothing wrong with it. Each test breaks
// exactly one field, so a failure names the rule under test rather than
// whichever rule happens to run first.
func aValidCreateRequest() communities.CreateCommunityRequest {
	return communities.CreateCommunityRequest{
		Name:                   "gardening",
		DisplayName:            "Gardening",
		Description:            "things that grow",
		Visibility:             "public",
		CreatedByDID:           "did:plc:creator00000000000000",
		AllowExternalDiscovery: true,
	}
}

// requireRejectedBeforeProvisioning runs a create request and asserts it was
// refused by validation — not merely that it failed, but that it stopped before
// the provisioner was asked to create anything.
func requireRejectedBeforeProvisioning(
	t *testing.T, req communities.CreateCommunityRequest, provisionerOptions ...communities.PDSClientOption,
) error {
	t.Helper()
	service, repo := newValidationService(t, provisionerOptions...)

	community, err := service.CreateCommunity(context.Background(), req)
	require.Error(t, err, "the request was accepted and reached provisioning")
	assert.Nil(t, community)
	assert.NotContains(t, err.Error(), reachedProvisioning,
		"the request reached the PDS. Validation must refuse it first: past this point a name or a "+
			"visibility we do not accept has already cost an account creation on a live PDS")
	assert.Empty(t, repo.calls,
		"a rejected create must not touch the repository: a half-created community is worse than a 400")
	return err
}

func TestCreateCommunity_RejectsADescriptionNoRecordShouldCarry(t *testing.T) {
	t.Parallel()

	// The lexicon (social.coves.community.profile, create and update) caps the
	// description at 1000 graphemes and 10000 bytes; both limits apply.
	rejected := map[string]string{
		"one grapheme over the 1000-grapheme limit": strings.Repeat("a", 1001),
		// 401 family emoji: 401 graphemes but 10025 bytes.
		"under 1000 graphemes but over 10000 bytes": strings.Repeat("\U0001F468\u200D\U0001F469\u200D\U0001F467\u200D\U0001F466", 401),
	}
	for name, description := range rejected {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Description = description

			err := requireRejectedBeforeProvisioning(t, req)
			var validation *communities.ValidationError
			require.ErrorAs(t, err, &validation,
				"the description is written into an atProto record and echoed on every community page; "+
					"the cap has to be refused here rather than discovered by the PDS")
			assert.Equal(t, "description", validation.Field)
		})
	}

	accepted := map[string]string{
		// An off-by-one in the cap would reject a description a client is
		// entitled to send, and the client has no way to tell that from a real
		// rule.
		"exactly 1000 graphemes": strings.Repeat("a", 1000),
		// 1000 four-byte graphemes: 4000 bytes, over the old 3000-byte cap
		// but within both lexicon limits.
		"1000 four-byte graphemes (4000 bytes)": strings.Repeat("\U0001F600", 1000),
	}
	for name, description := range accepted {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Description = description

			requireAcceptedBy(t, req, "description")
		})
	}

	t.Run("an empty description is allowed", func(t *testing.T) {
		t.Parallel()
		req := aValidCreateRequest()
		req.Description = ""

		requireAcceptedBy(t, req, "description")
	})
}

func TestCreateCommunity_RejectsAVisibilityTheLexiconDoesNotDefine(t *testing.T) {
	t.Parallel()

	for _, visibility := range []string{"secret", "PUBLIC", "hidden", "friends-only", " public"} {
		t.Run(visibility, func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Visibility = visibility

			err := requireRejectedBeforeProvisioning(t, req)
			require.ErrorIsf(t, err, communities.ErrInvalidVisibility,
				"%q is not one of public, unlisted or private. Visibility decides who is served the "+
					"community's posts, so an unrecognised value must not be stored and then compared "+
					"against by string equality forever", visibility)
		})
	}

	// The three legal values, plus the empty string that CreateCommunity fills
	// in for a client that omitted the field entirely. None may be rejected for
	// their visibility.
	for _, visibility := range []string{"", "public", "unlisted", "private"} {
		t.Run("accepts "+visibilityName(visibility), func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Visibility = visibility

			_, err := validationOutcome(t, req)
			assert.NotErrorIsf(t, err, communities.ErrInvalidVisibility,
				"%q is a value the lexicon defines", visibilityName(visibility))
		})
	}
}

func visibilityName(visibility string) string {
	if visibility == "" {
		return "an omitted visibility, which defaults to public"
	}
	return visibility
}

func TestCreateCommunity_RequiresACreator(t *testing.T) {
	t.Parallel()
	req := aValidCreateRequest()
	req.CreatedByDID = ""

	err := requireRejectedBeforeProvisioning(t, req)
	var validation *communities.ValidationError
	require.ErrorAs(t, err, &validation)
	assert.Equal(t, "createdByDid", validation.Field,
		"createdBy is written into the community's profile record and is the only thing that ties a "+
			"community back to whoever asked for it; a community with no creator cannot be moderated "+
			"or reclaimed")
}

// TestCreateCommunity_DoesNotValidateHostedBy pins the asymmetry between the
// two DID fields on the request, which looks like an oversight and is not.
//
// createdByDid is client-supplied and required. hostedByDid is NOT validated,
// because CreateCommunity overwrites whatever the client sent with the
// instance's own DID before validation runs — a client must not be able to
// claim that some other instance hosts a community this one is creating. The
// observable consequence at T0 is narrow but exact: a request that supplies a
// foreign hostedByDid and omits createdByDid is rejected for the creator, never
// for the host.
func TestCreateCommunity_DoesNotValidateHostedBy(t *testing.T) {
	t.Parallel()

	t.Run("a foreign hostedByDid is never the reason a request is refused", func(t *testing.T) {
		t.Parallel()
		req := aValidCreateRequest()
		req.CreatedByDID = ""
		req.HostedByDID = "did:web:someone-else.invalid"

		err := requireRejectedBeforeProvisioning(t, req)
		var validation *communities.ValidationError
		require.ErrorAs(t, err, &validation)
		assert.Equal(t, "createdByDid", validation.Field,
			"if this ever says hostedByDid, the field has become a validated input — which means a "+
				"client can influence it, and the overwrite that makes it safe has been removed")
	})

	t.Run("an omitted hostedByDid is not a validation failure either", func(t *testing.T) {
		t.Parallel()
		req := aValidCreateRequest()
		req.HostedByDID = ""

		requireAcceptedBy(t, req, "hostedByDid")
	})
}

// validationAdminPassword is the PDS admin password the "with an admin
// password" rows configure on the provisioner.
const validationAdminPassword = "pds-admin-secret"

// The provisioner registers the handle "<name>.<instanceDomain>" with one
// createAccount. The derived PDS image takes labels of 3 to 24 characters there
// from any caller, and up to 63 when createAccount carries the PDS admin
// credentials. Community names are 3 to 24 characters with or without an admin
// password; a name outside 3-24 is always refused here, on the name field, with
// the limit named, rather than sent to the PDS to come back as an InvalidHandle
// refusal and a 500.
//
// Replaced contract: names were 3-32 characters, and 19-32 needed the admin
// password (refused with the 18-character limit named without one).
func TestCreateCommunity_NameFitsThePDSHandleLabel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		password string
	}{
		{"abc", ""},
		{"abcdefghijklmnopqr", ""},
		{"gardeningandflowers", ""},      // 19 characters, not on the PDS reserved list
		{"abcdefghijklmnopqrstuvwx", ""}, // 24 characters
		{"abc", validationAdminPassword},
		{"abcdefghijklmnopqr", validationAdminPassword},
		{"gardeningandflowers", validationAdminPassword},      // 19 characters, not on the PDS reserved list
		{"abcdefghijklmnopqrstuvwx", validationAdminPassword}, // 24 characters
	} {
		t.Run(fmt.Sprintf("a %d-character name %s reaches provisioning", len(tc.name), adminPasswordRow(tc.password)), func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Name = tc.name

			service, _ := newValidationService(t, adminPasswordOptions(tc.password)...)
			_, err := service.CreateCommunity(context.Background(), req)
			require.Error(t, err, "the fail-fast provisioner refuses every request that reaches it")
			assert.ErrorContains(t, err, reachedProvisioning,
				"a community name of this length is accepted")
		})
	}

	for _, tc := range []struct {
		name, limit string
	}{
		{"abcdefghijklmnopqrstuvwxy", "24"},        // 25 characters
		{"abcdefghijklmnopqrstuvwxyz012345", "24"}, // 32 characters, the replaced maximum
		{"ab", "3"},
	} {
		for _, password := range []string{"", validationAdminPassword} {
			t.Run(fmt.Sprintf("a %d-character name %s is refused before provisioning", len(tc.name), adminPasswordRow(password)), func(t *testing.T) {
				t.Parallel()
				req := aValidCreateRequest()
				req.Name = tc.name

				err := requireRejectedBeforeProvisioning(t, req, adminPasswordOptions(password)...)
				var validation *communities.ValidationError
				require.ErrorAs(t, err, &validation, "got %v", err)
				assert.Equal(t, "name", validation.Field)
				assert.ErrorContains(t, err, tc.limit,
					"the message has to name the limit: a client cannot change a name to fit a number it was not told")
				assert.NotContains(t, validation.Message, "reserved")
			})
		}
	}
}

// A name on the PDS's reserved list (news, nba, ...) that the Coves deny list
// allows becomes a handle only through createAccount with the PDS admin
// credentials, which the derived PDS image lets skip its reserved list. With an
// admin password the name reaches provisioning, with the same 3-24 character
// limit as any other name; without one it is refused here, on the name field,
// as reserved.
func TestCreateCommunity_PDSReservedNameNeedsTheAdminPassword(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"news",
		"music",
		"examplesyndicated", // 17 characters
	} {
		t.Run(name+" with an admin password reaches provisioning", func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Name = name

			service, _ := newValidationService(t, communities.WithPDSAdminPassword(validationAdminPassword))
			_, err := service.CreateCommunity(context.Background(), req)
			require.Error(t, err, "the fail-fast provisioner refuses every request that reaches it")
			assert.ErrorContains(t, err, reachedProvisioning,
				"a PDS-reserved name the Coves deny list allows is accepted with the admin password")
		})

		// Replaced contract: a PDS-reserved name reached provisioning without
		// an admin password while the derived PDS relaxed createAccount for
		// every caller.
		t.Run(name+" without an admin password is refused as reserved", func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Name = name

			err := requireRejectedBeforeProvisioning(t, req)
			var validation *communities.ValidationError
			require.ErrorAs(t, err, &validation, "got %v", err)
			assert.Equal(t, "name", validation.Field)
			assert.Contains(t, validation.Message, "reserved")
		})
	}
}

func adminPasswordOptions(password string) []communities.PDSClientOption {
	if password == "" {
		return nil
	}
	return []communities.PDSClientOption{communities.WithPDSAdminPassword(password)}
}

func adminPasswordRow(password string) string {
	if password == "" {
		return "without an admin password"
	}
	return "with an admin password"
}

// Coves refuses some community names outright, whether or not the PDS reserves
// them: feed and moderation words, staff and account words, and infrastructure
// labels. The refusal is on the name field, before any repository or PDS call,
// in any letter case. A name the PDS also reserves is refused by Coves's own
// list. Representative names only; the list itself lives in the implementation.
func TestCreateCommunity_RefusesNamesOnTheCovesDenyList(t *testing.T) {
	t.Parallel()

	denied := map[string]string{
		"feed sort hot":                         "hot",
		"feed sort best":                        "best",
		"feed sort rising":                      "rising",
		"feed sort controversial":               "controversial",
		"feed subscribed":                       "subscribed",
		"feed timeline":                         "timeline",
		"feed discover":                         "discover",
		"the product name":                      "coves",
		"the moderation log":                    "modlog",
		"staff admin, also PDS-reserved":        "admin",
		"support help, also PDS-reserved":       "help",
		"infrastructure api, also PDS-reserved": "api",
		"mixed case":                            "Admin",
		"hyphenated account word":               "sign-up",
		"network name":                          "bsky",
	}
	for caseName, name := range denied {
		t.Run(caseName, func(t *testing.T) {
			t.Parallel()
			req := aValidCreateRequest()
			req.Name = name

			err := requireRejectedBeforeProvisioning(t, req, communities.WithPDSAdminPassword(validationAdminPassword))
			var validation *communities.ValidationError
			require.ErrorAs(t, err, &validation, "got %v", err)
			assert.Equal(t, "name", validation.Field)
			assert.Contains(t, validation.Message, "is not available as a community name",
				"with an admin password configured a PDS-reserved name passes the reserved check, so the Coves deny list is what refuses it")
		})
	}
}

func TestValidateHandle(t *testing.T) {
	t.Parallel()
	service, _ := newFakeBackedService(t)

	t.Run("accepts the handles the provisioner generates", func(t *testing.T) {
		t.Parallel()
		for _, handle := range []string{
			"c-gardening.coves.social",
			"c-gardening.coves.co.uk",
			"c-book-club.dev.coves.social",
			"c-a.b.c",
			"c-123.coves.social",
			"C-Gardening.Coves.Social",
			strings.Repeat("a", 63) + ".coves.social",
		} {
			assert.NoErrorf(t, service.ValidateHandle(handle),
				"%q is a legal DNS hostname and the PDS will accept it as a handle; rejecting it here "+
					"fails a community after its account has already been provisioned", handle)
		}
	})

	t.Run("requires a handle at all", func(t *testing.T) {
		t.Parallel()
		err := service.ValidateHandle("")
		var validation *communities.ValidationError
		require.ErrorAs(t, err, &validation,
			"an empty handle is a missing field, distinct from a malformed one: the caller maps the "+
				"two to different messages")
		assert.Equal(t, "handle", validation.Field)
		assert.NotErrorIs(t, err, communities.ErrInvalidHandle)
	})

	t.Run("rejects strings a DNS name cannot be", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			handle string
		}{
			{"no dot at all", "cgardening"},
			{"a leading dot", ".coves.social"},
			{"a trailing dot", "c-gardening.coves.social."},
			{"consecutive dots", "c-gardening..social"},
			{"a leading hyphen in a label", "-gardening.coves.social"},
			{"a trailing hyphen in a label", "gardening-.coves.social"},
			{"a space", "c gardening.coves.social"},
			{"an underscore", "c_gardening.coves.social"},
			{"a slash", "c-gardening.coves.social/admin"},
			{"an at sign", "!gardening@coves.social"},
			{"a numeric TLD", "c-gardening.coves.123"},
			{"a label over 63 characters", strings.Repeat("a", 64) + ".coves.social"},
			{"a NUL byte", "c-garden\x00ing.coves.social"},
			{"a newline in the middle", "c-gardening.coves.social\nc-evil.coves.social"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				require.ErrorIsf(t, service.ValidateHandle(tc.handle), communities.ErrInvalidHandle,
					"%q must be refused: this handle is registered on a PDS and used as a lookup key, "+
						"so anything the regex lets through becomes a row that no client can address",
					tc.handle)
			})
		}
	})

	// The newline case above is the one worth calling out. Go's regexp is not
	// line-anchored by default only for ^ and $ in multiline mode, which this
	// pattern does not enable — but the distinction is subtle enough that a
	// future rewrite using (?m) would silently accept a two-line handle, and a
	// handle containing a newline is a log-injection primitive as well as an
	// unusable name.
}

// TestValidateHandle_PackageLevel covers the handle rules as the identity
// consumer reaches them: it holds a Repository, not a Service, so it calls the
// package-level function before storing a handle a fresh resolution verified.
func TestValidateHandle_PackageLevel(t *testing.T) {
	t.Parallel()

	for _, handle := range []string{
		"gaming.lemmy.world.ap.tdpl.io",
		"xn--wgv71a.example.jp.ap.tdpl.io",
	} {
		assert.NoErrorf(t, communities.ValidateHandle(handle),
			"%q is a bridged community handle the identity consumer must be able to store", handle)
	}

	require.ErrorIs(t, communities.ValidateHandle("-bad.example.com"), communities.ErrInvalidHandle,
		"a label starting with a hyphen is not a DNS name and must not be stored as a community handle")
}

// TestResolveScopedIdentifier_RejectsDomainsThatAreNotDomains covers the two
// isValidDomain branches the integration suite's table does not reach: an empty
// domain and one past the 253-character limit a DNS name has.
//
// Both are cheap here and only here, because neither can reach a lookup: the
// name is refused before "c-%s.%s" is ever assembled.
func TestResolveScopedIdentifier_RejectsDomainsThatAreNotDomains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name       string
		identifier string
	}{
		{"an empty domain", "!gardening@"},
		{"a domain of only whitespace", "!gardening@   "},
		{"a domain past the 253-character DNS limit", "!gardening@" + strings.Repeat("a.", 130) + "com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service, repo, _ := seededService(t)

			_, err := service.ResolveCommunityIdentifier(ctx, tc.identifier)
			require.Error(t, err)
			assert.True(t, communities.IsValidationError(err),
				"%q must be refused as malformed rather than looked up", tc.identifier)
			assert.Empty(t, repo.calls,
				"a domain that cannot be a domain must not become half of a database lookup key")
		})
	}
}

// validationOutcome reports whether a request survived validateCreateRequest,
// and — when it did not — the error validation answered with.
//
// Acceptance is read off the provisioner sentinel described in the file
// comment: an error naming the account-creation step means validation let the
// request through and the fail-fast provisioner refused it, which is as far as
// T0 can follow. The full accepting path, where a legal request goes on to
// provision a real account, is proven in service_create_validation_test.go
// against a real PDS.
func validationOutcome(
	t *testing.T, req communities.CreateCommunityRequest, provisionerOptions ...communities.PDSClientOption,
) (passed bool, err error) {
	t.Helper()
	service, _ := newValidationService(t, provisionerOptions...)

	_, err = service.CreateCommunity(context.Background(), req)
	if err != nil && strings.Contains(err.Error(), reachedProvisioning) {
		return true, nil
	}
	return err == nil, err
}

// requireAcceptedBy asserts that whatever happened to the request, the named
// field was not the reason it stopped.
func requireAcceptedBy(
	t *testing.T, req communities.CreateCommunityRequest, field string, provisionerOptions ...communities.PDSClientOption,
) {
	t.Helper()
	passed, err := validationOutcome(t, req, provisionerOptions...)
	if passed {
		return
	}
	var validation *communities.ValidationError
	require.ErrorAs(t, err, &validation, "the request failed for something other than a validation rule")
	require.NotEqualf(t, field, validation.Field,
		"%s was rejected, and this value is one a client is entitled to send", field)
}
