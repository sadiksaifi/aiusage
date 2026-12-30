package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// freshFor is how long a stored snapshot replaces a request to the provider.
const freshFor = time.Minute

// usableFor is how long a stored snapshot can stand in for a failed request.
const usableFor = time.Hour

// snapshot is one provider's usage as fetched. Its reset times stay absolute,
// so countdowns are correct whenever it is shown.
type snapshot struct {
	FiveHour  window    `json:"five_hour"`
	SevenDay  window    `json:"seven_day"`
	FetchedAt time.Time `json:"fetched_at"`
	Owner     string    `json:"owner"` // fingerprint of the login that fetched it
}

// within reports whether s was fetched less than limit before now.
func (s snapshot) within(limit time.Duration, now time.Time) bool {
	age := now.Sub(s.FetchedAt)
	return age >= 0 && age < limit
}

// cache keeps the last snapshot of each provider on disk. It is best effort:
// an unreadable entry is a miss, and a failed write is ignored.
type cache struct {
	dir string // empty disables the cache
}

// newCache separates entries by config directory, since each can hold a different login.
func newCache() cache {
	base, err := os.UserCacheDir()
	if err != nil {
		return cache{}
	}
	key := sha256.Sum256([]byte(os.Getenv("CLAUDE_CONFIG_DIR") + "\x00" + os.Getenv("CODEX_HOME")))
	return cache{dir: filepath.Join(base, "aiusage", fmt.Sprintf("%x", key[:8]))}
}

func (c cache) load(provider string) (snapshot, bool) {
	var s snapshot
	if c.dir == "" {
		return s, false
	}
	data, err := os.ReadFile(filepath.Join(c.dir, provider+".json"))
	if err != nil || json.Unmarshal(data, &s) != nil {
		return snapshot{}, false
	}
	return s, true
}

// store replaces the entry atomically, so concurrent runs never read a partial one.
func (c cache) store(provider string, s snapshot) {
	if c.dir == "" {
		return
	}
	data, err := json.Marshal(s)
	if err != nil || os.MkdirAll(c.dir, 0o700) != nil {
		return
	}
	file, err := os.CreateTemp(c.dir, provider)
	if err != nil {
		return
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), filepath.Join(c.dir, provider+".json"))
	}
	if err != nil {
		_ = os.Remove(file.Name())
	}
}
