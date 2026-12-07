// Package moderationtest holds moderation test doubles shared by handler tests.
package moderationtest

import (
	"context"
	"slices"

	"Coves/internal/core/communities"
	"Coves/internal/core/moderation"
)

// CommunityViewer is a moderation.CommunityViewer answering from fixed maps.
// A pair absent from a map reads as no authority or no role.
type CommunityViewer struct {
	// Authority maps community DID -> viewer DID -> the viewer's authority.
	Authority map[string]map[string]moderation.CommunityViewerAuthority
	// Roles maps community DID -> subject DID -> whether the subject holds a role.
	Roles map[string]map[string]bool
	// Marks answers ActiveCommunityMarks; nil reads as no marks.
	Marks *CommunityMarkReader
}

// ActiveCommunityMarks answers from Marks, or no marks when Marks is nil.
func (v CommunityViewer) ActiveCommunityMarks(ctx context.Context, subjectURIs []string) ([]moderation.CommunityMark, error) {
	if v.Marks == nil {
		return nil, nil
	}
	return v.Marks.ActiveCommunityMarks(ctx, subjectURIs)
}

// CommunityMarkReader is a moderation.ActiveCommunityMarkReader answering
// from a fixed list of marks. It records the subject URIs of each call.
type CommunityMarkReader struct {
	// Marks are the active community marks; a call returns those whose
	// subject it asked for.
	Marks []moderation.CommunityMark
	// Err, when set, fails every call.
	Err error
	// Calls records the subject URIs of each call, in order.
	Calls [][]string
}

// ActiveCommunityMarks records the call and returns the configured marks on
// subjectURIs, or Err.
func (r *CommunityMarkReader) ActiveCommunityMarks(_ context.Context, subjectURIs []string) ([]moderation.CommunityMark, error) {
	r.Calls = append(r.Calls, append([]string(nil), subjectURIs...))
	if r.Err != nil {
		return nil, r.Err
	}
	var marks []moderation.CommunityMark
	for _, mark := range r.Marks {
		if slices.Contains(subjectURIs, mark.SubjectURI) {
			marks = append(marks, mark)
		}
	}
	return marks, nil
}

// ViewerAuthority returns the configured authority of viewerDID in communityDID.
func (v CommunityViewer) ViewerAuthority(_ context.Context, communityDID, viewerDID string) (moderation.CommunityViewerAuthority, error) {
	return v.Authority[communityDID][viewerDID], nil
}

// ViewerMayModerate reports whether viewerDID has any configured authority.
func (v CommunityViewer) ViewerMayModerate(_ context.Context, viewerDID string) (bool, error) {
	for _, viewers := range v.Authority {
		if viewers[viewerDID] != moderation.CommunityAuthorityNone {
			return true, nil
		}
	}
	return false, nil
}

// Roster is a roster in which every subject configured as holding a role in
// communityDID is a moderator.
func (v CommunityViewer) Roster(_ context.Context, communityDID string) (communities.Roster, error) {
	var roster communities.Roster
	for subjectDID, holds := range v.Roles[communityDID] {
		if holds {
			roster.Moderators = append(roster.Moderators, communities.CommunityRole{
				CommunityDID: communityDID, SubjectDID: subjectDID, Role: communities.RoleModerator,
			})
		}
	}
	return roster, nil
}
