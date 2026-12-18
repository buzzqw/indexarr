package store_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/buzzqw/indexarr/internal/store"
)

func ingestTestIndexer(t *testing.T, st *store.Store) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := st.DB().ExecContext(ctx, `
		INSERT INTO definitions(id, schema_version, family, state, origin, author, body, hash, updated_at)
		VALUES('ingest-def', 1, 'torznab', 'stabile', 'local', 'test', 'schema: 1', 'ingest-hash', 0)
		ON CONFLICT(id) DO NOTHING`); err != nil {
		t.Fatalf("seed definition: %v", err)
	}
	id, err := st.CreateIndexer(ctx, store.Indexer{
		DefinitionID: "ingest-def", Protocol: "torrent", Slug: "ingest-test", Name: "Ingest Test", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}
	return id
}

func TestIngestBatchStoresReleaseSourceAndFiles(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ingest.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	indexerID := ingestTestIndexer(t, st)

	now := time.Now()
	release := benchRelease(1)
	release.DedupKey = "ingest-batch-1"
	release.InfoHash = fmt.Sprintf("%040x", 9001)
	release.FirstSeenAt, release.LastSeenAt = now, now
	files := []store.ReleaseFile{{Path: "a.mkv", Size: 10}, {Path: "b.nfo", Size: 2}}

	results, err := st.IngestBatch(ctx, []store.IngestRequest{{
		Release: &release,
		Source: &store.ReleaseSource{
			IndexerID: indexerID, FirstSeenAt: now, LastSeenAt: now, Seeders: 7, Leechers: 1,
		},
		Files: files,
	}})
	if err != nil {
		t.Fatalf("IngestBatch: %v", err)
	}
	if len(results) != 1 || !results[0].IsNew || results[0].ID == 0 {
		t.Fatalf("unexpected results: %+v", results)
	}
	if results[0].SourceErr != nil || results[0].FilesErr != nil {
		t.Fatalf("unexpected item errors: %+v", results[0])
	}
	if release.ID != results[0].ID {
		t.Fatalf("release ID = %d, want %d", release.ID, results[0].ID)
	}
	sources, err := st.ListReleaseSources(ctx, release.ID)
	if err != nil {
		t.Fatalf("ListReleaseSources: %v", err)
	}
	if len(sources) != 1 || sources[0].IndexerID != indexerID {
		t.Fatalf("sources = %+v, want one for indexer %d", sources, indexerID)
	}
	storedFiles, err := st.ReleaseFileCount(ctx, release.ID)
	if err != nil {
		t.Fatalf("ReleaseFileCount: %v", err)
	}
	if storedFiles != len(files) {
		t.Fatalf("file count = %d, want %d", storedFiles, len(files))
	}

	// A second batch with the same release updates it and keeps its source.
	release2 := release
	release2.DedupKey = "ingest-batch-1"
	results, err = st.IngestBatch(ctx, []store.IngestRequest{{
		Release: &release2,
		Source: &store.ReleaseSource{
			IndexerID: indexerID, FirstSeenAt: now, LastSeenAt: now.Add(time.Minute), Seeders: 9, Leechers: 2,
		},
	}})
	if err != nil {
		t.Fatalf("second IngestBatch: %v", err)
	}
	if results[0].IsNew {
		t.Fatalf("second batch reported the existing release as new")
	}
}

func TestIngestBatchRollsBackOnUpsertFailure(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ingest-rollback.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	indexerID := ingestTestIndexer(t, st)

	good := benchRelease(1)
	good.DedupKey = "ingest-rollback-good"
	bad := benchRelease(2)
	bad.DedupKey = "ingest-rollback-bad"
	bad.Protocol = "not-a-protocol"

	if _, err := st.IngestBatch(ctx, []store.IngestRequest{
		{Release: &good, Source: &store.ReleaseSource{IndexerID: indexerID}},
		{Release: &bad, Source: &store.ReleaseSource{IndexerID: indexerID}},
	}); err == nil {
		t.Fatal("IngestBatch accepted an invalid protocol")
	}
	if _, found, err := st.ReleaseByKey(ctx, good.DedupKey); err != nil {
		t.Fatalf("ReleaseByKey: %v", err)
	} else if found {
		t.Fatal("the good release of a failed batch was committed")
	}
}
