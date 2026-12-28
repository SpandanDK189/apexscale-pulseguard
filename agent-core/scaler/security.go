package scaler

import (
	"bufio"
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

// KillSwitch reports whether autonomous scaling must be halted immediately.
type KillSwitch interface {
	IsEngaged() (bool, string)
}

// AtomicKillSwitch evaluates three instant halt mechanisms in priority order:
//  1. In-memory atomic flag toggled via Engage / Disengage (e.g. admin HTTP endpoint)
//  2. Environment variable PULSEGUARD_KILL_SWITCH (true, 1, yes, on)
//  3. Presence of a sentinel file at filePath (default PULSEGUARD_KILL_SWITCH_FILE)
type AtomicKillSwitch struct {
	engaged  atomic.Bool
	filePath string
	mu       sync.RWMutex
	reason   string
}

// NewAtomicKillSwitch constructs a kill switch watching the optional sentinel file path.
func NewAtomicKillSwitch(filePath string) *AtomicKillSwitch {
	return &AtomicKillSwitch{
		filePath: strings.TrimSpace(filePath),
	}
}

// NewAtomicKillSwitchFromEnv builds a kill switch reading PULSEGUARD_KILL_SWITCH_FILE.
func NewAtomicKillSwitchFromEnv() *AtomicKillSwitch {
	return NewAtomicKillSwitch(os.Getenv("PULSEGUARD_KILL_SWITCH_FILE"))
}

// Engage activates the in-memory kill switch immediately.
func (k *AtomicKillSwitch) Engage(reason string) {
	clean := strings.TrimSpace(reason)
	if clean == "" {
		clean = "Manual kill switch engaged"
	}
	k.mu.Lock()
	k.reason = clean
	k.mu.Unlock()
	k.engaged.Store(true)
}

// Disengage clears the in-memory kill switch flag.
// Note: if the env var or sentinel file is still active, IsEngaged() stays true.
func (k *AtomicKillSwitch) Disengage() {
	k.engaged.Store(false)
	k.mu.Lock()
	k.reason = ""
	k.mu.Unlock()
}

// IsEngaged checks in-memory flag, env var, and sentinel file.
func (k *AtomicKillSwitch) IsEngaged() (bool, string) {
	// 1. In-memory atomic flag
	if k.engaged.Load() {
		k.mu.RLock()
		r := k.reason
		k.mu.RUnlock()
		if r == "" {
			r = "Manual kill switch engaged"
		}
		return true, r
	}

	// 2. Environment variable override
	envVal := strings.ToLower(strings.TrimSpace(os.Getenv("PULSEGUARD_KILL_SWITCH")))
	switch envVal {
	case "1", "true", "yes", "on":
		return true, "PULSEGUARD_KILL_SWITCH environment variable is active"
	}

	// 3. Sentinel file existence
	if k.filePath != "" {
		if info, err := os.Stat(k.filePath); err == nil && !info.IsDir() {
			reason := readFirstLine(k.filePath)
			if reason == "" {
				reason = "Kill switch sentinel file present: " + k.filePath
			}
			return true, reason
		}
	}

	return false, ""
}

func readFirstLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	if scanner.Scan() {
		return strings.TrimSpace(scanner.Text())
	}
	return ""
}
