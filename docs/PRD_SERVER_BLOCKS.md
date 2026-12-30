# Instance-wide server bans

**Current scope · Coves backend and admin API**

An instance admin can stop repeat spam with one reversible rule covering existing and future accounts on a PDS or ActivityPub instance. Store the rule and moderation history in this AppView’s PostgreSQL database. Other Coves instances decide independently. No public repo record, bulk account bans or dependency on Spaces.

## What changes

Apply existing account-ban visibility on this instance, including hiding existing posts and comments from other signed-in readers and anonymous visitors. Refuse new posts, comments, votes and subscriptions through Coves and prevent incoming federated activity from having those effects, including counts and notifications. Preserve authorized admin access to reverse a ban even if the admin matches it. Participation restrictions still apply.

When a relevant ban exists and the required server identity has never been verified, defer participation until verification. This can happen when a comment arrives before the author’s profile. A verified native account needs no ActivityPub origin.

A remote server can still publish records and read public content. Coves cannot recall delivered notifications or change what other services display. Rules target people. A community hosted on the same server stays available to unaffected authors.

## How it works

Only instance admins can preview, create, list or lift these bans. Preview an exact hostname or use the reported author's verified bridge origin or native PDS. Show the host, instance-wide scope, distinct user count and separate counts for both matching paths. Warn when a PDS hosts a shared bridge. Require a ban reason and log both the ban and its reversal in the instance moderation log.

> **Ban peopleandplanet.id on this Coves instance?**
> This hides existing posts and comments and prevents current and future accounts on this PDS from participating here.

## Which accounts match?

- **atProto PDS** uses the hostname of the account’s current resolved PDS endpoint. A custom handle still matches. A handle ending in `peopleandplanet.id` alone proves nothing. Show the resolved host on the reported account so an admin can confirm the actual spam source.
- **ActivityPub instance** uses the [trusted bridge origin](BRIDGED_IDENTITY.md) of the author. Blocking `lemmy.ml` covers its users wherever they post. Users from other instances on Tidepool remain unaffected. Never infer origin from a display name or post URL.
- Match exact normalized hostnames, ignoring case and a trailing dot. Exclude subdomains and wildcards. Reevaluate membership on identity or origin updates. Keep the last verified match during temporary lookup failures.
- Removing a rule or moving off a banned server lifts only that restriction. Previously visible content can return unless another rule, individual ban or removal still applies. Never delete records or create individual bans in bulk.

## Acceptance checks

1. An admin bans a confirmed `peopleandplanet.id` PDS. Existing spam disappears, and a new account with a custom handle cannot participate, even through federation.
2. An admin bans the ActivityPub origin `lemmy.ml`. Other origins on the same bridge remain unaffected. Banning the bridge PDS itself covers all its users.
3. A matching admin can lift the ban. Other restrictions remain in force. Neither action changes another instance’s rules.

## Deferred

Personal server blocks remain one-way when revisited. Community server bans, Spaces integration and web and mobile controls are outside this backend loop.

## Implementation notes

- 01 Preview instance-wide server bans — `2f3d83c8`
- 02 Enforce instance-wide server bans — `4759693f`
- 03 Manage and audit instance-wide server bans — `18af0161`

Preview and enforcement use the same account identity evidence. Check the reported account’s resolved hostname before banning a PDS. A ban on a bridge PDS covers all its origins. Trusted bridge community identities remain exempt.

Migration 134 unifies active rules by instance authority and normalized hostname. Existing rules now cover both matching paths. When both rules existed, the PDS reason takes precedence and the private log retains both original decisions. Stop old writers before upgrading and roll forward after cutover. The public action view is unchanged. The admin lexicons remain unpublished.

The live checks passed on two local PDSes, including an account move, federated activity and reversal by an affected admin. At `18af0161`, `make ci` passed all 22,541 tests with zero failures or skips.

### Remaining limitations and review suggestions

A stale migrated origin can miss a ban until a new profile event or [Tidepool repair](BRIDGED_IDENTITY.md#historical-tidepool-drift). A missing legacy completion revision alone does not freeze participation because valid profiles can also lack it.

Deferred improvements include reporting retryable identity failures more clearly and adding diagnostics that omit identifiers. Additional test suggestions cover route registration and `InvalidSubject` mapping. Documentation could clarify excluded reply counts.
