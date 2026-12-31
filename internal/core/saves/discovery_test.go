package saves

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type slowCatalogue struct {
	recorded []string
}

type selectedGrant struct {
	slowCatalogue
	grant string
}

func (c *selectedGrant) SavesDiscoveryWork(context.Context) ([]GrantWork, error) {
	return []GrantWork{{OwnerDID: "owner", GrantSessionID: c.grant}}, nil
}

func TestDiscoveryReselectionHonorsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &selectedGrant{grant: "a"}
		var calls []string
		limited := errors.New("rate limited")
		d := Discovery{Catalogue: c, Lookup: func(_ context.Context, w GrantWork) (string, error) {
			calls = append(calls, w.GrantSessionID)
			return "", limited
		}}
		require.ErrorIs(t, d.Run(t.Context()), limited)
		<-time.After(10 * time.Second)
		c.grant = "b"
		require.ErrorIs(t, d.Run(t.Context()), limited)
		<-time.After(49 * time.Second)
		c.grant = "a"
		require.NoError(t, d.Run(t.Context()))
		require.Equal(t, []string{"a", "b"}, calls)
		<-time.After(time.Second)
		require.ErrorIs(t, d.Run(t.Context()), limited)
		require.Equal(t, []string{"a", "b", "a"}, calls)
	})
}

func (*slowCatalogue) SavesDiscoveryWork(context.Context) ([]GrantWork, error) {
	return []GrantWork{{OwnerDID: "a"}, {OwnerDID: "b"}, {OwnerDID: "c"}, {OwnerDID: "d"}, {OwnerDID: "e"}, {OwnerDID: "f"}, {OwnerDID: "g"}}, nil
}

func (c *slowCatalogue) RecordSavesSpace(ctx context.Context, _ GrantWork, space string) error {
	<-time.After(200 * time.Millisecond)
	if ctx.Err() == nil {
		c.recorded = append(c.recorded, space)
	}
	return ctx.Err()
}

func TestDiscoveryResumesWithFullAttemptAndPersistenceBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalogue := new(slowCatalogue)
		var calls []string
		failure := errors.New("unavailable")
		d := Discovery{Catalogue: catalogue, Lookup: func(ctx context.Context, w GrantWork) (string, error) {
			calls = append(calls, w.OwnerDID.String())
			<-time.After(9900 * time.Millisecond)
			if w.OwnerDID == "a" {
				return "", failure
			}
			return w.OwnerDID.String(), ctx.Err()
		}}
		run := func() error {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			return d.Run(ctx)
		}
		require.ErrorIs(t, run(), failure)
		require.Equal(t, []string{"a", "b", "c", "d", "e"}, calls)
		require.Equal(t, []string{"b", "c", "d", "e"}, catalogue.recorded)
		<-time.After(time.Minute)
		_ = run()
		require.Equal(t, []string{"f", "g"}, calls[5:7])
	})
}
