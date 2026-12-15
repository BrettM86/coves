package users

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"Coves/internal/core/blobs"
	coreerrors "Coves/internal/core/errors"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeActorSearchQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "surrounding spaces and a leading @ are dropped, case folded", raw: "  @Alice ", want: "alice"},
		{name: "a leading right-to-left override is stripped", raw: "\u202ealice", want: "alice"},
		{name: "a right-to-left mark inside the text is stripped", raw: "ali\u200fce", want: "alice"},
		{name: "isolates around @ and spaces outside them", raw: " \u2067@Bob\u2069 ", want: "bob"},
		{name: "an Arabic letter mark and a left-to-right mark before the @", raw: "\u061c\u200e@x", want: "x"},
		{name: "only one leading @ is stripped", raw: "@@alice", want: "@alice"},
		{name: "upper case is folded", raw: "ALICE", want: "alice"},
		{name: "spaces only", raw: "  ", want: ""},
		{name: "a lone @", raw: "@", want: ""},
		{name: "bidi controls only", raw: "\u200e\u2066\u202a", want: ""},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, NormalizeActorSearchQuery(test.raw))
		})
	}
}

// fakeActorSearchRepository records every query it receives and answers with
// canned rows, cursor and error. It never reaches a database.
type fakeActorSearchRepository struct {
	queries []ActorSearchQuery
	rows    []*User
	cursor  *string
	err     error
}

func (f *fakeActorSearchRepository) SearchActors(_ context.Context, query ActorSearchQuery) ([]*User, *string, error) {
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.rows, f.cursor, nil
}

// actorSearchMethods runs one request through each service method so a
// behavior shared by both is asserted once.
var actorSearchMethods = []struct {
	name string
	call func(ActorSearchService, ActorSearchRequest) error
}{
	{name: "searchActors", call: func(s ActorSearchService, req ActorSearchRequest) error {
		_, err := s.SearchActors(context.Background(), req)
		return err
	}},
	{name: "searchActorsTypeahead", call: func(s ActorSearchService, req ActorSearchRequest) error {
		_, err := s.SearchActorsTypeahead(context.Background(), req)
		return err
	}},
}

func TestActorSearchService_NormalizesTheQueryExactlyOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want string
	}{
		{raw: "@Alice", want: "alice"},
		{raw: "alice", want: "alice"},
		{raw: "@@alice", want: "@alice"},
	}
	for _, method := range actorSearchMethods {
		for _, test := range tests {
			method, test := method, test
			t.Run(method.name+" "+test.raw, func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{}
				err := method.call(NewActorSearchService(repo), ActorSearchRequest{Query: test.raw, Limit: 10})

				require.NoError(t, err)
				require.Len(t, repo.queries, 1, "the repository must be called once")
				assert.Equal(t, test.want, repo.queries[0].Query)
			})
		}
	}
}

func TestActorSearchService_EmptyNormalizedQueryIsAValidationError(t *testing.T) {
	t.Parallel()

	for _, method := range actorSearchMethods {
		for _, raw := range []string{"  @ ", "\u200e"} {
			method, raw := method, raw
			t.Run(fmt.Sprintf("%s %q", method.name, raw), func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{}
				err := method.call(NewActorSearchService(repo), ActorSearchRequest{Query: raw, Limit: 10})

				require.Error(t, err, "a query empty after normalization must be refused")
				assert.True(t, coreerrors.IsValidationError(err), "error = %v, want a validation error", err)
				assert.Empty(t, repo.queries, "the repository must not be reached")
			})
		}
	}
}

func TestActorSearchService_SearchActorsPassesPagingThrough(t *testing.T) {
	t.Parallel()

	inputCursor := "page-two"
	nextCursor := "page-three"
	repo := &fakeActorSearchRepository{
		rows:   []*User{{DID: "did:plc:alice", Handle: "alice.coves.social"}},
		cursor: &nextCursor,
	}

	response, err := NewActorSearchService(repo).SearchActors(context.Background(), ActorSearchRequest{
		Query: "alice", Limit: 7, Cursor: &inputCursor, ViewerDID: "did:plc:viewer",
	})

	require.NoError(t, err)
	require.Len(t, repo.queries, 1, "the repository must be called once")
	got := repo.queries[0]
	assert.Equal(t, 7, got.Limit)
	require.NotNil(t, got.Cursor, "the request cursor must reach the repository")
	assert.Equal(t, "page-two", *got.Cursor)
	assert.Equal(t, "did:plc:viewer", got.ViewerDID)
	require.NotNil(t, response)
	require.NotNil(t, response.Cursor, "the repository cursor must be returned")
	assert.Equal(t, "page-three", *response.Cursor)
}

func TestActorSearchService_TypeaheadNeverPagesThrough(t *testing.T) {
	t.Parallel()

	inputCursor := "page-two"
	nextCursor := "page-three"
	repo := &fakeActorSearchRepository{
		rows:   []*User{{DID: "did:plc:alice", Handle: "alice.coves.social"}},
		cursor: &nextCursor,
	}

	response, err := NewActorSearchService(repo).SearchActorsTypeahead(context.Background(), ActorSearchRequest{
		Query: "al", Limit: 4, Cursor: &inputCursor, ViewerDID: "did:plc:viewer",
	})

	require.NoError(t, err)
	require.Len(t, repo.queries, 1, "the repository must be called once")
	got := repo.queries[0]
	assert.Nil(t, got.Cursor, "typeahead must not pass a cursor to the repository")
	assert.Equal(t, 4, got.Limit)
	assert.Equal(t, "did:plc:viewer", got.ViewerDID)
	require.NotNil(t, response)
	require.Len(t, response.Actors, 1)
	assert.Equal(t, "did:plc:alice", response.Actors[0].DID)
}

// TestActorSearchService_BuildsProfileViews sets the process-wide image URL
// configuration, so it must stay serial.
func TestActorSearchService_BuildsProfileViews(t *testing.T) {
	blobs.ResetImageURLConfigForTesting()
	t.Cleanup(blobs.ResetImageURLConfigForTesting)
	blobs.SetImageURLConfig(blobs.ImageURLConfig{ProxyEnabled: true, ProxyBaseURL: "https://img.example.test"})

	const avatarCID = "bafkreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"
	repo := &fakeActorSearchRepository{rows: []*User{
		{DID: "did:plc:alice", Handle: "alice.coves.social", PDSURL: "https://pds.coves.social", DisplayName: "Alice Smith", AvatarCID: avatarCID},
		{DID: "did:plc:plain", Handle: "plain.coves.social", PDSURL: "https://pds.coves.social"},
		{
			DID: "did:plc:bridged", Handle: "al-ice.lemmy.world.tdpl.io", PDSURL: "https://pds.tdpl.io",
			Origin: "lemmy.world", OriginUsername: "Al_Ice", OriginURL: "https://lemmy.world/u/Al_Ice", OriginSoftware: "lemmy",
			Aggregator: true,
		},
	}}

	response, err := NewActorSearchService(repo).SearchActors(context.Background(), ActorSearchRequest{Query: "al", Limit: 25})

	require.NoError(t, err)
	require.NotNil(t, response)
	require.Len(t, response.Actors, 3)

	native := response.Actors[0]
	assert.Equal(t, "did:plc:alice", native.DID)
	assert.Equal(t, "alice.coves.social", native.Handle)
	require.NotNil(t, native.DisplayName)
	assert.Equal(t, "Alice Smith", *native.DisplayName)
	require.NotNil(t, native.Avatar)
	assert.Equal(t, "https://img.example.test/img/avatar_small/plain/did:plc:alice/"+avatarCID, *native.Avatar)
	assert.False(t, native.Aggregator)
	assert.Empty(t, native.Origin)

	plain := response.Actors[1]
	assert.Equal(t, "did:plc:plain", plain.DID)
	assert.Nil(t, plain.DisplayName, "an empty display name must be omitted")
	assert.Nil(t, plain.Avatar, "an account with no avatar CID has no avatar")
	assert.False(t, plain.Aggregator)

	bridged := response.Actors[2]
	assert.Equal(t, "did:plc:bridged", bridged.DID)
	assert.Equal(t, "al-ice.lemmy.world.tdpl.io", bridged.Handle)
	assert.Equal(t, "lemmy.world", bridged.Origin)
	assert.Equal(t, "Al_Ice", bridged.OriginUsername)
	assert.Equal(t, "https://lemmy.world/u/Al_Ice", bridged.OriginURL)
	assert.Equal(t, "lemmy", bridged.OriginSoftware)
	assert.True(t, bridged.Aggregator, "an aggregator row must be flagged")
	assert.Nil(t, bridged.Avatar)
}

func TestActorSearchService_ReturnsRepositoryErrors(t *testing.T) {
	t.Parallel()

	repositoryFailure := errors.New("repository failed")
	for _, method := range actorSearchMethods {
		for _, want := range []error{repositoryFailure, fmt.Errorf("decode: %w", ErrInvalidCursor)} {
			method, want := method, want
			t.Run(method.name+" "+want.Error(), func(t *testing.T) {
				t.Parallel()
				repo := &fakeActorSearchRepository{err: want}
				err := method.call(NewActorSearchService(repo), ActorSearchRequest{Query: "alice", Limit: 10})

				assert.ErrorIs(t, err, want)
			})
		}
	}
}
