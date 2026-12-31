package oauth

import (
	"context"
	"io"
	"net/http"
	"strings"

	"Coves/internal/core/saves"
)

// SavesProvisionBody is the only createSpace payload a private grant may send.
const SavesProvisionBody = `{"spaceType":"social.coves.feed.saves","skey":"self","policy":{"$type":"com.atproto.personalspace.policy"}}`

func (h *OAuthHandler) WithSavesProvision(ctx context.Context, w SavesGrantWork, session string, operation func(context.Context, string, SavesResourceRequest) error) error {
	var acknowledged bool
	err := h.withSavesResource(ctx, w, "provision", session, func(ctx context.Context, host string, send SavesResourceRequest) error {
		err := operation(ctx, host, send)
		acknowledged = err == nil
		return err
	})
	if acknowledged && err != nil {
		// Coordination failed after the provider replied. Prepare must
		// recheck the caller and reopen rather than retrying the create.
		return saves.ErrOutcomeUnknown
	}
	return err
}

func provisionRequest(ctx context.Context, host string, req *http.Request) (*http.Request, error) {
	endpoint := host + "/xrpc/com.atproto.space.createSpace"
	if req.Method != http.MethodPost || req.URL.String() != endpoint || req.Body == nil || req.Header.Get("Content-Type") != "application/json" {
		return nil, ErrSavesNotAuthorized
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, int64(len(SavesProvisionBody)+1)))
	_ = req.Body.Close()
	if err != nil || string(body) != SavesProvisionBody {
		return nil, ErrSavesNotAuthorized
	}
	// Rebuild rather than trusting a caller-supplied GetBody on DPoP challenge.
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(SavesProvisionBody))
	if err != nil {
		return nil, ErrSavesNotAuthorized
	}
	post.Header.Set("Content-Type", "application/json")
	return post, nil
}
