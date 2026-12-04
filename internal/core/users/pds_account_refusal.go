package users

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

// pdsErrorBody is the XRPC error envelope a PDS answers a refused call with.
type pdsErrorBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// maxLoggedPDSField bounds how much of a PDS error field reaches a log line.
const maxLoggedPDSField = 256

// classifyAccountRefusal maps a non-success createAccount answer to the domain
// error the caller can act on, or nil when the answer is not one of the PDS's
// known refusals. Only 4xx XRPC envelopes are matched; any 5xx is unknown
// whatever its message says. The messages are the ones @atproto/pds 0.5.44
// (ghcr.io/bluesky-social/pds:0.4.5044) sends from createAccount and its
// handle checks.
func classifyAccountRefusal(status int, body []byte, handle string) error {
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		return nil
	}
	var refusal pdsErrorBody
	if err := json.Unmarshal(body, &refusal); err != nil {
		return nil
	}
	message := strings.ToLower(refusal.Message)
	switch refusal.Error {
	case "InvalidHandle":
		return &InvalidHandleError{Handle: handle, Reason: "the PDS does not accept this handle"}
	case "HandleNotAvailable":
		// The PDS sends its reserved-name refusal under this name too.
		if strings.Contains(message, "reserved handle") {
			return &InvalidHandleError{Handle: handle, Reason: "this name is reserved"}
		}
		return &HandleNotAvailableError{Handle: handle}
	case "InvalidInviteCode":
		return &InvalidInviteCodeError{}
	case "InvalidRequest":
		switch {
		case strings.Contains(message, "handle already taken"):
			return &HandleNotAvailableError{Handle: handle}
		case strings.Contains(message, "email already taken"):
			return ErrAccountDetailsNotAccepted
		case strings.Contains(message, "this email address is not supported"):
			return &InvalidEmailError{}
		case strings.Contains(message, "password too long"):
			// The PDS caps passwords at NEW_PASSWORD_MAX_LENGTH; the AppView
			// checks only the minimum.
			return &WeakPasswordError{Reason: "the password is too long"}
		case strings.Contains(message, "reserved handle"),
			strings.Contains(message, "handle too short"),
			strings.Contains(message, "handle too long"),
			strings.Contains(message, "invalid characters in handle"):
			return &InvalidHandleError{Handle: handle, Reason: "the PDS does not accept this handle"}
		}
	}
	return nil
}

// accountRefusalError turns a non-success createAccount answer into the error
// returned to the caller. An unknown answer is logged for operators, with the
// caller's email and password removed from anything the PDS echoed, and is
// returned as an error that carries neither the body nor those secrets.
func accountRefusalError(status int, body []byte, handle, email, password string) error {
	if known := classifyAccountRefusal(status, body, handle); known != nil {
		return known
	}
	var refusal pdsErrorBody
	_ = json.Unmarshal(body, &refusal)
	errorName := truncateForLog(redactSecrets(refusal.Error, email, password))
	slog.Error("PDS createAccount failed with an unrecognised answer",
		slog.Int("pds_status", status),
		slog.String("pds_error", errorName),
		slog.String("pds_message", truncateForLog(redactSecrets(refusal.Message, email, password))),
	)
	return fmt.Errorf("PDS createAccount failed: status %d (%s)", status, errorName)
}

// redactSecrets replaces every case-insensitive occurrence of each non-empty
// secret in text.
func redactSecrets(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(secret)).ReplaceAllLiteralString(text, "[redacted]")
	}
	return text
}

func truncateForLog(text string) string {
	if len(text) > maxLoggedPDSField {
		return text[:maxLoggedPDSField] + "...[truncated]"
	}
	return text
}
