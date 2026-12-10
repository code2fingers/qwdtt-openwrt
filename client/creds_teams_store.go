package main

// VK Teams credentials on disk, so a client restarted by ifup reuses them.
// An entry is pending from first use until a worker comes up on it; one still
// pending from an earlier run never worked, and is dropped.

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type teamsStored struct {
	Creds   TurnCredentials
	Pending bool `json:",omitempty"`
}

var (
	teamsStoreMu   sync.Mutex
	teamsCacheFile string // empty: nothing is stored
	// Set only in a tunnel run: other runs bring up no worker to confirm with.
	teamsTrackUse bool
	// Entries this process marked pending.
	teamsOwnPending = map[string]bool{}
)

func enableTeamsUseTracking() {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	teamsTrackUse = true
}

func setTeamsCacheFile(path string) {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	teamsCacheFile = path
}

// A missing or damaged file reads as an empty cache.
func readTeamsStoreLocked() map[string]teamsStored {
	entries := map[string]teamsStored{}
	if teamsCacheFile == "" {
		return entries
	}
	raw, err := os.ReadFile(teamsCacheFile)
	if err != nil {
		return entries
	}
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return map[string]teamsStored{}
	}
	return entries
}

func writeTeamsStoreLocked(entries map[string]teamsStored) {
	if teamsCacheFile == "" {
		return
	}
	err := func() error {
		raw, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(teamsCacheFile), "teams-*.tmp")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(raw)
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		return os.Rename(tmp.Name(), teamsCacheFile)
	}()
	if err != nil {
		log.Printf("[VK Teams] Credential cache not saved: %v", err)
	}
}

func loadTeamsStored(cacheID int, now time.Time) (TurnCredentials, bool) {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	entries := readTeamsStoreLocked()
	key := strconv.Itoa(cacheID)
	e, ok := entries[key]
	if !ok || !now.Add(teamsReuseMinLeft).Before(e.Creds.ExpiresAt) ||
		e.Creds.Username == "" || e.Creds.Password == "" || len(e.Creds.ServerAddrs) == 0 {
		return TurnCredentials{}, false
	}
	if e.Pending && !teamsOwnPending[key] {
		log.Printf("[VK Teams] No worker came up on the stored credentials last run, registering a new guest")
		delete(entries, key)
		writeTeamsStoreLocked(entries)
		return TurnCredentials{}, false
	}
	if teamsTrackUse && !e.Pending {
		e.Pending = true
		entries[key] = e
		writeTeamsStoreLocked(entries)
		teamsOwnPending[key] = true
	}
	return e.Creds, true
}

func saveTeamsStored(cacheID int, creds TurnCredentials) {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	entries := readTeamsStoreLocked()
	key := strconv.Itoa(cacheID)
	entries[key] = teamsStored{Creds: creds, Pending: teamsTrackUse}
	writeTeamsStoreLocked(entries)
	if teamsTrackUse {
		teamsOwnPending[key] = true
	}
}

// confirmTeamsStored: a worker came up on these credentials.
func confirmTeamsStored(cacheID int) {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	key := strconv.Itoa(cacheID)
	if !teamsOwnPending[key] {
		return
	}
	delete(teamsOwnPending, key)
	entries := readTeamsStoreLocked()
	if e, ok := entries[key]; ok && e.Pending {
		e.Pending = false
		entries[key] = e
		writeTeamsStoreLocked(entries)
	}
}

func dropTeamsStored(cacheID int) {
	teamsStoreMu.Lock()
	defer teamsStoreMu.Unlock()
	entries := readTeamsStoreLocked()
	key := strconv.Itoa(cacheID)
	delete(teamsOwnPending, key)
	if _, ok := entries[key]; ok {
		delete(entries, key)
		writeTeamsStoreLocked(entries)
	}
}
