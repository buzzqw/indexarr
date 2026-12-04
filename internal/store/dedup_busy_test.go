package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fakeSQLiteError carries only the code the store reads from the driver's
// error type.
type fakeSQLiteError struct {
	code int
}

func (e fakeSQLiteError) Error() string { return fmt.Sprintf("sqlite error %d", e.code) }
func (e fakeSQLiteError) Code() int     { return e.code }

// SQLITE_BUSY_SNAPSHOT is what a cleanup pass can meet when a native run
// commits between its first read and its first write. It is recognised by
// code, not by the message, and any other error keeps its own path.
func TestIsBusySnapshot(t *testing.T) {
	if !isBusySnapshot(fmt.Errorf("move release sources: %w", fakeSQLiteError{code: 517})) {
		t.Error("a wrapped 517 is not recognised as a snapshot conflict")
	}
	if isBusySnapshot(fakeSQLiteError{code: 5}) {
		t.Error("another sqlite code is treated as a snapshot conflict")
	}
	if isBusySnapshot(errors.New("database is locked (517)")) {
		t.Error("a plain error with the same text is treated as a driver conflict")
	}
}

// A snapshot conflict restarts the whole pass instead of aborting the
// maintenance. Every merge is idempotent, so a restart is safe.
func TestRetryBusySnapshotRestartsAfterASnapshotConflict(t *testing.T) {
	oldPause := busySnapshotPause
	busySnapshotPause = time.Millisecond
	defer func() { busySnapshotPause = oldPause }()

	calls := 0
	stats, err := retryBusySnapshot(context.Background(), func() (DedupeStats, error) {
		calls++
		if calls < 3 {
			return DedupeStats{Before: int64(calls)}, fakeSQLiteError{code: 517}
		}
		return DedupeStats{Before: 3, Removed: 2}, nil
	})
	if err != nil {
		t.Fatalf("retryBusySnapshot: %v", err)
	}
	if calls != 3 {
		t.Errorf("passes = %d, want 3", calls)
	}
	if stats.Before != 3 || stats.Removed != 2 {
		t.Errorf("stats = %+v, want the last pass's", stats)
	}
}

// A real error is returned at once and a conflict that never clears is given
// up after the attempts, so the maintenance can report it.
func TestRetryBusySnapshotStopsOnRealErrorsAndExhaustion(t *testing.T) {
	oldPause := busySnapshotPause
	busySnapshotPause = time.Millisecond
	defer func() { busySnapshotPause = oldPause }()

	calls := 0
	realErr := errors.New("disk I/O error")
	if _, err := retryBusySnapshot(context.Background(), func() (DedupeStats, error) {
		calls++
		return DedupeStats{}, realErr
	}); !errors.Is(err, realErr) || calls != 1 {
		t.Errorf("real error: err = %v, calls = %d, want one pass", err, calls)
	}

	calls = 0
	if _, err := retryBusySnapshot(context.Background(), func() (DedupeStats, error) {
		calls++
		return DedupeStats{}, fakeSQLiteError{code: 517}
	}); !isBusySnapshot(err) || calls != busySnapshotAttempts {
		t.Errorf("exhaustion: err = %v, calls = %d, want %d", err, calls, busySnapshotAttempts)
	}
}

// A shutdown between attempts stops the retry instead of sleeping through it.
func TestRetryBusySnapshotHonoursCancellation(t *testing.T) {
	oldPause := busySnapshotPause
	busySnapshotPause = time.Hour
	defer func() { busySnapshotPause = oldPause }()

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := retryBusySnapshot(ctx, func() (DedupeStats, error) {
		calls++
		cancel()
		return DedupeStats{}, fakeSQLiteError{code: 517}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Errorf("passes = %d, want 1", calls)
	}
}
