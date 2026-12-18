package store

import (
	"context"
	"errors"
	"fmt"
)

// IngestRequest is one release of a batch ingest: the release itself, its
// provenance (optional) and the file list of its torrent (optional).
type IngestRequest struct {
	Release *Release
	Source  *ReleaseSource
	Files   []ReleaseFile
}

// IngestResult reports what happened to one request of IngestBatch.
// SourceErr and FilesErr are kept per item because a provenance or file-list
// failure did not fail the release before: the release is stored and the
// caller logs the problem.
type IngestResult struct {
	ID        int64
	IsNew     bool
	SourceErr error
	FilesErr  error
}

// IngestBatch stores a slice of releases in one transaction: the release
// upsert, its provenance and its torrent file list all commit together.
// Before, every release cost four to six autocommit statements and a writer
// lock acquisition each; one transaction per batch amortises that.
//
// An upsert failure rolls the whole batch back and is returned as an error
// (the caller retries or falls back to the per-item path). A provenance or
// file-list failure is reported in the item result and the batch continues,
// matching the previous per-item behaviour.
func (s *Store) IngestBatch(ctx context.Context, requests []IngestRequest) ([]IngestResult, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin ingest batch: %w", err)
	}
	defer tx.Rollback()

	results := make([]IngestResult, len(requests))
	for i := range requests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req := &requests[i]
		if req.Release == nil {
			return nil, errors.New("store: ingest request without release")
		}
		isNew, err := upsertRelease(ctx, tx, req.Release)
		if err != nil {
			return nil, fmt.Errorf("ingest batch item %d: %w", i, err)
		}
		res := IngestResult{ID: req.Release.ID, IsNew: isNew}
		if req.Source != nil {
			source := *req.Source
			source.ReleaseID = req.Release.ID
			if err := recordReleaseSource(ctx, tx, source); err != nil {
				res.SourceErr = err
			}
		}
		if len(req.Files) > 0 {
			if err := replaceReleaseFilesTx(ctx, tx, req.Release.ID, req.Files); err != nil {
				res.FilesErr = err
			}
		}
		results[i] = res
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit ingest batch: %w", err)
	}
	return results, nil
}
