package saves

import (
	"errors"
	"maps"
)

var (
	ErrScopeRetry = errors.New("private scope temporarily unavailable")
	ErrInactive   = errors.New("private account inactive")
	ErrWaiting    = errors.New("private archive boundary pending")
)

// Ordinary recovery only needs Matched and the provider continuation. A fresh
// import also seals the first inventory and the verified second-pass records.
type InventoryProgress struct {
	Cursor     string
	Second     bool
	Matched    map[string]string
	Provider   string
	First      map[string]string
	Records    []Frame
	Finalizing bool // Both passes matched; Space and session checks still outstanding.
}

type Progress struct {
	Delayed                                                             bool
	Authorized, Backfilled, Applied, PreviouslyComplete, Failed, Hidden bool
	Rejected                                                            uint64
	IssuesCleared, Ambiguous                                            bool
	// Verification changes when recovery replaces the projection, even
	// if the states sampled on either side of a read are both ready.
	Verification int64
}

type SyncStatus struct {
	State, Reason      string
	Visible, Retryable bool
	Rejected           uint64
}

func (p Progress) Status() SyncStatus {
	switch {
	case !p.Authorized:
		return SyncStatus{State: "failed", Reason: "reconnect", Retryable: true}
	case p.Failed && p.PreviouslyComplete && !p.Hidden:
		return SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}
	case p.Failed:
		return SyncStatus{State: "failed", Reason: "sync_failed", Retryable: true}
	case p.Hidden:
		return SyncStatus{State: "syncing"}
	case p.Backfilled && p.Applied:
		if p.Delayed {
			return SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}
		}
		if p.Ambiguous {
			return SyncStatus{State: "delayed", Visible: true, Reason: "partial", Rejected: p.Rejected}
		}
		if p.Rejected != 0 && !p.IssuesCleared {
			return SyncStatus{State: "ready", Visible: true, Reason: "partial", Rejected: p.Rejected}
		}
		return SyncStatus{State: "ready", Visible: true}
	case p.PreviouslyComplete:
		return SyncStatus{State: "delayed", Visible: true, Reason: "lag", Retryable: true}
	default:
		return SyncStatus{State: "syncing"}
	}
}

type RecoveryEvidence struct {
	Captured, Through                                   uint64
	SourceComplete, SourceAuthorized, InventoryComplete bool
	Private, Provider                                   map[string]string
}

func (e RecoveryEvidence) Complete() bool {
	return e.SourceComplete && e.SourceAuthorized && e.InventoryComplete && e.Through >= e.Captured && e.Private != nil && e.Provider != nil && maps.Equal(e.Private, e.Provider)
}
