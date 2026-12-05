package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// QuarantineDuration maps the number of repeated 404s to the link quarantine.
// The first failure is only recorded; the second, third and fourth add 6 h,
// 24 h and 7 days. A successful grab clears the counter and the quarantine.
func QuarantineDuration(failures int64) time.Duration {
	switch {
	case failures >= 4:
		return 7 * 24 * time.Hour
	case failures == 3:
		return 24 * time.Hour
	case failures == 2:
		return 6 * time.Hour
	default:
		return 0
	}
}

// RecordSourceDownloadFailure counts a repeated dead-link response (404/410)
// for one source and returns the new counter and quarantine deadline.
func (s *Store) RecordSourceDownloadFailure(ctx context.Context, releaseID, indexerID int64, message string) (int64, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer tx.Rollback()
	var failures int64
	if err := tx.QueryRowContext(ctx,
		`SELECT download_failures FROM release_sources WHERE release_id = ? AND indexer_id = ?`,
		releaseID, indexerID).Scan(&failures); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, time.Time{}, fmt.Errorf("release source: %w", err)
		}
		return 0, time.Time{}, err
	}
	failures++
	var until int64
	if d := QuarantineDuration(failures); d > 0 {
		until = time.Now().Add(d).Unix()
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE release_sources SET download_failures = ?, quarantined_until = ?,
			last_download_error = ? WHERE release_id = ? AND indexer_id = ?`,
		failures, until, trimError(message), releaseID, indexerID); err != nil {
		return 0, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return 0, time.Time{}, err
	}
	return failures, unixTime(until), nil
}

// RecordSourceDownloadNotice stores a login/challenge/temporary error without
// incrementing the dead-link counter. It is shown in the release card.
func (s *Store) RecordSourceDownloadNotice(ctx context.Context, releaseID, indexerID int64, message string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE release_sources SET last_download_error = ? WHERE release_id = ? AND indexer_id = ?`,
		trimError(message), releaseID, indexerID)
	return err
}

// EnrichBackoff maps the number of failed infohash backfills of one source to
// the wait before the next one: 6 h, then 24 h, then 7 days. The backfill is
// background work nobody waits for, so a source that keeps failing (a page
// that redirects, a breaker that opens, a login) must not be opened at every
// pass.
func EnrichBackoff(failures int64) time.Duration {
	switch {
	case failures >= 3:
		return 7 * 24 * time.Hour
	case failures == 2:
		return 24 * time.Hour
	default:
		return 6 * time.Hour
	}
}

// DeferSourceEnrichment counts a failed infohash backfill of one source and
// moves its next attempt by EnrichBackoff. It does not touch the download
// quarantine: an app's grab still tries the link.
func (s *Store) DeferSourceEnrichment(ctx context.Context, releaseID, indexerID int64) (int64, time.Time, error) {
	var failures int64
	if err := s.db.QueryRowContext(ctx,
		`UPDATE release_sources SET enrich_failures = enrich_failures + 1
		WHERE release_id = ? AND indexer_id = ? RETURNING enrich_failures`,
		releaseID, indexerID).Scan(&failures); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, time.Time{}, fmt.Errorf("release source: %w", err)
		}
		return 0, time.Time{}, err
	}
	until := time.Now().Add(EnrichBackoff(failures))
	if _, err := s.db.ExecContext(ctx,
		`UPDATE release_sources SET enrich_retry_at = ? WHERE release_id = ? AND indexer_id = ?`,
		until.Unix(), releaseID, indexerID); err != nil {
		return 0, time.Time{}, err
	}
	return failures, until, nil
}

// ClearSourceDownloadFailure resets the counter, quarantine and last error.
func (s *Store) ClearSourceDownloadFailure(ctx context.Context, releaseID, indexerID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE release_sources SET download_failures = 0, quarantined_until = 0,
			last_download_error = '', enrich_failures = 0, enrich_retry_at = 0 WHERE release_id = ? AND indexer_id = ?`,
		releaseID, indexerID)
	return err
}

func trimError(message string) string {
	const limit = 240
	message = strings.TrimSpace(message)
	if len(message) > limit {
		return message[:limit] + "…"
	}
	return message
}
