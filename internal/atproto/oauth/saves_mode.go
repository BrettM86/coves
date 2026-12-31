package oauth

import (
	"io"
	"os"
	"strings"
)

type savesMode string

const (
	savesOff     savesMode = "off"
	savesOn      savesMode = "on"
	savesDelayed savesMode = "delayed"
)

// Only a configured handler defaults to on. Reopen the optional instance
// control on every decision so cached access cannot defeat a cutoff.
func (s *savesAuthorization) mode() savesMode {
	if s == nil {
		return savesOff
	}
	if s.pilotFile == "" {
		return savesOn
	}
	const limit = 64 << 10
	info, err := os.Stat(s.pilotFile)
	if err != nil || !info.Mode().IsRegular() {
		return savesOff
	}
	f, err := os.Open(s.pilotFile)
	if err != nil {
		return savesOff
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return savesOff
	}
	mode := savesMode(strings.TrimSpace(string(data)))
	if mode != savesOn && mode != savesDelayed {
		return savesOff
	}
	return mode
}
