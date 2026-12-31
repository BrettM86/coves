package worker

import (
	"errors"
	"os"
	"strings"
)

// ReadBrokerSecret never exposes a secret or its file path in errors.
func ReadBrokerSecret(path string) (string, error) {
	raw, err := os.ReadFile(path)
	secret := strings.TrimSpace(string(raw))
	if err != nil || !ValidBrokerSecret(secret) {
		return "", errors.New("unreadable or invalid Spaces broker token")
	}
	return secret, nil
}

func ValidBrokerSecret(secret string) bool {
	for i := range len(secret) {
		if secret[i] <= ' ' || secret[i] > '~' {
			return false
		}
	}
	return secret != ""
}
