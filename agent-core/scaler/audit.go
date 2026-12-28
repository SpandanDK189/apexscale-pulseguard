package scaler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const genesisAuditHash = "GENESIS"

// AuditEvent captures an immutable, hash-chained record of every scaling decision outcome.
type AuditEvent struct {
	Sequence        int64   `json:"sequence"`
	EventID         string  `json:"event_id"`
	Timestamp       string  `json:"timestamp"`
	Actor           string  `json:"actor"`
	TargetService   string  `json:"target_service"`
	ProjectID       string  `json:"project_id,omitempty"`
	Region          string  `json:"region,omitempty"`
	Mode            string  `json:"mode"` // "live" | "dry_run"
	Action          string  `json:"action"`
	PreviousMin     int     `json:"previous_min"`
	TargetMin       int     `json:"target_min"`
	ConfidenceScore float64 `json:"confidence_score"`
	Status          string  `json:"status"`
	FailsafeEngaged bool    `json:"failsafe_engaged"`
	Reasoning       string  `json:"reasoning"`
	PrevHash        string  `json:"prev_hash"`
	EntryHash       string  `json:"entry_hash"`
}

// AuditLogger records immutable scaling events and verifies hash-chain integrity.
type AuditLogger interface {
	Record(event AuditEvent) (AuditEvent, error)
	Entries() []AuditEvent
	VerifyChain() error
}

// ImmutableAuditLogger maintains a thread-safe SHA-256 hash-chained audit log
// in memory and optionally appends JSONL lines (mode 0600) to disk.
type ImmutableAuditLogger struct {
	mu          sync.Mutex
	filePath    string
	maxInMemory int
	sequence    int64
	lastHash    string
	entries     []AuditEvent
}

// NewImmutableAuditLogger creates an audit logger writing optionally to filePath.
func NewImmutableAuditLogger(filePath string, maxInMemory int) *ImmutableAuditLogger {
	if maxInMemory <= 0 {
		maxInMemory = 500
	}
	return &ImmutableAuditLogger{
		filePath:    filePath,
		maxInMemory: maxInMemory,
		lastHash:    genesisAuditHash,
		entries:     make([]AuditEvent, 0, maxInMemory),
	}
}

func computeAuditHash(ev AuditEvent) (string, error) {
	// Hash canonical payload without EntryHash itself.
	ev.EntryHash = ""
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(ev.PrevHash+"|"), raw...))
	return hex.EncodeToString(sum[:]), nil
}

// Record assigns sequence, timestamp, event_id, prev_hash, and entry_hash, persists if configured,
// and emits a structured JSON log line suitable for Cloud Logging ingestion.
func (l *ImmutableAuditLogger) Record(ev AuditEvent) (AuditEvent, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.sequence++
	ev.Sequence = l.sequence
	if ev.EventID == "" {
		ev.EventID = GenerateUUIDv4()
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if ev.Actor == "" {
		ev.Actor = "pulseguard-agent"
	}
	ev.PrevHash = l.lastHash

	hash, err := computeAuditHash(ev)
	if err != nil {
		return ev, err
	}
	ev.EntryHash = hash
	l.lastHash = hash

	if len(l.entries) >= l.maxInMemory {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = ev
	} else {
		l.entries = append(l.entries, ev)
	}

	line, marshalErr := json.Marshal(ev)
	if marshalErr != nil {
		return ev, marshalErr
	}

	log.Printf("[PulseGuardAudit] %s", string(line))

	if l.filePath != "" {
		if dir := filepath.Dir(l.filePath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return ev, err
			}
		}
		f, err := os.OpenFile(l.filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return ev, err
		}
		_, writeErr := f.Write(append(line, '\n'))
		closeErr := f.Close()
		if writeErr != nil {
			return ev, writeErr
		}
		if closeErr != nil {
			return ev, closeErr
		}
	}

	return ev, nil
}

// Entries returns a snapshot copy of retained audit events.
func (l *ImmutableAuditLogger) Entries() []AuditEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]AuditEvent, len(l.entries))
	copy(out, l.entries)
	return out
}

// VerifyChain recomputes every SHA-256 link across the retained entries to detect tampering.
func (l *ImmutableAuditLogger) VerifyChain() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return VerifyAuditEntries(l.entries)
}

// VerifyAuditEntries validates the SHA-256 chain across a slice of AuditEvents.
func VerifyAuditEntries(entries []AuditEvent) error {
	if len(entries) == 0 {
		return nil
	}
	expectedPrev := entries[0].PrevHash
	for i, ev := range entries {
		if i == 0 && ev.Sequence == 1 && ev.PrevHash != genesisAuditHash {
			return fmt.Errorf("audit seq %d: expected prev_hash %s, got %s", ev.Sequence, genesisAuditHash, ev.PrevHash)
		}
		if ev.PrevHash != expectedPrev {
			return fmt.Errorf("audit chain broken at seq %d: expected prev_hash %s, got %s", ev.Sequence, expectedPrev, ev.PrevHash)
		}
		recomputed, err := computeAuditHash(ev)
		if err != nil {
			return fmt.Errorf("audit seq %d hash error: %w", ev.Sequence, err)
		}
		if ev.EntryHash != recomputed {
			return fmt.Errorf("audit entry tampered at seq %d: expected hash %s, got %s", ev.Sequence, recomputed, ev.EntryHash)
		}
		expectedPrev = ev.EntryHash
	}
	return nil
}
