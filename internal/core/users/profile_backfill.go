package users

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"

	"Coves/internal/atproto/pds"
)

// ProfileCollection is the atProto collection holding Coves user profiles.
// The profile record always lives at rkey "self" in the user's own repository.
const ProfileCollection = "social.coves.actor.profile"

// profileRecordRKey is the fixed rkey for profile records (one profile per repo).
const profileRecordRKey = "self"

// maxProfileResponseBytes bounds how much of a PDS getRecord response we read.
// A legitimate profile record is well under this; the cap protects against a
// misbehaving or malicious PDS streaming an unbounded body.
const maxProfileResponseBytes = 1 << 20 // 1 MiB

// Field caps are the social.coves.actor.profile lexicon's. The users CHECK
// constraints (migration 060) enforce the byte caps; Postgres cannot count
// graphemes. Overlong values from an untrusted PDS are truncated rather than
// rejected: a truncated profile indexes fine, while an over-limit UPDATE would
// fail the constraint forever on every re-index.
const (
	maxDisplayNameGraphemes = 64
	maxDisplayNameBytes     = 640
	maxDescriptionGraphemes = 256
	maxDescriptionBytes     = 2560
)

// maxBlobCIDLength caps the accepted length of a blob ref's $link. Real CIDs
// are ~59 chars (CIDv1 base32); anything past this is not a plausible CID.
const maxBlobCIDLength = 256

type initializationKey struct{}

type initialization struct {
	source string
	before ProfileProgress
}

// ProfileInitialization reports the getRecord source and pre-fetch progress.
// The repository must also require a matching LookupSnapshot under lock.
func ProfileInitialization(ctx context.Context) (string, ProfileProgress, bool) {
	initial, ok := ctx.Value(initializationKey{}).(initialization)
	return initial.source, initial.before, ok
}

// InitializeProfile returns the applied (or dry-run) fields, nil on absence or
// lost eligibility. This is a new lookup after indexing, not a continuation of
// the discovery that created the account: capture its own version before I/O.
func InitializeProfile(ctx context.Context, client *http.Client, repo UserRepository, did, source string, dryRun bool) (*UpdateProfileInput, error) {
	var before AccountSnapshot
	initial := initialization{source: source}
	if store, ok := repo.(interface {
		AccountSnapshot(context.Context, string) (AccountSnapshot, error)
		ProfileProgress(context.Context, string) (ProfileProgress, error)
	}); ok {
		var err error
		before, err = store.AccountSnapshot(ctx, did)
		if err != nil {
			return nil, err
		}
		if !before.HasUser || before.Version == 0 {
			return nil, nil
		}
		initial.before, err = store.ProfileProgress(ctx, did)
		if err != nil {
			return nil, err
		}
	}
	input, err := FetchProfileRecord(ctx, client, source, did)
	if err != nil || input == nil {
		return nil, err
	}
	current, err := repo.GetByDID(ctx, did)
	if errors.Is(err, ErrUserNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if current.PDSURL != source || current.DisplayName != "" || current.Description != "" || current.AvatarCID != "" || current.BannerCID != "" {
		return nil, nil
	}
	if dryRun {
		return input, nil
	}
	ctx = context.WithValue(ctx, snapshotKey{}, before)
	ctx = context.WithValue(ctx, initializationKey{}, initial)
	if _, err := repo.UpdateProfile(ctx, did, *input); err != nil {
		if errors.Is(err, ErrIdentityChanged) || errors.Is(err, ErrLifetimeChanged) || errors.Is(err, ErrProfileAlreadyApplied) {
			return nil, nil
		}
		return nil, fmt.Errorf("store initial profile: %w", err)
	}
	return input, nil
}

var ErrProfileAlreadyApplied = errors.New("profile already applied")

// FetchProfileRecord fetches a user's social.coves.actor.profile/self record directly
// from their PDS via com.atproto.repo.getRecord and converts it to an UpdateProfileInput.
//
// This is the reconciliation path for profile events the firehose never delivered
// (a profile record is written once at rkey "self", so its create event fires exactly
// once — if it was missed, nothing ever replays it). Returns (nil, nil) when the user
// has no profile record or the record carries no profile fields — "nothing to apply"
// is a normal outcome, not an error.
func FetchProfileRecord(ctx context.Context, client *http.Client, pdsURL, did string) (*UpdateProfileInput, error) {
	parsed, err := getCurrentProfile(ctx, client, pdsURL, did)
	if err != nil || parsed == nil {
		return nil, err
	}
	input := parseProfileRecord(parsed.Value)
	if input.DisplayName == nil && input.Description == nil && input.AvatarCID == nil && input.BannerCID == nil {
		return nil, nil // record exists but carries nothing we index
	}
	return &input, nil
}

type currentProfile struct {
	URI   string         `json:"uri"`
	CID   string         `json:"cid"`
	Value map[string]any `json:"value"`
}

func getCurrentProfile(ctx context.Context, client *http.Client, pdsURL, did string) (*currentProfile, error) {
	if client == nil {
		return nil, fmt.Errorf("http client is required")
	}
	if strings.TrimSpace(pdsURL) == "" {
		return nil, fmt.Errorf("PDS URL is required")
	}
	if strings.TrimSpace(did) == "" {
		return nil, fmt.Errorf("DID is required")
	}

	endpoint := strings.TrimSuffix(pdsURL, "/") + "/xrpc/com.atproto.repo.getRecord?repo=" +
		url.QueryEscape(did) + "&collection=" + ProfileCollection + "&rkey=" + profileRecordRKey

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create getRecord request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch profile record from PDS: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to read getRecord response: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusOK:
		// fall through to parse below
	case pds.IsRecordNotFoundResponse(resp.StatusCode, body):
		// The PDS was reached and said the record is not there. Absence is a
		// normal outcome here, not an error.
		return nil, nil
	default:
		// SECURITY: cap the echoed body so a hostile PDS can't flood our logs,
		// and quote it so control chars / ANSI escapes can't corrupt log output.
		detail := string(body)
		if len(detail) > 256 {
			detail = detail[:256]
		}
		return nil, fmt.Errorf("PDS getRecord returned status %d: %s", resp.StatusCode, strconv.Quote(detail))
	}

	var parsed currentProfile
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("failed to parse getRecord response: %w", err)
	}
	if parsed.Value == nil {
		return nil, fmt.Errorf("getRecord response missing record value")
	}
	return &parsed, nil
}

// parseProfileRecord extracts indexable profile fields from a social.coves.actor.profile
// record value. Field extraction mirrors the Jetstream profile consumer
// (internal/atproto/jetstream/user_consumer.go handleProfileUpdate): only fields present
// in the record are set, and avatar/banner must be well-formed blob refs.
// SECURITY: the record comes from an untrusted PDS — displayName/description are
// truncated to the lexicon caps so an overlong value indexes (truncated)
// instead of failing the UPDATE forever on every re-index.
func parseProfileRecord(record map[string]interface{}) UpdateProfileInput {
	input := UpdateProfileInput{}

	if displayName, ok := record["displayName"].(string); ok {
		displayName = truncateGraphemes(displayName, maxDisplayNameGraphemes, maxDisplayNameBytes)
		input.DisplayName = &displayName
	}
	if description, ok := record["description"].(string); ok {
		description = truncateGraphemes(description, maxDescriptionGraphemes, maxDescriptionBytes)
		input.Description = &description
	}
	if avatar, ok := record["avatar"].(map[string]interface{}); ok {
		if cid, ok := extractProfileBlobCID(avatar); ok {
			input.AvatarCID = &cid
		}
	}
	if banner, ok := record["banner"].(map[string]interface{}); ok {
		if cid, ok := extractProfileBlobCID(banner); ok {
			input.BannerCID = &cid
		}
	}

	return input
}

// extractProfileBlobCID pulls the CID out of an atProto blob ref
// ({"$type":"blob","ref":{"$link":"<cid>"},...}). Returns false for anything
// that is not a well-formed blob ref or whose $link is not a plausible CID.
func extractProfileBlobCID(blob map[string]interface{}) (string, bool) {
	blobType, ok := blob["$type"].(string)
	if !ok || blobType != "blob" {
		return "", false
	}
	ref, ok := blob["ref"].(map[string]interface{})
	if !ok {
		return "", false
	}
	link, ok := ref["$link"].(string)
	if !ok || !isPlausibleCID(link) {
		return "", false
	}
	return link, true
}

// isPlausibleCID reports whether link looks like a CID: non-empty, bounded
// length, and restricted to the alphanumeric charset of base32/base58 CID
// encodings. This is a sanity gate on untrusted PDS output, not full CID
// validation — it keeps arbitrary strings out of the avatar/banner columns.
func isPlausibleCID(link string) bool {
	if link == "" || len(link) > maxBlobCIDLength {
		return false
	}
	for _, c := range link {
		isAlphanumeric := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphanumeric {
			return false
		}
	}
	return true
}

// truncateGraphemes returns the longest prefix of s holding at most
// maxGraphemes grapheme clusters and maxBytes bytes. It cuts only between
// clusters, so a flag or ZWJ sequence is never left half-rendered.
func truncateGraphemes(s string, maxGraphemes, maxBytes int) string {
	if len(s) <= maxBytes && uniseg.GraphemeClusterCount(s) <= maxGraphemes {
		return s
	}
	end, count := 0, 0
	state := -1
	rest := s
	for len(rest) > 0 && count < maxGraphemes {
		var cluster string
		cluster, rest, _, state = uniseg.StepString(rest, state)
		if end+len(cluster) > maxBytes {
			break
		}
		end += len(cluster)
		count++
	}
	return s[:end]
}
