package gtfsdb

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

// readMemo holds rows already read during one request, keyed by query
// argument. It is not safe for concurrent use: it relies on a request running
// its lookups one after another, as snapshotCache in restapi does.
type readMemo struct {
	trips             map[string]Trip
	routes            map[string]Route
	activeServiceIDs  map[string]activeServiceIDsEntry
	tripsByBlockID    map[sql.NullString][]GetTripsByBlockIDRow
	stopTimesByTripID map[string][]StopTime
	shapePointsByTrip map[string][]GetShapePointsByTripIDRow
	frequenciesByTrip map[string][]Frequency
	blockTripSequence map[blockTripSequenceKey]int64
}

type activeServiceIDsEntry struct {
	ids        []string
	generation any
}

type blockTripSequenceKey struct {
	tripID     string
	blockID    sql.NullString
	serviceIDs string
}

type readMemoKey struct{}

// WithReadMemo returns a context carrying an empty read memo, so repeated
// lookups through Queries.Memo during one request reach the database once.
// A context that already carries a memo is returned unchanged.
func WithReadMemo(ctx context.Context) context.Context {
	if readMemoFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, readMemoKey{}, &readMemo{
		trips:             make(map[string]Trip),
		routes:            make(map[string]Route),
		activeServiceIDs:  make(map[string]activeServiceIDsEntry),
		tripsByBlockID:    make(map[sql.NullString][]GetTripsByBlockIDRow),
		stopTimesByTripID: make(map[string][]StopTime),
		shapePointsByTrip: make(map[string][]GetShapePointsByTripIDRow),
		frequenciesByTrip: make(map[string][]Frequency),
		blockTripSequence: make(map[blockTripSequenceKey]int64),
	})
}

// RememberTrip stores a Trip already read outside MemoReader in the request's
// read memo, when ctx carries one. Cross-request caches use it so a caller
// reading the row again later in the same request stays memo-only.
func RememberTrip(ctx context.Context, trip Trip) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.trips[trip.ID] = trip
	}
}

// RememberRoute stores a Route already read outside MemoReader in the
// request's read memo, when ctx carries one.
func RememberRoute(ctx context.Context, route Route) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.routes[route.ID] = route
	}
}

// RememberActiveServiceIDsForGeneration stores active service IDs for a date,
// tagged with the cache generation that produced them. generation must be a
// comparable value; a generated lookup only accepts an equal generation.
func RememberActiveServiceIDsForGeneration(ctx context.Context, date string, ids []string, generation any) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.activeServiceIDs[date] = activeServiceIDsEntry{
			ids:        slices.Clip(ids),
			generation: generation,
		}
	}
}

// RememberTripsByBlockID stores the trips of a block in the request's read
// memo, when ctx carries one.
func RememberTripsByBlockID(ctx context.Context, blockID sql.NullString, rows []GetTripsByBlockIDRow) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.tripsByBlockID[blockID] = slices.Clip(rows)
	}
}

// RememberStopTimesForTrip stores a trip's stop times in the request's read
// memo, when ctx carries one.
func RememberStopTimesForTrip(ctx context.Context, tripID string, rows []StopTime) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.stopTimesByTripID[tripID] = slices.Clip(rows)
	}
}

// RememberShapePointsByTripID stores a trip's shape points in the request's
// read memo, when ctx carries one.
func RememberShapePointsByTripID(ctx context.Context, tripID string, rows []GetShapePointsByTripIDRow) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.shapePointsByTrip[tripID] = slices.Clip(rows)
	}
}

// RememberFrequenciesForTrip stores a trip's frequencies in the request's
// read memo, when ctx carries one.
func RememberFrequenciesForTrip(ctx context.Context, tripID string, rows []Frequency) {
	if memo := readMemoFrom(ctx); memo != nil {
		memo.frequenciesByTrip[tripID] = slices.Clip(rows)
	}
}

// LookupMemoTrip returns a trip already present in the request's read memo.
// It never queries the database.
func LookupMemoTrip(ctx context.Context, id string) (Trip, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		trip, ok := memo.trips[id]
		return trip, ok
	}
	return Trip{}, false
}

// LookupMemoRoute returns a route already present in the request's read memo.
// It never queries the database.
func LookupMemoRoute(ctx context.Context, id string) (Route, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		route, ok := memo.routes[id]
		return route, ok
	}
	return Route{}, false
}

// LookupMemoActiveServiceIDsForGeneration returns active service IDs already
// present in the request's read memo only when remembered for generation. It
// never queries the database.
func LookupMemoActiveServiceIDsForGeneration(ctx context.Context, date string, generation any) ([]string, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		entry, ok := memo.activeServiceIDs[date]
		if !ok || entry.generation != generation {
			return nil, false
		}
		return slices.Clip(entry.ids), true
	}
	return nil, false
}

// LookupMemoTripsByBlockID returns block trips already present in the request's
// read memo. It never queries the database.
func LookupMemoTripsByBlockID(ctx context.Context, blockID sql.NullString) ([]GetTripsByBlockIDRow, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		rows, ok := memo.tripsByBlockID[blockID]
		return slices.Clip(rows), ok
	}
	return nil, false
}

// LookupMemoStopTimesForTrip returns a trip's stop times already present in the
// request's read memo. It never queries the database.
func LookupMemoStopTimesForTrip(ctx context.Context, tripID string) ([]StopTime, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		rows, ok := memo.stopTimesByTripID[tripID]
		return slices.Clip(rows), ok
	}
	return nil, false
}

// LookupMemoShapePointsByTripID returns a trip's shape points already present
// in the request's read memo. It never queries the database.
func LookupMemoShapePointsByTripID(ctx context.Context, id string) ([]GetShapePointsByTripIDRow, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		rows, ok := memo.shapePointsByTrip[id]
		return slices.Clip(rows), ok
	}
	return nil, false
}

// LookupMemoFrequenciesForTrip returns a trip's frequencies already present in
// the request's read memo. It never queries the database.
func LookupMemoFrequenciesForTrip(ctx context.Context, tripID string) ([]Frequency, bool) {
	if memo := readMemoFrom(ctx); memo != nil {
		rows, ok := memo.frequenciesByTrip[tripID]
		return slices.Clip(rows), ok
	}
	return nil, false
}

func readMemoFrom(ctx context.Context) *readMemo {
	memo, _ := ctx.Value(readMemoKey{}).(*readMemo)
	return memo
}

// MemoReader runs a subset of the Queries lookups through the request's read
// memo. With no memo on the context every call goes to the database.
//
// Callers share the rows it returns and must not modify them. Slices come
// back without spare capacity, so an append copies rather than writing where
// another caller can see it. The memo does not track which Queries filled it,
// so do not use one across WithTx or a swapped Queries.
type MemoReader struct {
	queries *Queries
	memo    *readMemo
}

// Memo returns a MemoReader that serves repeated lookups from the read memo
// on ctx, if WithReadMemo installed one.
func (q *Queries) Memo(ctx context.Context) MemoReader {
	return MemoReader{queries: q, memo: readMemoFrom(ctx)}
}

// memoized returns the cached value for key, or runs query and caches its
// result. Errors are never cached, so every caller sees the query's own
// error. pick selects the cache for the query being memoized.
func memoized[K comparable, V any](
	memo *readMemo,
	pick func(*readMemo) map[K]V,
	key K,
	query func() (V, error),
) (V, error) {
	if memo == nil {
		return query()
	}
	cache := pick(memo)
	if value, ok := cache[key]; ok {
		return value, nil
	}
	value, err := query()
	if err == nil {
		cache[key] = value
	}
	return value, err
}

// GetTrip is Queries.GetTrip, memoized.
func (r MemoReader) GetTrip(ctx context.Context, id string) (Trip, error) {
	return memoized(r.memo, func(m *readMemo) map[string]Trip { return m.trips }, id,
		func() (Trip, error) { return r.queries.GetTrip(ctx, id) })
}

// GetRoute is Queries.GetRoute, memoized.
func (r MemoReader) GetRoute(ctx context.Context, id string) (Route, error) {
	return memoized(r.memo, func(m *readMemo) map[string]Route { return m.routes }, id,
		func() (Route, error) { return r.queries.GetRoute(ctx, id) })
}

// GetActiveServiceIDsForDate is Queries.GetActiveServiceIDsForDate, memoized.
func (r MemoReader) GetActiveServiceIDsForDate(ctx context.Context, startDate string) ([]string, error) {
	if r.memo == nil {
		return clipped(r.queries.GetActiveServiceIDsForDate(ctx, startDate))
	}
	if entry, ok := r.memo.activeServiceIDs[startDate]; ok {
		return slices.Clip(entry.ids), nil
	}
	ids, err := r.queries.GetActiveServiceIDsForDate(ctx, startDate)
	ids = slices.Clip(ids)
	if err == nil {
		r.memo.activeServiceIDs[startDate] = activeServiceIDsEntry{ids: ids}
	}
	return ids, err
}

// GetTripsByBlockID is Queries.GetTripsByBlockID, memoized.
func (r MemoReader) GetTripsByBlockID(ctx context.Context, blockID sql.NullString) ([]GetTripsByBlockIDRow, error) {
	return memoized(r.memo, func(m *readMemo) map[sql.NullString][]GetTripsByBlockIDRow { return m.tripsByBlockID }, blockID,
		func() ([]GetTripsByBlockIDRow, error) { return clipped(r.queries.GetTripsByBlockID(ctx, blockID)) })
}

// GetStopTimesForTrip is Queries.GetStopTimesForTrip, memoized.
func (r MemoReader) GetStopTimesForTrip(ctx context.Context, tripID string) ([]StopTime, error) {
	return memoized(r.memo, func(m *readMemo) map[string][]StopTime { return m.stopTimesByTripID }, tripID,
		func() ([]StopTime, error) { return clipped(r.queries.GetStopTimesForTrip(ctx, tripID)) })
}

// GetShapePointsByTripID is Queries.GetShapePointsByTripID, memoized.
func (r MemoReader) GetShapePointsByTripID(ctx context.Context, id string) ([]GetShapePointsByTripIDRow, error) {
	return memoized(r.memo, func(m *readMemo) map[string][]GetShapePointsByTripIDRow { return m.shapePointsByTrip }, id,
		func() ([]GetShapePointsByTripIDRow, error) { return clipped(r.queries.GetShapePointsByTripID(ctx, id)) })
}

// GetFrequenciesForTrip is Queries.GetFrequenciesForTrip, memoized.
func (r MemoReader) GetFrequenciesForTrip(ctx context.Context, tripID string) ([]Frequency, error) {
	return memoized(r.memo, func(m *readMemo) map[string][]Frequency { return m.frequenciesByTrip }, tripID,
		func() ([]Frequency, error) { return clipped(r.queries.GetFrequenciesForTrip(ctx, tripID)) })
}

// GetBlockTripSequence is Queries.GetBlockTripSequence, memoized by trip ID,
// block ID, and canonicalized active service ID set.
func (r MemoReader) GetBlockTripSequence(ctx context.Context, arg GetBlockTripSequenceParams) (int64, error) {
	key := makeBlockTripSequenceKey(arg)
	return memoized(r.memo, func(m *readMemo) map[blockTripSequenceKey]int64 { return m.blockTripSequence }, key,
		func() (int64, error) { return r.queries.GetBlockTripSequence(ctx, arg) })
}

func makeBlockTripSequenceKey(arg GetBlockTripSequenceParams) blockTripSequenceKey {
	if len(arg.ServiceIds) <= 1 {
		return blockTripSequenceKey{
			tripID:     arg.TripID,
			blockID:    arg.BlockID,
			serviceIDs: strings.Join(arg.ServiceIds, "\x00"),
		}
	}
	sorted := slices.Clone(arg.ServiceIds)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	return blockTripSequenceKey{
		tripID:     arg.TripID,
		blockID:    arg.BlockID,
		serviceIDs: strings.Join(sorted, "\x00"),
	}
}

// clipped drops a query result's spare capacity, so a caller appending to a
// shared slice copies it instead of writing into memory another caller holds.
func clipped[T any](rows []T, err error) ([]T, error) {
	return slices.Clip(rows), err
}
