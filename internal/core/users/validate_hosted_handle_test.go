package users

import (
	"errors"
	"testing"
)

// TestValidateHostedHandle pins the rules for a handle created on this
// instance's PDS under its service domain.
//
// Replaced contract: the name was 3-18 characters; it is now 3-24, the derived
// PDS's everyday handle label cap.
func TestValidateHostedHandle(t *testing.T) {
	cases := []struct {
		name      string
		handle    string
		wantValid bool
	}{
		{name: "two-character name is too short", handle: "ab.coves.social", wantValid: false},
		{name: "three-character name is the minimum", handle: "abc.coves.social", wantValid: true},
		{name: "eighteen-character name is accepted", handle: "abcdefghijklmnopqr.coves.social", wantValid: true},
		{name: "nineteen-character name is accepted", handle: "abcdefghijklmnopqrs.coves.social", wantValid: true},
		{name: "twenty-four-character name is the maximum", handle: "abcdefghijklmnopqrstuvwx.coves.social", wantValid: true},
		{name: "twenty-five-character name is too long", handle: "abcdefghijklmnopqrstuvwxy.coves.social", wantValid: false},
		{name: "handle outside the service domain", handle: "alice.bsky.social", wantValid: false},
		{name: "dotted name in front of the domain", handle: "a.bcd.coves.social", wantValid: false},
		{name: "reserved name admin", handle: "admin.coves.social", wantValid: false},
		{name: "reserved name support", handle: "support.coves.social", wantValid: false},
		{name: "community prefix c-", handle: "c-news.coves.social", wantValid: false},
		{name: "uppercase is normalised", handle: "Alice.Coves.Social", wantValid: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHostedHandle(tc.handle, "coves.social")
			if tc.wantValid {
				if err != nil {
					t.Fatalf("ValidateHostedHandle(%q) = %v, want nil", tc.handle, err)
				}
				return
			}
			var invalid *InvalidHandleError
			if !errors.As(err, &invalid) {
				t.Fatalf("ValidateHostedHandle(%q) = %v, want *InvalidHandleError", tc.handle, err)
			}
		})
	}
}
