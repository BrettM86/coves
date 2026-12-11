//go:build integration

package communityrolefixture

import (
	"context"
	"fmt"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/communities"
	"Coves/tests/fixtures"
)

// ServerRecordLogin is communities.WithServerRecordLogin over an in-memory
// server repo that holds no records and accepts every write. CreateCommunity
// refuses to run without a server record login; tests that create a community
// for some other purpose use this one.
func ServerRecordLogin() communities.PDSClientOption {
	return communities.WithServerRecordLogin(func(context.Context) (communities.HostingRecordClient, error) {
		return emptyServerRepo{}, nil
	})
}

type emptyServerRepo struct{}

func (emptyServerRepo) GetRecord(_ context.Context, collection, rkey string) (*pds.RecordResponse, error) {
	return nil, fmt.Errorf("getRecord %s/%s: %w", collection, rkey, pds.ErrNotFound)
}

func (emptyServerRepo) PutRecord(_ context.Context, collection, rkey string, _ any, _ string) (string, string, error) {
	return "at://" + fixtures.InstanceDID() + "/" + collection + "/" + rkey, "bafyreifixturehostingcid", nil
}
