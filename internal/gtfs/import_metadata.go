package gtfs

import (
	"context"

	"maglev.onebusaway.org/gtfsdb"
)

type importMetadataContextKey struct{}

type importMetadataSnapshot struct {
	metadata gtfsdb.ImportMetadatum
	err      error
}

// WithImportMetadata loads the import_metadata row once and returns a context
// carrying that request-local snapshot. Helpers called with the returned
// context, such as ImportMetadata, GetStaticLastUpdated, FeedExpiresAt and
// GetSystemETag, reuse the snapshot instead of querying the database again.
//
// The snapshot lives only in the returned context. The Manager does not retain
// it, so a later request sees a feed published by an independent loader without
// any cache invalidation.
func (manager *Manager) WithImportMetadata(ctx context.Context) context.Context {
	snapshot := manager.loadImportMetadata(ctx)
	return context.WithValue(ctx, importMetadataContextKey{}, snapshot)
}

// ImportMetadata returns the import_metadata row, reusing the snapshot from
// WithImportMetadata when ctx carries one.
func (manager *Manager) ImportMetadata(ctx context.Context) (gtfsdb.ImportMetadatum, error) {
	if snapshot, ok := ctx.Value(importMetadataContextKey{}).(importMetadataSnapshot); ok {
		return snapshot.metadata, snapshot.err
	}
	snapshot := manager.loadImportMetadata(ctx)
	return snapshot.metadata, snapshot.err
}

func (manager *Manager) loadImportMetadata(ctx context.Context) importMetadataSnapshot {
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	return importMetadataSnapshot{metadata: metadata, err: err}
}
