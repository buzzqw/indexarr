package indexer

import (
	"context"
	"time"

	"github.com/buzzqw/indexarr/internal/store"
)

// upsertReleaseRetry stores one release, retrying briefly on transient
// SQLite lock contention (a dedup pass or VACUUM holding the writer). The
// third result reports that the row was skipped because the database stayed
// busy: one locked item must not abort the rest of a live search or run.
func (m *Manager) upsertReleaseRetry(ctx context.Context, release *store.Release) (bool, bool, error) {
	delays := []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 450 * time.Millisecond}
	for attempt := 0; ; attempt++ {
		isNew, err := m.store.UpsertRelease(ctx, release)
		if err == nil {
			return isNew, false, nil
		}
		if !store.IsBusyError(err) {
			return false, false, err
		}
		if attempt >= len(delays) {
			m.logger.Warn("store release skipped: database busy", "title", release.Title, "error", err)
			return false, true, nil
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}
