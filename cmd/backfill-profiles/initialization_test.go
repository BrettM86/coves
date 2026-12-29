package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/internal/core/users"
)

const (
	profileDID      = "did:plc:abcdefghijklmnopqrstuvwx"
	profileHandle   = "profile.example.test"
	profilePDS      = "https://source.example.test"
	otherPDS        = "https://current.example.test"
	profileAvatar   = "bafyreib6tbnql2ux3whnfysbzabthaj2vvck53nimhbi5g5a7jgvgr5eqm"
	profileBanner   = "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si"
	profileResponse = `{"rev":"3l22222222222","value":{"displayName":"Fetched","description":"Bio",
		"avatar":{"$type":"blob","ref":{"$link":"` + profileAvatar + `"}},
		"banner":{"$type":"blob","ref":{"$link":"` + profileBanner + `"}},
		"origin":"asserted.test","originUsername":"remote","originUrl":"https://asserted.test/u/remote","originSoftware":"lemmy"}}`
)

type profileTransport func(*http.Request) string

func (response profileTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response(r))), Header: make(http.Header)}, nil
}

type commandProfiles struct {
	users.UserRepository
	current users.User
	written *users.UpdateProfileInput
}

func (p *commandProfiles) GetByDID(context.Context, string) (*users.User, error) {
	return &p.current, nil
}

func (p *commandProfiles) AccountSnapshot(context.Context, string) (users.AccountSnapshot, error) {
	return users.AccountSnapshot{DID: profileDID, Handle: profileHandle, Version: 7, HasUser: true}, nil
}

func (p *commandProfiles) UpdateProfile(_ context.Context, _ string, input users.UpdateProfileInput) (*users.User, error) {
	p.written = &input
	return &p.current, nil
}

func TestProfileInitializationCommand(t *testing.T) {
	store := &commandProfiles{current: users.User{DID: profileDID, Handle: profileHandle, PDSURL: profilePDS}}
	candidate := bareUser{did: profileDID, pdsURL: profilePDS}
	client := &http.Client{Transport: profileTransport(func(r *http.Request) string {
		if r.URL.Host == "current.example.test" {
			return `{"value":{}}`
		}
		return profileResponse
	})}
	var dry backfillStats
	processUser(t.Context(), client, store, candidate, true, &dry)
	require.Equal(t, int64(1), dry.updated.Load())
	require.Nil(t, store.written)
	processUser(t.Context(), client, store, candidate, false, &backfillStats{})
	input := store.written
	require.NotNil(t, input)
	require.Equal(t, "Fetched", *input.DisplayName)
	require.Equal(t, "Bio", *input.Description)
	require.Equal(t, profileAvatar, *input.AvatarCID)
	require.Equal(t, profileBanner, *input.BannerCID)
	require.Nil(t, input.Origin)
	require.Nil(t, input.OriginUsername)
	require.Nil(t, input.OriginURL)
	require.Nil(t, input.OriginSoftware)

	// The command's candidate list was built before the move. The current
	// source has no content, so neither skipping nor re-fetching can write.
	store.written = nil
	store.current.PDSURL = otherPDS
	processUser(t.Context(), client, store, candidate, false, &backfillStats{})
	require.Nil(t, store.written, "applied a record from a superseded candidate URL")
}
