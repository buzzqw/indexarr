package indexer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/buzzqw/indexarr/internal/engine"
	"github.com/buzzqw/indexarr/internal/store"
)

// ingestBatchSize bounds how many releases wait in memory before one
// transaction. Larger batches amortise the SQLite writer lock further, but
// a periodic run can carry .torrent bodies in each pending release, so the
// bound stays small enough to not hold tens of megabytes.
const ingestBatchSize = 64

// pendingRelease is one release of a write batch: the release, the source
// that reported it, the optional torrent file list and, for the scheduled
// run, the item shown in the run log.
type pendingRelease struct {
	release *store.Release
	source  store.ReleaseSource
	files   []store.ReleaseFile
	runItem *engine.Item
}

// ingestOutcome is what happened to one pending release.
type ingestOutcome struct {
	IsNew     bool
	Skipped   bool
	SourceErr error
	FilesErr  error
}

// applyIngest writes pending releases in one transaction. On a batch error
// (a transient database lock or a per-item constraint failure) it falls back
// to the previous one-release-at-a-time path with the same brief retries, so
// one bad or locked item keeps behaving as before.
func (m *Manager) applyIngest(ctx context.Context, pending []pendingRelease) ([]ingestOutcome, error) {
	if len(pending) == 0 {
		return nil, nil
	}
	if outcomes, err := m.ingestBatchRetry(ctx, pending); err == nil {
		return outcomes, nil
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	outcomes := make([]ingestOutcome, len(pending))
	for i := range pending {
		p := &pending[i]
		isNew, skipped, err := m.upsertReleaseRetry(ctx, p.release)
		if err != nil {
			return nil, err
		}
		outcome := ingestOutcome{IsNew: isNew, Skipped: skipped}
		if skipped {
			outcomes[i] = outcome
			continue
		}
		if len(p.files) > 0 {
			if filesErr := m.store.ReplaceReleaseFiles(ctx, p.release.ID, p.files); filesErr != nil {
				outcome.FilesErr = filesErr
			}
		}
		source := p.source
		source.ReleaseID = p.release.ID
		if sourceErr := m.store.RecordReleaseSource(ctx, source); sourceErr != nil {
			outcome.SourceErr = sourceErr
		}
		outcomes[i] = outcome
	}
	return outcomes, nil
}

// ingestBatchRetry runs IngestBatch with the same bounded busy retries as
// the single-release upsert.
func (m *Manager) ingestBatchRetry(ctx context.Context, pending []pendingRelease) ([]ingestOutcome, error) {
	requests := make([]store.IngestRequest, len(pending))
	for i := range pending {
		source := pending[i].source
		requests[i] = store.IngestRequest{
			Release: pending[i].release,
			Source:  &source,
			Files:   pending[i].files,
		}
	}
	delays := []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 450 * time.Millisecond}
	for attempt := 0; ; attempt++ {
		results, err := m.store.IngestBatch(ctx, requests)
		if err == nil {
			outcomes := make([]ingestOutcome, len(results))
			for i := range results {
				outcomes[i] = ingestOutcome{
					IsNew:     results[i].IsNew,
					SourceErr: results[i].SourceErr,
					FilesErr:  results[i].FilesErr,
				}
			}
			return outcomes, nil
		}
		if !store.IsBusyError(err) || attempt >= len(delays) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}

// flushRunPending applies a run's queued releases and updates the run stats
// exactly like the previous inline writes did.
func (m *Manager) flushRunPending(ctx context.Context, pass *torrentPass, pending []pendingRelease) error {
	outcomes, err := m.applyIngest(ctx, pending)
	if err != nil {
		title := ""
		if len(pending) > 0 && pending[0].release != nil {
			title = pending[0].release.Title
		}
		return Internal("store release",
			fmt.Errorf("indexer %s: store release %q: %w", pass.indexer.Slug, title, err))
	}
	for i, outcome := range outcomes {
		p := pending[i]
		if outcome.Skipped {
			continue
		}
		if outcome.IsNew {
			pass.stats.New++
		} else {
			pass.stats.Updated++
		}
		if outcome.FilesErr != nil {
			m.logger.Warn("indexer: store torrent file names",
				"indexer", pass.indexer.Slug, "release_id", p.release.ID,
				"error", m.redact(pass.indexer.ID, outcome.FilesErr.Error()))
		}
		if outcome.SourceErr != nil {
			m.logger.Warn("indexer: record release source",
				"indexer", pass.indexer.Slug, "release_id", p.release.ID,
				"error", m.redact(pass.indexer.ID, outcome.SourceErr.Error()))
		}
		if p.runItem != nil && len(pass.stats.Items) < maxRunItems {
			pass.stats.Items = append(pass.stats.Items, *p.runItem)
		}
	}
	return nil
}

// flushLiveIngest applies a live search's queued releases. It reports stop
// when the indexer disappeared while the search was storing rows, the same
// early exit the per-item path had on ErrIndexerGone.
func (m *Manager) flushLiveIngest(ctx context.Context, indexer store.Indexer, pending []pendingRelease, stored *int) (bool, error) {
	outcomes, err := m.applyIngest(ctx, pending)
	if err != nil {
		return false, Internal("store a live result", err)
	}
	for _, outcome := range outcomes {
		if outcome.Skipped {
			continue
		}
		if outcome.FilesErr != nil {
			m.logger.Warn("live search: store torrent file names",
				"indexer", indexer.Slug, "error", outcome.FilesErr)
		}
		if outcome.SourceErr != nil {
			if errors.Is(outcome.SourceErr, store.ErrIndexerGone) {
				m.logger.Debug("live search: indexer deleted during search; provenance discarded",
					"indexer", indexer.Slug)
				return true, nil
			}
			m.logger.Warn("live search: provenance",
				"indexer", indexer.Slug, "error", outcome.SourceErr)
		}
		*stored++
	}
	return false, nil
}
