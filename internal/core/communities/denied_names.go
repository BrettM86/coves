package communities

import "strings"

// deniedCommunityNames is Coves' own list of community names refused for every
// creator, independent of the PDS reserved list (internal/core/users/
// reserved_handles.go): feed and moderation words, staff and account words,
// and infrastructure labels. It may grow, for example with labeler and feed
// names. It applies to community creation only; user sign-up does not use it.
var deniedCommunityNames = map[string]struct{}{
	"coves": {}, "mod": {}, "mods": {}, "moderator": {}, "moderators": {}, "moderation": {},
	"modlog": {}, "announcements": {}, "safety": {}, "trust": {}, "verified": {},
	"hot": {}, "new": {}, "top": {}, "all": {}, "popular": {}, "home": {}, "explore": {},
	"discover": {}, "trending": {}, "trends": {}, "rising": {}, "best": {}, "controversial": {},
	"random": {}, "subscribed": {}, "timeline": {}, "feed": {}, "feeds": {}, "search": {},
	"settings": {}, "suggested": {},
	"admin": {}, "admins": {}, "administrator": {}, "administrators": {}, "administration": {},
	"adm": {}, "sysadmin": {}, "sysadmins": {}, "root": {}, "staff": {}, "team": {}, "official": {},
	"owner": {}, "owners": {}, "founder": {}, "operator": {}, "system": {}, "support": {}, "help": {},
	"security": {}, "secure": {}, "abuse": {}, "legal": {}, "dmca": {}, "copyright": {},
	"privacy": {}, "policy": {}, "terms": {}, "tos": {},
	"account": {}, "accounts": {}, "login": {}, "logout": {}, "log-in": {}, "log-out": {},
	"signin": {}, "signout": {}, "sign-in": {}, "sign-up": {}, "signup": {}, "register": {},
	"registration": {}, "password": {}, "reset": {}, "forgot": {}, "auth": {}, "authentication": {},
	"oauth": {}, "invite": {}, "invites": {}, "invitation": {}, "invitations": {}, "confirm": {},
	"activate": {}, "billing": {}, "payment": {},
	"www": {}, "wwws": {}, "wwww": {}, "api": {}, "img": {}, "mail": {}, "email": {}, "e-mail": {},
	"webmail": {}, "smtp": {}, "imap": {}, "pop": {}, "pop3": {}, "mx": {}, "ns1": {}, "ns2": {},
	"ns3": {}, "ns4": {}, "ns5": {}, "ftp": {}, "ssh": {}, "ssl": {}, "cdn": {}, "static": {},
	"assets": {}, "status": {}, "pds": {}, "plc": {}, "did": {}, "xrpc": {}, "at": {}, "atp": {},
	"repo": {}, "handle": {}, "lexicon": {},
	"bsky": {}, "bluesky": {},
}

// isDeniedCommunityName reports whether name, in any letter case, is on
// deniedCommunityNames.
func isDeniedCommunityName(name string) bool {
	_, denied := deniedCommunityNames[strings.ToLower(name)]
	return denied
}
