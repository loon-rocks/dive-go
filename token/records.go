package token

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// ErrNoRecord is returned by [RunRecords.Lookup] and [RunRecords.Close]
// when no record has the run id, and wrapped by the error
// [Verifier.VerifyContext] returns for a token whose run has no record.
var ErrNoRecord = errors.New("token: no record of the run")

// ErrRunClosed is wrapped by the error [Verifier.VerifyContext] returns
// for a token whose run record is closed.
var ErrRunClosed = errors.New("token: the run is closed")

// ErrRecordsUnavailable is wrapped by the error
// [Verifier.VerifyContext] returns when [RunRecords.Lookup] fails for a
// reason other than [ErrNoRecord], such as a database that is down. The
// token may be fine; retry later.
var ErrRecordsUnavailable = errors.New("token: the run records are unavailable")

// ErrRecordExists is returned by [RunRecords.Open] when a record already
// has the run id.
var ErrRecordExists = errors.New("token: the run already has a record")

// RunRecord is an app's record of a run it started: who triggered it and
// why. The app opens one when it mints the start token, its tools read it
// after verifying a call's token, and the app closes it when the run
// ends, so later calls with the token are refused.
type RunRecord struct {
	// RunID is the run's id, the jti of its start token. It is required.
	RunID string

	// Tenant is the run's tenant, the token's tenant claim.
	Tenant string

	// User is the user who triggered the run, the token's sub claim.
	User string

	// Plan is the plan the run executes.
	Plan string

	// Reason says why the run was started, such as "filed from the
	// support form".
	Reason string

	// Data holds anything else the app wants to keep with the run.
	Data map[string]any

	// OpenedAt is when the record was opened. [MemoryRecords.Open] sets it
	// when it is zero.
	OpenedAt time.Time

	// ClosedAt is when the record was closed, or the zero time while the
	// run is open.
	ClosedAt time.Time
}

// Closed reports whether the record has been closed.
func (r RunRecord) Closed() bool { return !r.ClosedAt.IsZero() }

// RunRecords keeps an app's [RunRecord] values by run id. Implement it on
// the app's database; [MemoryRecords] is an implementation for tests and
// examples. Pass it to [Verifier.WithRecords] so tool calls need an open
// record.
//
// Implementations must be safe for concurrent use by multiple
// goroutines.
type RunRecords interface {
	// Open stores rec. It returns an error wrapping [ErrRecordExists] when a
	// record already has rec.RunID.
	Open(ctx context.Context, rec RunRecord) error

	// Lookup returns the record of the run, open or closed, or an error
	// wrapping [ErrNoRecord].
	Lookup(ctx context.Context, runID string) (RunRecord, error)

	// Close marks the record of the run closed. Closing a closed record
	// keeps its first ClosedAt and isn't an error. It returns an error
	// wrapping [ErrNoRecord] when no record has the run id.
	Close(ctx context.Context, runID string) error
}

// MemoryRecords is a [RunRecords] kept in memory, for tests, examples and
// a single-process app that can lose its records on restart. Create one
// with [NewMemoryRecords].
type MemoryRecords struct {
	mu   sync.Mutex
	runs map[string]RunRecord
	now  func() time.Time
}

// NewMemoryRecords returns an empty MemoryRecords.
func NewMemoryRecords() *MemoryRecords {
	return &MemoryRecords{runs: map[string]RunRecord{}, now: time.Now}
}

// Open stores rec, setting OpenedAt to now when it is zero. It fails when
// rec.RunID is empty or already has a record.
func (m *MemoryRecords) Open(_ context.Context, rec RunRecord) error {
	if strings.TrimSpace(rec.RunID) == "" {
		return errors.New("token: a run record needs a RunID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.runs[rec.RunID]; ok {
		return fmt.Errorf("%w: %s", ErrRecordExists, rec.RunID)
	}
	if rec.OpenedAt.IsZero() {
		rec.OpenedAt = m.now()
	}
	rec.Data = maps.Clone(rec.Data)
	m.runs[rec.RunID] = rec
	return nil
}

// Lookup returns a copy of the run's record.
func (m *MemoryRecords) Lookup(_ context.Context, runID string) (RunRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.runs[runID]
	if !ok {
		return RunRecord{}, fmt.Errorf("%w: %s", ErrNoRecord, runID)
	}
	rec.Data = maps.Clone(rec.Data)
	return rec, nil
}

// Close sets the record's ClosedAt to now, unless it is already closed.
func (m *MemoryRecords) Close(_ context.Context, runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.runs[runID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoRecord, runID)
	}
	if rec.ClosedAt.IsZero() {
		rec.ClosedAt = m.now()
		m.runs[runID] = rec
	}
	return nil
}
