package classification_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"Coves/internal/core/classification"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// imageOnlyTestPolicy is the default policy's seven questions in the default
// order, sexual_minors requiring an image, with imageOnly set on the
// questions named by imageOnlyKeys.
func imageOnlyTestPolicy(imageOnlyKeys ...string) classification.Policy {
	imageOnly := map[string]bool{}
	for _, key := range imageOnlyKeys {
		imageOnly[key] = true
	}
	policy := classification.Policy{Version: "test-image-only-1"}
	for _, key := range []string{
		"sexual_explicit",
		"sexual_suggestive",
		"sexual_minors",
		"graphic_violence",
		"hate_harassment",
		"fraud_scam",
		"commercial_spam",
	} {
		policy.Questions = append(policy.Questions, classification.Question{
			Key:           key,
			Type:          "noul",
			Instructions:  "Test wording for " + key + ".",
			RequiresImage: key == "sexual_minors",
			ImageOnly:     imageOnly[key],
		})
	}
	return policy
}

// sexualImageOnlyPolicy marks the three sexual questions image-only.
func sexualImageOnlyPolicy() classification.Policy {
	return imageOnlyTestPolicy("sexual_explicit", "sexual_suggestive", "sexual_minors")
}

// imageOnlyKeys are the image-only questions of sexualImageOnlyPolicy, in
// policy order.
var imageOnlyKeys = []string{"sexual_explicit", "sexual_suggestive", "sexual_minors"}

// nonImageOnlyKeys are the questions of sexualImageOnlyPolicy that are
// neither image-only nor require an image, in policy order.
var nonImageOnlyKeys = []string{"graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"}

// askedRequest is one Classify call: its text, its images by their bytes and
// the question keys it was asked.
type askedRequest struct {
	text      string
	images    []string
	questions []string
}

// askedRequests returns every call classifier received, in order.
func askedRequests(classifier *recordingClassifier) []askedRequest {
	classifier.mu.Lock()
	defer classifier.mu.Unlock()
	asked := make([]askedRequest, 0, len(classifier.requests))
	for index, request := range classifier.requests {
		asked = append(asked, askedRequest{text: request.text, images: request.images, questions: classifier.questions[index]})
	}
	return asked
}

// storedBatches returns every batch the worker stored, a skipped-only batch's
// absent probabilities read as an empty map.
func storedBatches(repo *deadlineRepository) []classification.BatchProgress {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	var batches []classification.BatchProgress
	for _, batch := range repo.batchHistory {
		if batch.Probabilities == nil {
			batch.Probabilities = map[string]float64{}
		}
		batches = append(batches, batch)
	}
	return batches
}

// imageOnlyAnswer answers every asked question: a request without images
// with 0.5; a request with images from the per-image-count table below, and
// 0.25 for a question the table does not list.
func imageOnlyAnswer(content classification.Content, questions []classification.Question) map[string]float64 {
	imageScores := map[int]map[string]float64{
		4: {"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1},
		1: {"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3},
	}
	probabilities := make(map[string]float64, len(questions))
	for _, question := range questions {
		switch score, listed := imageScores[len(content.Images)][question.Key]; {
		case len(content.Images) == 0:
			probabilities[question.Key] = 0.5
		case listed:
			probabilities[question.Key] = score
		default:
			probabilities[question.Key] = 0.25
		}
	}
	return probabilities
}

// unreachable returns a fetch failure for each CID.
func unreachable(cids ...string) map[string]error {
	failures := map[string]error{}
	for _, cid := range cids {
		failures[cid] = errors.New("connection refused")
	}
	return failures
}

// With an image-only question in the policy, a post's images go out without
// its text and are asked only the image-only questions, and one more text
// request carries the text and the remaining questions. An image batch whose
// images all fail sends nothing, and when no image batch sent an image the
// text request also asks the image-only questions that need no image (B4,
// B5, B6, B6b, B9).
func TestWorkerRunOnce_ImageOnlyPolicySplitsImagesFromText(t *testing.T) {
	for _, test := range []struct {
		name         string
		policy       classification.Policy
		images       []string
		failures     map[string]error
		wantRequests []askedRequest
		wantModels   []string
		wantBatches  []classification.BatchProgress
		wantResult   classification.Result
	}{
		{
			name:     "five images, all fetched",
			policy:   sexualImageOnlyPolicy(),
			images:   nineImageCIDs[0:5],
			failures: nil,
			wantRequests: []askedRequest{
				{text: "", images: nineImageCIDs[0:4], questions: imageOnlyKeys},
				{text: "", images: nineImageCIDs[4:5], questions: imageOnlyKeys},
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels: []string{"image-model", "image-model", "text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 0, ModelID: "image-model", Probabilities: map[string]float64{"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1}, ImagesSent: 4, InputTokens: 10},
				{Index: 1, ModelID: "image-model", Probabilities: map[string]float64{"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3}, ImagesSent: 1, InputTokens: 10},
				{Index: 2, ModelID: "text-model", Probabilities: map[string]float64{"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5}, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent: 5,
			},
		},
		{
			name:     "two images, both fail",
			policy:   sexualImageOnlyPolicy(),
			images:   nineImageCIDs[0:2],
			failures: unreachable(nineImageCIDs[0:2]...),
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: []string{"sexual_explicit", "sexual_suggestive", "graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"}},
			},
			wantModels: []string{"text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 0, Probabilities: map[string]float64{}, ImagesSkipped: 2},
				{Index: 1, ModelID: "text-model", Probabilities: map[string]float64{
					"sexual_explicit": 0.5, "sexual_suggestive": 0.5,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				}, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "text-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.5, "sexual_suggestive": 0.5,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSkipped: 2,
			},
		},
		{
			name:     "five images, the first batch's four fail",
			policy:   sexualImageOnlyPolicy(),
			images:   nineImageCIDs[0:5],
			failures: unreachable(nineImageCIDs[0:4]...),
			wantRequests: []askedRequest{
				{text: "", images: nineImageCIDs[4:5], questions: imageOnlyKeys},
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels: []string{"image-model", "text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 0, Probabilities: map[string]float64{}, ImagesSkipped: 4},
				{Index: 1, ModelID: "image-model", Probabilities: map[string]float64{"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3}, ImagesSent: 1, InputTokens: 10},
				{Index: 2, ModelID: "text-model", Probabilities: map[string]float64{"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5}, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent:    1,
				ImagesSkipped: 4,
			},
		},
		{
			name:     "five images, the second batch's one fails",
			policy:   sexualImageOnlyPolicy(),
			images:   nineImageCIDs[0:5],
			failures: unreachable(nineImageCIDs[4]),
			wantRequests: []askedRequest{
				{text: "", images: nineImageCIDs[0:4], questions: imageOnlyKeys},
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels: []string{"image-model", "text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 0, ModelID: "image-model", Probabilities: map[string]float64{"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1}, ImagesSent: 4, InputTokens: 10},
				{Index: 1, Probabilities: map[string]float64{}, ImagesSkipped: 1},
				{Index: 2, ModelID: "text-model", Probabilities: map[string]float64{"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5}, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent:    4,
				ImagesSkipped: 1,
			},
		},
		{
			name: "every question image-only, one image",
			policy: imageOnlyTestPolicy("sexual_explicit", "sexual_suggestive", "sexual_minors",
				"graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"),
			images:   nineImageCIDs[0:1],
			failures: nil,
			wantRequests: []askedRequest{
				{text: "", images: nineImageCIDs[0:1], questions: []string{
					"sexual_explicit", "sexual_suggestive", "sexual_minors",
					"graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam",
				}},
			},
			wantModels: []string{"image-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 0, ModelID: "image-model", Probabilities: map[string]float64{
					"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.25, "hate_harassment": 0.25, "fraud_scam": 0.25, "commercial_spam": 0.25,
				}, ImagesSent: 1, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.25, "hate_harassment": 0.25, "fraud_scam": 0.25, "commercial_spam": 0.25,
				},
				ImagesSent: 1,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &deadlineRepository{job: imagePostJob(60), postImages: imageRefs(test.images...)}
			classifier := &recordingClassifier{answer: imageOnlyAnswer}
			worker := newPolicyWorker(repo, classifier, time.Now, test.policy, func(*classification.WorkerConfig) {},
				classification.WithImageFetcher(failingImageFetcher{failures: test.failures}))

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, test.wantRequests, askedRequests(classifier))
			assert.Equal(t, test.wantModels, repo.reservedModels, "the model reserved for each request")
			assert.Equal(t, test.wantBatches, storedBatches(repo))
			require.Len(t, repo.results, 1)
			assert.Equal(t, test.wantResult, repo.results[0])
		})
	}
}

// splitTestCommentText and splitTestCommunityText are the classified text
// of splitTestCommentRepository's comment and splitTestCommunityRepository's
// community.
const (
	splitTestCommentText   = "Community: tidepools\n\nPost title: Harbor seals\n\nSaw two otters at the marina."
	splitTestCommunityText = "tidepools\n\nTide Pools\n\nRock pool photos."
)

// splitTestPostRepository returns a builder of a repository holding post job
// 70, titled "Harbor seals", with the given image refs.
func splitTestPostRepository(images ...string) func() *deadlineRepository {
	return func() *deadlineRepository {
		return &deadlineRepository{job: imagePostJob(70), postImages: imageRefs(images...)}
	}
}

// splitTestCommentRepository returns a builder of a repository holding
// comment job 71 with the given image refs.
func splitTestCommentRepository(images ...string) func() *deadlineRepository {
	return func() *deadlineRepository {
		return &deadlineRepository{
			job: classification.ClaimedJob{
				ID: 71, SubjectURI: "at://did:plc:commenter/social.coves.community.comment/71",
				SubjectKind: classification.SubjectKindComment, RecordCID: "bafycmt71",
			},
			commentSubject: classification.CommentSubject{
				Visibility:    classification.VisibilityVisible,
				CID:           "bafycmt71",
				CommunityDID:  "did:plc:tidepools",
				CommunityName: "tidepools",
				RootPostTitle: "Harbor seals",
				Body:          "Saw two otters at the marina.",
				ImageRefs:     imageRefs(images...),
			},
		}
	}
}

// splitTestCommunityRepository returns a builder of a repository holding
// community job 72 with the given image refs.
func splitTestCommunityRepository(images ...string) func() *deadlineRepository {
	return func() *deadlineRepository {
		return &deadlineRepository{
			job: classification.ClaimedJob{
				ID: 72, SubjectURI: "at://did:plc:tidepools/social.coves.community.profile/self",
				SubjectKind: classification.SubjectKindCommunity, RecordCID: "bafycom72",
			},
			communitySubject: classification.CommunitySubject{
				Visibility: classification.VisibilityVisible,
				CID:        "bafycom72",
				Fields:     classification.CommunityFields{Name: "tidepools", DisplayName: "Tide Pools", Description: "Rock pool photos."},
				ImageRefs:  imageRefs(images...),
			},
		}
	}
}

// A policy with no image-only question classifies every subject exactly as
// before, and an image-only policy changes nothing but posts with images and
// an image fetcher: a post whose images cannot be sent, a text-only post, and
// comments and communities with or without images keep today's requests
// (B3, B7, B7b).
func TestWorkerRunOnce_ImageOnlyPolicyOutsideSplitModeIsUnchanged(t *testing.T) {
	defaultPolicy, err := classification.LoadPolicy("")
	require.NoError(t, err)
	const commentText = splitTestCommentText
	const communityText = splitTestCommunityText
	postRepo := splitTestPostRepository
	commentRepo := splitTestCommentRepository
	communityRepo := splitTestCommunityRepository
	withFetcher := []classification.WorkerOption{classification.WithImageFetcher(cidImageFetcher{})}
	textOnlyKeys := []string{"sexual_explicit", "sexual_suggestive", "graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"}
	allKeys := []string{"sexual_explicit", "sexual_suggestive", "sexual_minors", "graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"}

	for _, test := range []struct {
		name         string
		policy       classification.Policy
		repo         func() *deadlineRepository
		options      []classification.WorkerOption
		wantRequests []askedRequest
		wantModels   []string
	}{
		{
			name:    "default policy: five-image post",
			policy:  defaultPolicy,
			repo:    postRepo(nineImageCIDs[0:5]...),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: nineImageCIDs[0:4], questions: allKeys},
				{text: "Harbor seals", images: nineImageCIDs[4:5], questions: allKeys},
			},
			wantModels: []string{"image-model", "image-model"},
		},
		{
			name:   "default policy: post whose images all fail",
			policy: defaultPolicy,
			repo:   postRepo(nineImageCIDs[0:2]...),
			options: []classification.WorkerOption{classification.WithImageFetcher(
				failingImageFetcher{failures: unreachable(nineImageCIDs[0:2]...)})},
			wantRequests: []askedRequest{{text: "Harbor seals", images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "default policy: text-only post",
			policy:       defaultPolicy,
			repo:         postRepo(),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: "Harbor seals", images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "default policy: image post without an image fetcher",
			policy:       defaultPolicy,
			repo:         postRepo(nineImageCIDs[0:5]...),
			options:      nil,
			wantRequests: []askedRequest{{text: "Harbor seals", images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "image-only policy: image post without an image fetcher",
			policy:       sexualImageOnlyPolicy(),
			repo:         postRepo(nineImageCIDs[0:5]...),
			options:      nil,
			wantRequests: []askedRequest{{text: "Harbor seals", images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "image-only policy: text-only post",
			policy:       sexualImageOnlyPolicy(),
			repo:         postRepo(),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: "Harbor seals", images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "image-only policy: comment without images",
			policy:       sexualImageOnlyPolicy(),
			repo:         commentRepo(),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: commentText, images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "image-only policy: community without images",
			policy:       sexualImageOnlyPolicy(),
			repo:         communityRepo(),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: communityText, images: []string{}, questions: textOnlyKeys}},
			wantModels:   []string{"text-model"},
		},
		{
			name:         "image-only policy: comment with an image",
			policy:       sexualImageOnlyPolicy(),
			repo:         commentRepo(nineImageCIDs[0]),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: commentText, images: nineImageCIDs[0:1], questions: allKeys}},
			wantModels:   []string{"image-model"},
		},
		{
			name:         "image-only policy: community with an avatar",
			policy:       sexualImageOnlyPolicy(),
			repo:         communityRepo(nineImageCIDs[0]),
			options:      withFetcher,
			wantRequests: []askedRequest{{text: communityText, images: nineImageCIDs[0:1], questions: allKeys}},
			wantModels:   []string{"image-model"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := test.repo()
			classifier := &recordingClassifier{answer: imageOnlyAnswer}
			worker := newPolicyWorker(repo, classifier, time.Now, test.policy, func(*classification.WorkerConfig) {}, test.options...)

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, test.wantRequests, askedRequests(classifier))
			assert.Equal(t, test.wantModels, repo.reservedModels, "the model reserved for each request")
			assert.Len(t, repo.results, 1)
		})
	}
}

// A run resuming a split job sends only what its stored batches leave
// unanswered: finished image batches are not sent again, the text batch asks
// the image-only questions that need no image only when no stored image batch
// sent an image, and a job whose text batch is stored too sends nothing and
// stores its result from the stored batches (B8).
func TestWorkerRunOnce_ImageOnlyPolicyResumesAtTheTextBatch(t *testing.T) {
	firstImageBatch := classification.BatchProgress{
		Index: 0, ModelID: "image-model", ImagesSent: 4, InputTokens: 10,
		Probabilities: map[string]float64{"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1},
	}
	secondImageBatch := classification.BatchProgress{
		Index: 1, ModelID: "image-model", ImagesSent: 1, InputTokens: 10,
		Probabilities: map[string]float64{"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3},
	}
	textBatch := classification.BatchProgress{
		Index: 2, ModelID: "text-model", InputTokens: 10,
		Probabilities: map[string]float64{"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5},
	}
	for _, test := range []struct {
		name         string
		images       []string
		stored       []classification.BatchProgress
		wantRequests []askedRequest
		wantModels   []string
		wantBatches  []classification.BatchProgress
		wantResult   classification.Result
		// withoutFetcher runs the resuming worker with no image fetcher.
		withoutFetcher bool
	}{
		{
			name:   "both image batches sent images",
			images: nineImageCIDs[0:5],
			stored: []classification.BatchProgress{firstImageBatch, secondImageBatch},
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels:  []string{"text-model"},
			wantBatches: []classification.BatchProgress{textBatch},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent: 5,
			},
		},
		{
			name:   "the only image batch was skipped-only",
			images: nineImageCIDs[0:2],
			stored: []classification.BatchProgress{{Index: 0, Probabilities: map[string]float64{}, ImagesSkipped: 2}},
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: []string{"sexual_explicit", "sexual_suggestive", "graphic_violence", "hate_harassment", "fraud_scam", "commercial_spam"}},
			},
			wantModels: []string{"text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 1, ModelID: "text-model", Probabilities: map[string]float64{
					"sexual_explicit": 0.5, "sexual_suggestive": 0.5,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				}, InputTokens: 10},
			},
			wantResult: classification.Result{
				ModelID: "text-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.5, "sexual_suggestive": 0.5,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSkipped: 2,
			},
		},
		{
			name:   "first image batch sent images, second was skipped-only",
			images: nineImageCIDs[0:5],
			stored: []classification.BatchProgress{firstImageBatch, {Index: 1, Probabilities: map[string]float64{}, ImagesSkipped: 1}},
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels:  []string{"text-model"},
			wantBatches: []classification.BatchProgress{textBatch},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent:    4,
				ImagesSkipped: 1,
			},
		},
		{
			name:           "first image batch sent images, resumed without an image fetcher",
			images:         nineImageCIDs[0:5],
			stored:         []classification.BatchProgress{firstImageBatch},
			withoutFetcher: true,
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels: []string{"text-model"},
			wantBatches: []classification.BatchProgress{
				{Index: 1, Probabilities: map[string]float64{}, ImagesSkipped: 1},
				textBatch,
			},
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.2, "sexual_minors": 0.1,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent:    4,
				ImagesSkipped: 1,
			},
		},
		{
			name:         "every batch stored, the result write interrupted",
			images:       nineImageCIDs[0:5],
			stored:       []classification.BatchProgress{firstImageBatch, secondImageBatch, textBatch},
			wantRequests: []askedRequest{},
			wantModels:   nil,
			wantBatches:  nil,
			wantResult: classification.Result{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.4, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent: 5,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &deadlineRepository{
				job:        imagePostJob(80),
				postImages: imageRefs(test.images...),
				batches:    append([]classification.BatchProgress(nil), test.stored...),
			}
			classifier := &recordingClassifier{answer: imageOnlyAnswer}
			options := []classification.WorkerOption{classification.WithImageFetcher(cidImageFetcher{})}
			if test.withoutFetcher {
				options = nil
			}
			worker := newPolicyWorker(repo, classifier, time.Now, sexualImageOnlyPolicy(), func(*classification.WorkerConfig) {}, options...)

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, test.wantRequests, askedRequests(classifier))
			assert.Equal(t, test.wantModels, repo.reservedModels, "the model reserved for each request")
			assert.Equal(t, test.wantBatches, storedBatches(repo), "the batches this run stored")
			require.Len(t, repo.results, 1)
			assert.Equal(t, test.wantResult, repo.results[0])
		})
	}
}

// A split post's text batch checks the subject again before its request:
// a post hidden, removed or edited while the last image request was in
// flight sends no text request and settles the job as the other subject
// checks do, and a post whose title changed at the same CID sends its text
// request with the new text.
func TestWorkerRunOnce_ImageOnlyPolicyRechecksTheSubjectBeforeTheTextBatch(t *testing.T) {
	imageRequest := askedRequest{text: "", images: nineImageCIDs[0:1], questions: imageOnlyKeys}
	for _, test := range []struct {
		name         string
		change       func(repo *deadlineRepository)
		wantRequests []askedRequest
		wantModels   []string
		wantClosed   []string
		wantResults  []classification.Result
	}{
		{
			name:         "post hidden",
			change:       func(repo *deadlineRepository) { repo.postVisibility = classification.VisibilityHidden },
			wantRequests: []askedRequest{imageRequest},
			wantModels:   []string{"image-model"},
			wantClosed:   []string{classification.CloseReasonNotVisible},
			wantResults:  nil,
		},
		{
			name:         "post missing",
			change:       func(repo *deadlineRepository) { repo.postVisibility = classification.VisibilityMissing },
			wantRequests: []askedRequest{imageRequest},
			wantModels:   []string{"image-model"},
			wantClosed:   []string{classification.CloseReasonNotVisible},
			wantResults:  nil,
		},
		{
			name:         "post edited to a new CID",
			change:       func(repo *deadlineRepository) { repo.postCID = "bafyedited91" },
			wantRequests: []askedRequest{imageRequest},
			wantModels:   []string{"image-model"},
			wantClosed:   []string{classification.CloseReasonSuperseded},
			wantResults:  nil,
		},
		{
			name:   "post title changed at the same CID",
			change: func(repo *deadlineRepository) { repo.postTitle = "Grey seals" },
			wantRequests: []askedRequest{
				imageRequest,
				{text: "Grey seals", images: []string{}, questions: nonImageOnlyKeys},
			},
			wantModels: []string{"image-model", "text-model"},
			wantClosed: nil,
			wantResults: []classification.Result{{
				ModelID: "image-model",
				Probabilities: map[string]float64{
					"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3,
					"graphic_violence": 0.5, "hate_harassment": 0.5, "fraud_scam": 0.5, "commercial_spam": 0.5,
				},
				ImagesSent: 1,
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &deadlineRepository{job: imagePostJob(91), postImages: imageRefs(nineImageCIDs[0])}
			classifier := &recordingClassifier{answer: imageOnlyAnswer, onCall: func(call int) {
				if call == 1 {
					// The post changes while the image request is in flight.
					repo.mu.Lock()
					defer repo.mu.Unlock()
					test.change(repo)
				}
			}}
			worker := newPolicyWorker(repo, classifier, time.Now, sexualImageOnlyPolicy(), func(*classification.WorkerConfig) {},
				classification.WithImageFetcher(cidImageFetcher{}))

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, test.wantRequests, askedRequests(classifier))
			assert.Equal(t, test.wantModels, repo.reservedModels, "the model reserved for each request")
			assert.Equal(t, test.wantClosed, repo.closeReasons, "how the job was closed")
			assert.Equal(t, test.wantResults, repo.results)
		})
	}
}

// A split post whose run ends while its last image request is in flight
// keeps that batch's answer and gives the claim back, so the text batch can
// be resumed at once: no text request is sent and the run reports no failure.
func TestWorkerRunOnce_ImageOnlyPolicyRunEndedDuringLastImageRequestReleasesTheClaim(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := &deadlineRepository{job: imagePostJob(92), postImages: imageRefs(nineImageCIDs[0])}
	classifier := &recordingClassifier{answer: imageOnlyAnswer, onCall: func(call int) {
		if call == 1 {
			// The run ends while the image request is in flight.
			cancel()
		}
	}}
	worker := newPolicyWorker(repo, classifier, time.Now, sexualImageOnlyPolicy(), func(*classification.WorkerConfig) {},
		classification.WithImageFetcher(cidImageFetcher{}))

	assert.NoError(t, worker.RunOnce(ctx), "the run reports no failure for the job")

	assert.Equal(t, []askedRequest{{text: "", images: nineImageCIDs[0:1], questions: imageOnlyKeys}}, askedRequests(classifier))
	assert.Equal(t, []classification.BatchProgress{
		{Index: 0, ModelID: "image-model", Probabilities: map[string]float64{"sexual_explicit": 0.1, "sexual_suggestive": 0.6, "sexual_minors": 0.3}, ImagesSent: 1, InputTokens: 10},
	}, storedBatches(repo))
	assert.Equal(t, []int64{92}, repo.released, "the claim was given back")
	assert.Empty(t, repo.results)
}

// The automatic label decision reads the image-only scores: a classifier
// that scores sexual_explicit high whenever it is shown the post's text, and
// low when shown the image alone, leaves the post unlabelled and its stored
// sexual_explicit at the image score (B10).
func TestWorkerRunOnce_AutoLabelUsesImageOnlyScores(t *testing.T) {
	repo := &deadlineRepository{job: imagePostJob(90), postImages: imageRefs(nineImageCIDs[0])}
	classifier := &recordingClassifier{answer: func(content classification.Content, questions []classification.Question) map[string]float64 {
		score := 0.1
		if content.Text != "" {
			score = 0.9
		}
		probabilities := make(map[string]float64, len(questions))
		for _, question := range questions {
			probabilities[question.Key] = score
		}
		return probabilities
	}}
	labeler := &fakeAutoLabeler{outcome: classification.AutoLabelApplied}
	worker := newPolicyWorker(repo, classifier, time.Now, sexualImageOnlyPolicy(), func(cfg *classification.WorkerConfig) {
		cfg.AutoLabelEnabled = true
	}, classification.WithImageFetcher(cidImageFetcher{}), classification.WithAutoLabeler(labeler, &classification.AutoLabelFailureCounter{}))

	require.NoError(t, worker.RunOnce(context.Background()))

	assert.Empty(t, labeler.received(), "the post was labelled from a score its text earned")
	require.Len(t, repo.results, 1)
	assert.Equal(t, 0.1, repo.results[0].Probabilities["sexual_explicit"], "sexual_explicit is the image-only score")
	assert.Equal(t, 1, repo.results[0].ImagesSent)
}

// textScopeTestPolicy has one question of each kind: image-only,
// image-only and requiring an image, unscoped, scoped to image posts, and
// scoped to posts and comments.
func textScopeTestPolicy() classification.Policy {
	question := func(key string) classification.Question {
		return classification.Question{
			Key:          key,
			Type:         "noul",
			Instructions: "Give the probability that the text matches test question " + key + ".",
		}
	}
	image := question("q_image")
	image.ImageOnly = true
	imageRequired := question("q_image_required")
	imageRequired.ImageOnly = true
	imageRequired.RequiresImage = true
	scopedImagePosts := question("q_scoped_image_posts")
	scopedImagePosts.TextScope = classification.TextScopeImagePosts
	scopedAll := question("q_scoped_all")
	scopedAll.TextScope = classification.TextScopePostsAndComments
	return classification.Policy{
		Version:   "test-text-scope-1",
		Questions: []classification.Question{image, imageRequired, question("q_plain"), scopedImagePosts, scopedAll},
	}
}

// A question scoped to image posts is asked only by a split post's text
// request, also when every image failed or no image fetcher is configured;
// one scoped to posts and comments is asked there and by every text-only
// post and comment request too. Neither is asked by a split post's image
// request or of a community (textScope B2).
func TestWorkerRunOnce_TextScopedQuestions(t *testing.T) {
	withFetcher := []classification.WorkerOption{classification.WithImageFetcher(cidImageFetcher{})}
	for _, test := range []struct {
		name         string
		repo         func() *deadlineRepository
		options      []classification.WorkerOption
		wantRequests []askedRequest
		wantModels   []string
		// wantBatchIndexes are the indexes of the batches the run stored.
		wantBatchIndexes []int
	}{
		{
			name:    "post with one fetched image",
			repo:    splitTestPostRepository(nineImageCIDs[0]),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: "", images: nineImageCIDs[0:1], questions: []string{"q_image", "q_image_required"}},
				{text: "Harbor seals", images: []string{}, questions: []string{"q_plain", "q_scoped_image_posts", "q_scoped_all"}},
			},
			wantModels:       []string{"image-model", "text-model"},
			wantBatchIndexes: []int{0, 1},
		},
		{
			name: "post whose images all fail",
			repo: splitTestPostRepository(nineImageCIDs[0]),
			options: []classification.WorkerOption{classification.WithImageFetcher(
				failingImageFetcher{failures: unreachable(nineImageCIDs[0])})},
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: []string{"q_image", "q_plain", "q_scoped_image_posts", "q_scoped_all"}},
			},
			wantModels:       []string{"text-model"},
			wantBatchIndexes: []int{0, 1},
		},
		{
			name:    "text-only post",
			repo:    splitTestPostRepository(),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: []string{"q_image", "q_plain", "q_scoped_all"}},
			},
			wantModels:       []string{"text-model"},
			wantBatchIndexes: []int{0},
		},
		{
			name:    "comment without images",
			repo:    splitTestCommentRepository(),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: splitTestCommentText, images: []string{}, questions: []string{"q_image", "q_plain", "q_scoped_all"}},
			},
			wantModels:       []string{"text-model"},
			wantBatchIndexes: []int{0},
		},
		{
			name:    "community without images",
			repo:    splitTestCommunityRepository(),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: splitTestCommunityText, images: []string{}, questions: []string{"q_image", "q_plain"}},
			},
			wantModels:       []string{"text-model"},
			wantBatchIndexes: []int{0},
		},
		{
			name:    "comment with one fetched image",
			repo:    splitTestCommentRepository(nineImageCIDs[0]),
			options: withFetcher,
			wantRequests: []askedRequest{
				{text: splitTestCommentText, images: nineImageCIDs[0:1], questions: []string{"q_image", "q_image_required", "q_plain", "q_scoped_all"}},
			},
			wantModels:       []string{"image-model"},
			wantBatchIndexes: []int{0},
		},
		{
			name:    "post with five images and no image fetcher",
			repo:    splitTestPostRepository(nineImageCIDs[0:5]...),
			options: nil,
			wantRequests: []askedRequest{
				{text: "Harbor seals", images: []string{}, questions: []string{"q_image", "q_plain", "q_scoped_image_posts", "q_scoped_all"}},
			},
			wantModels:       []string{"text-model"},
			wantBatchIndexes: []int{0, 1, 2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := test.repo()
			classifier := &recordingClassifier{answer: imageOnlyAnswer}
			worker := newPolicyWorker(repo, classifier, time.Now, textScopeTestPolicy(), func(*classification.WorkerConfig) {}, test.options...)

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, test.wantRequests, askedRequests(classifier))
			assert.Equal(t, test.wantModels, repo.reservedModels, "the model reserved for each request")
			indexes := []int{}
			for _, batch := range storedBatches(repo) {
				indexes = append(indexes, batch.Index)
			}
			assert.Equal(t, test.wantBatchIndexes, indexes, "the indexes of the stored batches")
			assert.Len(t, repo.results, 1)
		})
	}
}

// A policy whose only questions are image-only and requiring an image, and
// scoped to image posts, leaves nothing to ask a text-only post or a comment
// without images: the worker sends no request and reserves none against the
// daily cap, and stores the job's result with no scores.
func TestWorkerRunOnce_NothingToAskSendsNoRequest(t *testing.T) {
	policy, err := classification.LoadPolicy(writePolicyFile(t, `{
  "version": "test-nothing-to-ask-1",
  "questions": [
    {"key": "q_image_required", "type": "noul", "instructions": "Give the probability that the text matches test question q_image_required.", "imageOnly": true, "requiresImage": true},
    {"key": "q_scoped_image_posts", "type": "noul", "instructions": "Give the probability that the text matches test question q_scoped_image_posts.", "textScope": "imagePosts"}
  ]
}`))
	require.NoError(t, err)

	for _, test := range []struct {
		name string
		repo func() *deadlineRepository
	}{
		{name: "text-only post", repo: splitTestPostRepository()},
		{name: "comment without images", repo: splitTestCommentRepository()},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := test.repo()
			classifier := &recordingClassifier{answer: imageOnlyAnswer}
			worker := newPolicyWorker(repo, classifier, time.Now, policy, func(*classification.WorkerConfig) {},
				classification.WithImageFetcher(cidImageFetcher{}))

			require.NoError(t, worker.RunOnce(context.Background()))

			assert.Equal(t, []askedRequest{}, askedRequests(classifier), "the requests the classifier received")
			assert.Empty(t, repo.reservedModels, "the requests reserved against the daily cap")
			assert.Empty(t, repo.failures, "the failures recorded for the job")
			require.Len(t, repo.results, 1, "the stored results")
			assert.Empty(t, repo.results[0].Probabilities, "the stored result's scores")
		})
	}
}
