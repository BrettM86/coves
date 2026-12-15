package users

import (
	"context"
	"strings"

	"Coves/internal/core/blobs"
	coreerrors "Coves/internal/core/errors"
)

// isBidiControl reports whether r is a Unicode bidirectional control
// character: marks, embeddings, overrides and isolates.
func isBidiControl(r rune) bool {
	switch {
	case r == '\u200E', r == '\u200F', r == '\u061C':
		return true
	case r >= '\u202A' && r <= '\u202E':
		return true
	case r >= '\u2066' && r <= '\u2069':
		return true
	}
	return false
}

// NormalizeActorSearchQuery turns a raw people-search query into the form the
// repository matches against: trimmed, bidi controls removed, one leading @
// dropped and lower-cased. It is applied exactly once per request; it is not
// idempotent ("@@a" becomes "@a").
func NormalizeActorSearchQuery(raw string) string {
	withoutControls := strings.Map(func(r rune) rune {
		if isBidiControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	query := strings.TrimSpace(withoutControls)
	query = strings.TrimPrefix(query, "@")
	return strings.ToLower(query)
}

// ActorSearchRequest is a people-search request as the handler received it;
// Query is the raw q parameter.
type ActorSearchRequest struct {
	Query     string
	Limit     int
	Cursor    *string
	ViewerDID string
}

// ActorSearchQuery is what the repository receives; Query is normalized.
type ActorSearchQuery struct {
	Query     string
	Limit     int
	Cursor    *string
	ViewerDID string
}

// ActorSearchRepository finds accounts matching a normalized query.
type ActorSearchRepository interface {
	SearchActors(ctx context.Context, query ActorSearchQuery) ([]*User, *string, error)
}

// ProfileView is social.coves.actor.defs#profileView.
type ProfileView struct {
	DID            string  `json:"did"`
	Handle         string  `json:"handle"`
	DisplayName    *string `json:"displayName,omitempty"`
	Avatar         *string `json:"avatar,omitempty"`
	Origin         string  `json:"origin,omitempty"`
	OriginUsername string  `json:"originUsername,omitempty"`
	OriginURL      string  `json:"originUrl,omitempty"`
	OriginSoftware string  `json:"originSoftware,omitempty"`
	Aggregator     bool    `json:"aggregator,omitempty"`
}

// SearchActorsResponse is the social.coves.actor.searchActors output.
type SearchActorsResponse struct {
	Actors []ProfileView `json:"actors"`
	Cursor *string       `json:"cursor,omitempty"`
}

// SearchActorsTypeaheadResponse is the social.coves.actor.searchActorsTypeahead output.
type SearchActorsTypeaheadResponse struct {
	Actors []ProfileView `json:"actors"`
}

// ActorSearchService serves people search.
type ActorSearchService interface {
	SearchActors(ctx context.Context, req ActorSearchRequest) (*SearchActorsResponse, error)
	SearchActorsTypeahead(ctx context.Context, req ActorSearchRequest) (*SearchActorsTypeaheadResponse, error)
}

type actorSearchService struct {
	repo ActorSearchRepository
}

// NewActorSearchService builds the people-search service over repo.
func NewActorSearchService(repo ActorSearchRepository) ActorSearchService {
	return &actorSearchService{repo: repo}
}

func (s *actorSearchService) SearchActors(ctx context.Context, req ActorSearchRequest) (*SearchActorsResponse, error) {
	rows, cursor, err := s.search(ctx, req)
	if err != nil {
		return nil, err
	}
	return &SearchActorsResponse{Actors: profileViews(rows), Cursor: cursor}, nil
}

func (s *actorSearchService) SearchActorsTypeahead(ctx context.Context, req ActorSearchRequest) (*SearchActorsTypeaheadResponse, error) {
	req.Cursor = nil
	rows, _, err := s.search(ctx, req)
	if err != nil {
		return nil, err
	}
	return &SearchActorsTypeaheadResponse{Actors: profileViews(rows)}, nil
}

// search normalizes the query and runs it against the repository.
func (s *actorSearchService) search(ctx context.Context, req ActorSearchRequest) ([]*User, *string, error) {
	query := NormalizeActorSearchQuery(req.Query)
	if query == "" {
		return nil, nil, coreerrors.NewValidationError("q", "q must contain searchable text")
	}
	return s.repo.SearchActors(ctx, ActorSearchQuery{
		Query:     query,
		Limit:     req.Limit,
		Cursor:    req.Cursor,
		ViewerDID: req.ViewerDID,
	})
}

// profileViews builds social.coves.actor.defs#profileView for each row.
func profileViews(rows []*User) []ProfileView {
	views := make([]ProfileView, 0, len(rows))
	imageConfig := blobs.GetImageURLConfig()
	for _, row := range rows {
		view := ProfileView{
			DID:            row.DID,
			Handle:         row.Handle,
			Origin:         row.Origin,
			OriginUsername: row.OriginUsername,
			OriginURL:      row.OriginURL,
			OriginSoftware: row.OriginSoftware,
			Aggregator:     row.Aggregator,
		}
		if row.DisplayName != "" {
			displayName := row.DisplayName
			view.DisplayName = &displayName
		}
		if row.AvatarCID != "" {
			avatar := blobs.HydrateImageURL(imageConfig, row.PDSURL, row.DID, row.AvatarCID, "avatar_small")
			view.Avatar = &avatar
		}
		views = append(views, view)
	}
	return views
}
