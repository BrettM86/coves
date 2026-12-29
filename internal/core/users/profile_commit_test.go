package users

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLegacyProfileDecision(t *testing.T) {
	account := AccountSnapshot{HasUser: true}
	legacy := ProfileProgress{Populated: true}
	update := ProfileCommit{Revision: "20"}
	assert.True(t, legacy.Guarded())
	assert.Equal(t, ProfileDecision{Action: ProjectWithoutRevision, Confirm: true}, legacy.Decide(update, account))
	assert.Equal(t, ProfileDecision{Action: ClearProfile, Confirm: true}, legacy.Decide(ProfileCommit{Revision: "20", Delete: true}, account))
	assert.Equal(t, ProfileDecision{Action: RetainLiveProfile, Confirm: true}, legacy.Decide(ProfileCommit{Revision: "20", Delete: true, RecordPresent: true}, account))
	assert.Equal(t, ProfileDecision{Action: ProjectProfileText, Confirm: true}, legacy.Decide(ProfileCommit{Revision: "20", WriteEndpoint: "https://pds.test"}, account))
	assert.Equal(t, ProfileDecision{}, legacy.Decide(ProfileCommit{}, account))

	// Neither an empty account nor evidence of independent ordering is a legacy backfill.
	for _, progress := range []ProfileProgress{{}, {Source: "write"}, {Populated: true, Source: "write"}, {Populated: true, Revision: "10"}, {Populated: true, OriginRevision: "10"}} {
		assert.Equal(t, ProfileDecision{Action: CompleteProfile}, progress.Decide(update, account), "%+v", progress)
	}
	for _, progress := range []ProfileProgress{{Revision: "20", Deleted: true}, {Revision: "20", Completed: "20", Populated: true}} {
		assert.Equal(t, ProfileDecision{}, progress.Decide(update, account), "%+v", progress)
	}
}
