package communities_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"Coves/internal/core/blobs"
	"Coves/internal/core/communities"
	"Coves/internal/validation"

	"github.com/bluesky-social/indigo/atproto/atdata"
	"github.com/bluesky-social/indigo/atproto/lexicon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The two functions that turn a community row into what a client receives.
//
// ToCommunityView and ToCommunityViewDetailed are the last thing that happens
// before a community is serialised onto the wire, and between them they copy
// twenty-two fields by hand. That is a transposition waiting to happen —
// member_count landing in subscriberCount, the banner hydrated with the avatar's
// CID — and none of it is visible from a service test, because both views were
// at zero coverage before this file: the API contracts observe the JSON, and the
// T1 service tests stop at the domain struct.
//
// Two things beyond the field mapping matter here:
//
//   - Which fields the LIST view deliberately omits. CommunityView carries no
//     description, no banner, no creator and no content warnings, because it is
//     rendered dozens at a time. A field quietly added to it is a payload
//     regression nothing else would catch.
//   - Which image preset each view asks for. The list view asks for
//     avatar_small (24px) and the detail view for avatar (80px) and banner. With
//     the image proxy disabled — the default, and what every other test in this
//     binary runs under — all three collapse to the same PDS blob URL, so the
//     distinction is only observable with the proxy on. That is the one test
//     below that is not parallel; see its comment.

// fieldNamesOf lists a struct's exported field names in declaration order. It
// is how the two tests below assert a SHAPE rather than a list of values: "this
// view carries exactly these fields" is the claim, and enumerating the fields
// one assert at a time proves only that the ones someone thought of are present.
func fieldNamesOf(view any) []string {
	structType := reflect.TypeOf(view)
	for structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	names := make([]string, 0, structType.NumField())
	for i := 0; i < structType.NumField(); i++ {
		names = append(names, structType.Field(i).Name)
	}
	return names
}

func fullCommunity() *communities.Community {
	return &communities.Community{
		ID:                     7,
		DID:                    "did:plc:viewcommunity00000000",
		Handle:                 "c-gardening.coves.example",
		Name:                   "gardening",
		Origin:                 "coves.example",
		DisplayName:            "Gardening",
		Description:            "things that grow",
		DescriptionFacets:      []byte(`[{"index":{"byteStart":0,"byteEnd":6}}]`),
		AvatarCID:              "bafyreiavatarcid",
		BannerCID:              "bafyreibannercid",
		PDSURL:                 "https://pds.invalid",
		OwnerDID:               "did:web:coves.example",
		CreatedByDID:           "did:plc:creator00000000000000",
		HostedByDID:            "did:web:coves.example",
		Visibility:             "unlisted",
		ModerationType:         "moderated",
		ContentWarnings:        []string{"spoilers"},
		AllowExternalDiscovery: true,
		SubscriberCount:        11,
		MemberCount:            22,
		PostCount:              33,
		CreatedAt:              time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
		UpdatedAt:              time.Date(2026, 4, 4, 5, 6, 7, 0, time.UTC),
		RecordURI:              "at://did:plc:viewcommunity00000000/social.coves.community.profile/self",
		RecordCID:              "bafyreirecordcid",
	}
}

func TestToCommunityView_CarriesTheListFields(t *testing.T) {
	t.Parallel()
	community := fullCommunity()

	view := community.ToCommunityView()

	assert.Equal(t, community.DID, view.DID)
	assert.Equal(t, community.Handle, view.Handle)
	assert.Equal(t, community.Name, view.Name)
	assert.Equal(t, community.DisplayName, view.DisplayName)
	assert.Equal(t, "!gardening@coves.example", view.DisplayHandle)
	assert.Equal(t, community.Origin, view.Origin)
	assert.Equal(t, community.Visibility, view.Visibility)

	// The three counters are the classic transposition: they are all ints, all
	// plausible in each other's slots, and wrong values look like real data.
	assert.Equal(t, 11, view.SubscriberCount)
	assert.Equal(t, 22, view.MemberCount)
	assert.Equal(t, 33, view.PostCount)

	assert.Contains(t, view.Avatar, community.AvatarCID,
		"the avatar must be served as a URL naming the community's own avatar blob. Asserted as "+
			"Contains rather than as an exact URL because the shape depends on whether the image "+
			"proxy is configured, and pinning either shape would make this a test of one env var")
	assert.NotContains(t, view.Avatar, community.BannerCID,
		"the list view hydrated the banner into the avatar slot")
}

func TestToCommunityView_OmitsTheDetailOnlyFields(t *testing.T) {
	t.Parallel()

	// Asserted structurally rather than field by field: the list view is the
	// payload rendered dozens at a time, so what it does NOT carry is the
	// contract. A new field appearing here fails this test and forces the
	// question of whether every list row should pay for it.
	view := fullCommunity().ToCommunityView()

	assert.Equal(t, []string{
		"DID", "Handle", "Name", "DisplayName", "DisplayHandle", "Origin", "OriginURL", "OriginSoftware", "Avatar",
		"Visibility", "SubscriberCount", "MemberCount", "PostCount", "BridgedStats", "Viewer",
	}, fieldNamesOf(view),
		"CommunityView's shape changed. If the new field belongs in a list of communities, add it "+
			"here; if it is detail-only, it belongs on CommunityViewDetailed instead")
}

func TestToCommunityViewDetailed_CarriesEverything(t *testing.T) {
	t.Parallel()
	community := fullCommunity()

	view := community.ToCommunityViewDetailed()

	assert.Equal(t, community.DID, view.DID)
	assert.Equal(t, community.Handle, view.Handle)
	assert.Equal(t, community.Name, view.Name)
	assert.Equal(t, community.DisplayName, view.DisplayName)
	assert.Equal(t, "!gardening@coves.example", view.DisplayHandle)
	assert.Equal(t, community.Origin, view.Origin)
	assert.Equal(t, community.Description, view.Description)
	assert.Equal(t, community.CreatedByDID, view.CreatedByDID)
	assert.Equal(t, community.HostedByDID, view.HostedByDID,
		"hostedBy is what tells a federated reader which instance is answerable for this community")
	assert.Equal(t, community.Visibility, view.Visibility)
	assert.Equal(t, community.ModerationType, view.ModerationType)
	assert.Equal(t, community.ContentWarnings, view.ContentWarnings)
	assert.Equal(t, community.CreatedAt, view.CreatedAt)
	assert.True(t, view.AllowExternalDiscovery)
	assert.Equal(t, 11, view.SubscriberCount)
	assert.Equal(t, 22, view.MemberCount)
	assert.Equal(t, 33, view.PostCount)

	assert.Contains(t, view.Avatar, community.AvatarCID)
	assert.Contains(t, view.Banner, community.BannerCID)
	assert.NotContains(t, view.Banner, community.AvatarCID,
		"the avatar and the banner are two different blobs and hydrating one from the other's CID "+
			"produces a page whose header is a 24-pixel icon stretched across it")
	assert.NotEqual(t, view.Avatar, view.Banner)
}

func TestCommunityViews_OmitTheSecretsTheRowCarries(t *testing.T) {
	t.Parallel()

	// A Community row holds the community's PDS password, access token, refresh
	// token and signing key. The views are what gets serialised to anonymous
	// callers, so the important property is not which fields they copy but that
	// these four are not among them. The struct tags on Community say `json:"-"`
	// for all of them, but a view is a different struct and inherits nothing.
	list := fieldNamesOf(fullCommunity().ToCommunityView())
	detailed := fieldNamesOf(fullCommunity().ToCommunityViewDetailed())

	for _, secret := range []string{
		"PDSPassword", "PDSAccessToken", "PDSRefreshToken", "SigningKeyPEM", "RotationKeyPEM",
		"PDSEmail", "PDSURL",
	} {
		assert.NotContainsf(t, list, secret, "CommunityView must not carry %s", secret)
		assert.NotContainsf(t, detailed, secret, "CommunityViewDetailed must not carry %s", secret)
	}
}

func TestCommunityViews_HandleAMissingImage(t *testing.T) {
	t.Parallel()
	community := fullCommunity()
	community.AvatarCID = ""
	community.BannerCID = ""

	list := community.ToCommunityView()
	detailed := community.ToCommunityViewDetailed()

	// Both view fields are `omitempty`, so an empty string disappears from the
	// JSON entirely and the client falls back to its placeholder. A URL built
	// from an empty CID would instead be a link that 404s, which renders as a
	// broken image rather than a default one.
	assert.Empty(t, list.Avatar, "a community with no avatar must produce no avatar URL")
	assert.Empty(t, detailed.Avatar)
	assert.Empty(t, detailed.Banner)
}

func TestGetDisplayHandle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		handle string
		want   string
	}{
		{"a canonical handle", "c-gaming.coves.social", "!gaming@coves.social"},
		{"a multi-label TLD", "c-gaming.coves.co.uk", "!gaming@coves.co.uk"},
		{"a subdomained instance", "c-test.dev.coves.social", "!test@dev.coves.social"},
		{"a name containing hyphens", "c-book-club.coves.social", "!book-club@coves.social"},

		// The fallbacks. Each returns the raw handle rather than a mangled !
		// form, because a handle this function cannot parse is still the only
		// name the community has, and rendering "!@" is worse than rendering
		// the DNS name.
		{"a handle with no c- prefix", "gaming.coves.social", "gaming.coves.social"},
		{"a handle that is only the prefix", "c-gaming", "c-gaming"},
		{"a handle whose name is empty", "c-.coves.social", "c-.coves.social"},
		{"an empty handle", "", ""},

		// "c-" alone has the prefix, nothing after it, and therefore no dot:
		// the no-dot branch catches it before the empty-name branch can.
		{"the bare prefix", "c-", "c-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			community := &communities.Community{Handle: tc.handle}
			assert.Equal(t, tc.want, community.GetDisplayHandle())
		})
	}
}

// TestGetDisplayHandle_Origin pins the other input: a validated Origin wins
// over whatever the DNS handle looks like. This is what lets a bridged
// community whose handle is comicstrips.lemmy-world.tdpl.io — no c- prefix, a
// domain nobody would want to read — render as !comicstrips@lemmy.world. The
// handle-derived form is only the fallback for rows that carry no origin.
func TestGetDisplayHandle_Origin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		handle string
		cname  string
		origin string
		want   string
	}{
		{"a bridged community", "comicstrips.lemmy-world.tdpl.io", "comicstrips", "lemmy.world", "!comicstrips@lemmy.world"},
		{"a native community", "c-nba.coves.social", "nba", "coves.social", "!nba@coves.social"},
		{"origin overrides a handle it disagrees with", "c-nba.dev.coves.social", "nba", "dev.coves.social", "!nba@dev.coves.social"},
		{"no origin falls back to the handle", "c-nba.coves.social", "nba", "", "!nba@coves.social"},
		{"no origin and an unprefixed handle stays raw", "comicstrips.lemmy-world.tdpl.io", "comicstrips", "", "comicstrips.lemmy-world.tdpl.io"},
		{"origin without a name cannot build the form", "c-nba.coves.social", "", "coves.social", "!nba@coves.social"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			community := &communities.Community{Handle: tc.handle, Name: tc.cname, Origin: tc.origin}
			assert.Equal(t, tc.want, community.GetDisplayHandle())
		})
	}
}

// TestCommunityViews_ImageProxyPresets is the only non-parallel test in this
// package's unit build, and it has to be.
//
// The preset each view asks for is unobservable with the image proxy disabled:
// blobs.HydrateImageURL ignores the preset entirely and returns the PDS blob URL
// for all three. Turning the proxy on is the only way to see the difference, and
// the switch is a package-level variable in blobs behind a write-once latch —
// process-global, with no injection seam. So this test owns that global for its
// duration.
//
// It is safe here for a reason that is worth writing down rather than assuming:
// Go runs every non-parallel top-level test to completion before resuming any
// paused parallel one, so nothing else in this binary reads the config while
// this test is writing it. Nothing else in the package reads it at all today —
// the config's other consumers are in comments, users and db/postgres, which are
// separate test binaries. If a parallel test in THIS package ever starts
// hydrating an image URL, this test and that one will race, and the fix is a
// config seam on the view functions rather than a mutex here.
func TestCommunityViews_ImageProxyPresets(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	t.Cleanup(blobs.ResetImageURLConfigForTesting)

	blobs.SetImageURLConfig(blobs.ImageURLConfig{
		ProxyEnabled: true,
		ProxyBaseURL: "https://images.invalid",
	})
	require.True(t, blobs.GetImageURLConfig().ProxyEnabled,
		"the config did not take; every assertion below would silently fall back to the direct PDS URL "+
			"and pass for the wrong reason")

	community := fullCommunity()
	list := community.ToCommunityView()
	detailed := community.ToCommunityViewDetailed()

	// The presets are sizes. A list rendering 50 communities at the 80-pixel
	// preset fetches 50 images an order of magnitude larger than it displays,
	// and the only place that decision is made is the string literal in these
	// two functions.
	assert.Contains(t, list.Avatar, "/avatar_small/",
		"the list view must request the 24-pixel preset")
	assert.Contains(t, detailed.Avatar, "/avatar/")
	assert.NotContains(t, detailed.Avatar, "avatar_small",
		"the detail view requested the list view's thumbnail; a community page would show a 24-pixel "+
			"avatar scaled up")
	assert.Contains(t, detailed.Banner, "/banner/")

	assert.Contains(t, list.Avatar, "https://images.invalid",
		"with the proxy enabled the URL must point at the proxy, not at the PDS: serving PDS blob "+
			"URLs directly is what the proxy exists to stop")
	assert.NotContains(t, list.Avatar, community.PDSURL)
}

// social.coves.community.get serves ToCommunityViewDetailed, and the lexicon
// declares descriptionFacets on communityViewDetailed. The stored facets (already
// sanitized on ingest) must reach the wire unchanged, be omitted when there are
// none, and be withheld with the description while the community is removed.
func TestToCommunityViewDetailed_ServesDescriptionFacets(t *testing.T) {
	const linkFacet = `[{"index":{"byteStart":8,"byteEnd":12},"features":[{"$type":"social.coves.richtext.facet#link","uri":"https://coves.example/wiki"}]}]`

	catalog := lexicon.NewBaseCatalog()
	require.NoError(t, catalog.LoadDirectory("../../atproto/lexicon"))

	withFacets := func(facets []byte, status string) *communities.Community {
		community := fullCommunity()
		community.Description = "See the wiki for rules"
		community.DescriptionFacets = facets
		community.Status = status
		return community
	}

	tests := []struct {
		name       string
		community  *communities.Community
		wantFacets string // "" means the key must be absent
	}{
		{"stored facets are served byte-identical", withFacets([]byte(linkFacet), ""), linkFacet},
		{"nil facets are omitted", withFacets(nil, ""), ""},
		{"empty facets are omitted", withFacets([]byte{}, ""), ""},
		{"stored empty array is omitted", withFacets([]byte("[]"), ""), ""},
		{"stored empty array with whitespace is omitted", withFacets([]byte(" [ \n] "), ""), ""},
		{"stored null is omitted", withFacets([]byte("null"), ""), ""},
		{"stored null with whitespace is omitted", withFacets([]byte(" null\n"), ""), ""},
		{"removed community withholds facets", withFacets([]byte(linkFacet), communities.CommunityStatusRemoved), ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := json.Marshal(tt.community.ToCommunityViewDetailed())
			require.NoError(t, err)

			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(body, &fields))
			got, present := fields["descriptionFacets"]

			if tt.wantFacets == "" {
				assert.False(t, present, "descriptionFacets must be absent, got %s", got)
				return
			}
			require.True(t, present, "descriptionFacets missing from view JSON: %s", body)
			assert.Equal(t, tt.wantFacets, string(got))

			data, err := atdata.UnmarshalJSON(body)
			require.NoError(t, err)
			data["$type"] = "social.coves.community.defs#communityViewDetailed"
			require.NoError(t, validation.ValidateData(catalog, data,
				"social.coves.community.defs#communityViewDetailed", 0))
		})
	}
}

func intPointer(value int) *int { return &value }

// renderedView is one community view as the conversion produced it and as the
// wire carries it, so the bridged stats cases below run once per view.
type renderedView struct {
	bridgedStats    *communities.BridgedStats
	subscriberCount int
	wire            map[string]json.RawMessage
}

func wireFields(t *testing.T, view any) map[string]json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(view)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	return fields
}

var communityViewRenderers = []struct {
	name   string
	render func(t *testing.T, community *communities.Community) renderedView
}{
	{"communityView", func(t *testing.T, community *communities.Community) renderedView {
		view := community.ToCommunityView()
		return renderedView{view.BridgedStats, view.SubscriberCount, wireFields(t, view)}
	}},
	{"communityViewDetailed", func(t *testing.T, community *communities.Community) renderedView {
		view := community.ToCommunityViewDetailed()
		return renderedView{view.BridgedStats, view.SubscriberCount, wireFields(t, view)}
	}},
}

// A bridged community's origin-instance counts reach clients as a separate
// bridgedStats object; subscriberCount stays the Coves count, never a sum.
func TestCommunityViews_BridgedStats(t *testing.T) {
	t.Parallel()
	asOf := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name             string
		subscribers      int
		posts            *int
		comments         *int
		activeUsersMonth *int
		asOf             *time.Time
		wantStats        *communities.BridgedStats
		wantWire         string // "" means no bridgedStats key
	}{
		{
			name:             "all counts",
			subscribers:      4321,
			posts:            intPointer(7),
			comments:         intPointer(8),
			activeUsersMonth: intPointer(9),
			asOf:             &asOf,
			wantStats: &communities.BridgedStats{
				Subscribers: 4321, Posts: intPointer(7), Comments: intPointer(8), ActiveUsersMonth: intPointer(9), AsOf: asOf,
			},
			wantWire: `{"subscribers":4321,"posts":7,"comments":8,"activeUsersMonth":9,"asOf":"2026-12-01T12:00:00Z"}`,
		},
		{
			name:        "explicit zero counts are served, absent counts omitted",
			subscribers: 0,
			posts:       intPointer(0),
			comments:    intPointer(0),
			asOf:        &asOf,
			wantStats: &communities.BridgedStats{
				Subscribers: 0, Posts: intPointer(0), Comments: intPointer(0), AsOf: asOf,
			},
			wantWire: `{"subscribers":0,"posts":0,"comments":0,"asOf":"2026-12-01T12:00:00Z"}`,
		},
		{
			name:        "required fields only",
			subscribers: 0,
			asOf:        &asOf,
			wantStats:   &communities.BridgedStats{Subscribers: 0, AsOf: asOf},
			wantWire:    `{"subscribers":0,"asOf":"2026-12-01T12:00:00Z"}`,
		},
		{
			name:        "no bridged stats record",
			subscribers: 99,
			posts:       intPointer(5),
		},
	}

	for _, renderer := range communityViewRenderers {
		for _, tc := range cases {
			t.Run(renderer.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				community := fullCommunity()
				community.BridgedSubscriberCount = tc.subscribers
				community.BridgedPostCount = tc.posts
				community.BridgedCommentCount = tc.comments
				community.BridgedActiveUsersMonth = tc.activeUsersMonth
				community.BridgedStatsAsOf = tc.asOf

				rendered := renderer.render(t, community)

				assert.Equal(t, tc.wantStats, rendered.bridgedStats)
				assert.Equal(t, 11, rendered.subscriberCount,
					"subscriberCount is the Coves subscriber count; bridged subscribers are served separately")
				raw, present := rendered.wire["bridgedStats"]
				if tc.wantWire == "" {
					assert.False(t, present, "a community without bridged stats must not serve a bridgedStats key, got %s", raw)
					return
				}
				require.True(t, present, "the view must serve a bridgedStats key")
				assert.JSONEq(t, tc.wantWire, string(raw))
			})
		}
	}
}

func TestToCommunityViewDetailed_RemovedCommunityWithholdsBridgedStats(t *testing.T) {
	t.Parallel()
	asOf := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	community := fullCommunity()
	community.Status = communities.CommunityStatusRemoved
	community.BridgedSubscriberCount = 4321
	community.BridgedPostCount = intPointer(7)
	community.BridgedStatsAsOf = &asOf

	view := community.ToCommunityViewDetailed()

	assert.Nil(t, view.BridgedStats)
	_, present := wireFields(t, view)["bridgedStats"]
	assert.False(t, present, "a removed community's detailed view must not serve bridgedStats")
}
