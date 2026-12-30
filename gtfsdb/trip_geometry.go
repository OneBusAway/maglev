package gtfsdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/geometry"
	"maglev.onebusaway.org/internal/logging"
)

// geometryTripReadBatchSize is how many trips' stop times the builder reads
// in one query.
const geometryTripReadBatchSize = 500

// shapeDerivedDistanceInsert inserts shape_derived_distances rows for the
// trip geometry builder.
var shapeDerivedDistanceInsert = batchInsert[CreateShapeDerivedDistanceParams]{
	table:   "shape_derived_distances",
	columns: []string{"shape_id", "shape_pt_sequence", "cumulative_distance_m"},
	appendArgs: func(args []any, r CreateShapeDerivedDistanceParams) []any {
		return append(args, r.ShapeID, r.ShapePtSequence, r.CumulativeDistanceM)
	},
	progressInterval: 100_000,
}

// tripGeometryInsert inserts trip_geometry rows for the trip geometry builder.
var tripGeometryInsert = batchInsert[CreateTripGeometryParams]{
	table: "trip_geometry",
	columns: []string{"trip_id", "total_distance_m", "has_shape",
		"shape_start_lat", "shape_start_lon", "shape_end_lat", "shape_end_lon"},
	appendArgs: func(args []any, r CreateTripGeometryParams) []any {
		return append(args, r.TripID, r.TotalDistanceM, r.HasShape,
			r.ShapeStartLat, r.ShapeStartLon, r.ShapeEndLat, r.ShapeEndLon)
	},
	progressInterval: 25_000,
}

// tripStopDistanceInsert inserts trip_stop_distances rows for the trip
// geometry builder.
var tripStopDistanceInsert = batchInsert[CreateTripStopDistanceParams]{
	table:   "trip_stop_distances",
	columns: []string{"trip_id", "stop_sequence", "distance_along_trip_m"},
	appendArgs: func(args []any, r CreateTripStopDistanceParams) []any {
		return append(args, r.TripID, r.StopSequence, r.DistanceAlongTripM)
	},
	progressInterval: 100_000,
}

// shapeEndpoints holds the first and last point of a shape, which the block
// snapshot uses to measure the gap between consecutive trips.
type shapeEndpoints struct {
	startLat, startLon, endLat, endLon sql.NullFloat64
}

func endpointsOf(points []gtfs.ShapePoint) shapeEndpoints {
	first, last := points[0], points[len(points)-1]
	return shapeEndpoints{
		startLat: sql.NullFloat64{Float64: first.Latitude, Valid: true},
		startLon: sql.NullFloat64{Float64: first.Longitude, Valid: true},
		endLat:   sql.NullFloat64{Float64: last.Latitude, Valid: true},
		endLon:   sql.NullFloat64{Float64: last.Longitude, Valid: true},
	}
}

// tripGeometryBuilder derives shape_derived_distances, trip_geometry and
// trip_stop_distances from the static tables in one transaction. It writes
// each table through its own batchWriter, so it holds one batch per table plus
// the shape and stop times it is working on.
type tripGeometryBuilder struct {
	q          *Queries
	stopCoords map[string]geometry.StopCoord

	shapeDistances *batchWriter[CreateShapeDerivedDistanceParams]
	tripGeometries *batchWriter[CreateTripGeometryParams]
	stopDistances  *batchWriter[CreateTripStopDistanceParams]

	// shapelessTrips collects trips that get haversine distances between
	// stops: no shape_id, a shape_id missing from shapes, or a shape with
	// one distinct point.
	shapelessTrips []string
	// shapelessEndpoints holds the endpoints of the 1-point shapes, by trip.
	shapelessEndpoints map[string]shapeEndpoints
}

// buildTripGeometry derives and persists shape_derived_distances, trip_geometry
// and trip_stop_distances inside tx using the shared geometry algorithms. It
// processes one shape at a time and projects each distinct stop pattern on a
// shape once, to bound import time and peak memory on large feeds.
func (c *Client) buildTripGeometry(ctx context.Context, tx *sql.Tx) error {
	q := c.Queries.WithTx(tx)
	if err := clearTripGeometryTables(ctx, q); err != nil {
		return err
	}
	b, err := c.newTripGeometryBuilder(ctx, tx, q)
	if err != nil {
		return err
	}
	defer b.close()

	tripsByShape, err := b.groupTripsByShape(ctx)
	if err != nil {
		return err
	}
	shapeIDs, err := q.ListShapeIDs(ctx)
	if err != nil {
		return fmt.Errorf("error loading distinct shape IDs: %w", err)
	}
	for _, shapeID := range shapeIDs {
		if err := b.addShape(ctx, shapeID, tripsByShape[shapeID]); err != nil {
			return err
		}
		delete(tripsByShape, shapeID)
	}
	// The trips left reference a shape_id that has no points.
	for _, shapeID := range slices.Sorted(maps.Keys(tripsByShape)) {
		b.shapelessTrips = append(b.shapelessTrips, tripsByShape[shapeID]...)
	}
	if err := b.addShapelessTrips(ctx); err != nil {
		return err
	}
	return b.finish(ctx, len(shapeIDs))
}

// clearTripGeometryTables deletes every row the trip geometry builder derives.
func clearTripGeometryTables(ctx context.Context, q *Queries) error {
	if err := q.ClearTripStopDistances(ctx); err != nil {
		return fmt.Errorf("error clearing trip_stop_distances: %w", err)
	}
	if err := q.ClearTripGeometry(ctx); err != nil {
		return fmt.Errorf("error clearing trip_geometry: %w", err)
	}
	if err := q.ClearShapeDerivedDistances(ctx); err != nil {
		return fmt.Errorf("error clearing shape_derived_distances: %w", err)
	}
	return nil
}

func (c *Client) newTripGeometryBuilder(ctx context.Context, tx *sql.Tx, q *Queries) (*tripGeometryBuilder, error) {
	stops, err := q.ListStopCoordinates(ctx)
	if err != nil {
		return nil, fmt.Errorf("error loading stop coordinates: %w", err)
	}
	b := &tripGeometryBuilder{
		q:                  q,
		stopCoords:         make(map[string]geometry.StopCoord, len(stops)),
		shapelessEndpoints: make(map[string]shapeEndpoints),
	}
	for _, s := range stops {
		b.stopCoords[s.ID] = geometry.StopCoord{Lat: s.Lat, Lon: s.Lon}
	}
	// newBatchWriter fails only for a batch size below 1, which SafeBatchSize
	// never returns for these column counts.
	if b.shapeDistances, err = newBatchWriter(tx, c.config.SafeBatchSize(len(shapeDerivedDistanceInsert.columns)), shapeDerivedDistanceInsert); err != nil {
		return nil, err
	}
	if b.tripGeometries, err = newBatchWriter(tx, c.config.SafeBatchSize(len(tripGeometryInsert.columns)), tripGeometryInsert); err != nil {
		return nil, err
	}
	if b.stopDistances, err = newBatchWriter(tx, c.config.SafeBatchSize(len(tripStopDistanceInsert.columns)), tripStopDistanceInsert); err != nil {
		return nil, err
	}
	return b, nil
}

// groupTripsByShape returns trip IDs by shape_id. Trips without a shape_id go
// to b.shapelessTrips.
func (b *tripGeometryBuilder) groupTripsByShape(ctx context.Context) (map[string][]string, error) {
	trips, err := b.q.ListTripShapeIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("error loading trips for geometry derivation: %w", err)
	}
	tripsByShape := make(map[string][]string)
	for _, t := range trips {
		if t.ShapeID.Valid && t.ShapeID.String != "" {
			tripsByShape[t.ShapeID.String] = append(tripsByShape[t.ShapeID.String], t.ID)
		} else {
			b.shapelessTrips = append(b.shapelessTrips, t.ID)
		}
	}
	return tripsByShape, nil
}

// addShape writes the shape's cumulative distances and the geometry of the
// trips that use it. Trips on a shape with one distinct point go to
// b.shapelessTrips, because a single point has no segments to project stops onto.
func (b *tripGeometryBuilder) addShape(ctx context.Context, shapeID string, tripIDs []string) error {
	rows, err := b.q.GetShapeByID(ctx, shapeID)
	if err != nil {
		return fmt.Errorf("error loading shape %q: %w", shapeID, err)
	}
	if len(rows) == 0 {
		return nil
	}
	// Project onto the distinct points, as the request path does. A repeated
	// point keeps its row, with the distance of the point it repeats.
	points := make([]gtfs.ShapePoint, 0, len(rows))
	pointOfRow := make([]int, len(rows))
	for i, r := range rows {
		points = geometry.AppendDistinctShapePoint(points, r.Lat, r.Lon)
		pointOfRow[i] = len(points) - 1
	}
	cumulative := geometry.PreCalculateCumulativeDistances(points)
	for i, r := range rows {
		if err := b.shapeDistances.add(ctx, CreateShapeDerivedDistanceParams{
			ShapeID: shapeID, ShapePtSequence: r.ShapePtSequence, CumulativeDistanceM: cumulative[pointOfRow[i]],
		}); err != nil {
			return err
		}
	}

	if len(points) < 2 {
		endpoints := endpointsOf(points)
		for _, tripID := range tripIDs {
			b.shapelessEndpoints[tripID] = endpoints
		}
		b.shapelessTrips = append(b.shapelessTrips, tripIDs...)
		return nil
	}
	return b.addShapedTrips(ctx, tripIDs, points, cumulative)
}

// addShapedTrips writes the geometry of trips on a shape with at least two
// points, projecting each trip's stops onto the shape.
func (b *tripGeometryBuilder) addShapedTrips(ctx context.Context, tripIDs []string, points []gtfs.ShapePoint, cumulative []float64) error {
	endpoints := endpointsOf(points)
	totalDistance := cumulative[len(cumulative)-1]
	projections := make(map[string][]float64)
	return b.forEachTripStops(ctx, tripIDs, func(tripID string, stops []GetBlockStopTimesForTripIDsRow) error {
		if err := b.addTripGeometry(ctx, tripID, totalDistance, true, endpoints); err != nil {
			return err
		}
		if len(stops) == 0 {
			return nil
		}
		stopIDs := stopIDsOfRows(stops)
		key := encodeStopPatternKey(stopIDs)
		distances, ok := projections[key]
		if !ok {
			distances = geometry.ProjectStopsInSequence(stopIDs, b.stopCoords, points, cumulative)
			projections[key] = distances
		}
		return b.addStopDistances(ctx, tripID, stops, distances)
	})
}

// addShapelessTrips writes the geometry of b.shapelessTrips from the haversine
// distances between their stops.
func (b *tripGeometryBuilder) addShapelessTrips(ctx context.Context) error {
	return b.forEachTripStops(ctx, b.shapelessTrips, func(tripID string, stops []GetBlockStopTimesForTripIDsRow) error {
		distances, totalDistance := geometry.HaversineStopDistances(stopIDsOfRows(stops), b.stopCoords)
		if err := b.addTripGeometry(ctx, tripID, totalDistance, false, b.shapelessEndpoints[tripID]); err != nil {
			return err
		}
		return b.addStopDistances(ctx, tripID, stops, distances)
	})
}

// forEachTripStops calls fn for each trip in tripIDs, in order, with the
// trip's stop times ordered by stop_sequence. It reads the stop times in
// batches of geometryTripReadBatchSize trips.
func (b *tripGeometryBuilder) forEachTripStops(
	ctx context.Context,
	tripIDs []string,
	fn func(tripID string, stops []GetBlockStopTimesForTripIDsRow) error,
) error {
	for batch := range slices.Chunk(tripIDs, geometryTripReadBatchSize) {
		rows, err := b.q.GetBlockStopTimesForTripIDs(ctx, batch)
		if err != nil {
			return fmt.Errorf("error loading stop times for trip geometry: %w", err)
		}
		stopsByTrip := make(map[string][]GetBlockStopTimesForTripIDsRow, len(batch))
		for _, r := range rows {
			stopsByTrip[r.TripID] = append(stopsByTrip[r.TripID], r)
		}
		for _, tripID := range batch {
			if err := fn(tripID, stopsByTrip[tripID]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *tripGeometryBuilder) addTripGeometry(ctx context.Context, tripID string, totalDistance float64, hasShape bool, endpoints shapeEndpoints) error {
	var hasShapeValue int64
	if hasShape {
		hasShapeValue = 1
	}
	return b.tripGeometries.add(ctx, CreateTripGeometryParams{
		TripID:         tripID,
		TotalDistanceM: totalDistance,
		HasShape:       hasShapeValue,
		ShapeStartLat:  endpoints.startLat,
		ShapeStartLon:  endpoints.startLon,
		ShapeEndLat:    endpoints.endLat,
		ShapeEndLon:    endpoints.endLon,
	})
}

func (b *tripGeometryBuilder) addStopDistances(ctx context.Context, tripID string, stops []GetBlockStopTimesForTripIDsRow, distances []float64) error {
	for i, st := range stops {
		if err := b.stopDistances.add(ctx, CreateTripStopDistanceParams{
			TripID: tripID, StopSequence: st.StopSequence, DistanceAlongTripM: distances[i],
		}); err != nil {
			return err
		}
	}
	return nil
}

// finish inserts the last partial batch of each table and logs the counts.
func (b *tripGeometryBuilder) finish(ctx context.Context, shapes int) error {
	shapePoints, err := b.shapeDistances.finish(ctx)
	if err != nil {
		return err
	}
	trips, err := b.tripGeometries.finish(ctx)
	if err != nil {
		return err
	}
	stopDistances, err := b.stopDistances.finish(ctx)
	if err != nil {
		return err
	}
	logging.LogOperation(slog.Default().With(slog.String("component", "trip_geometry_builder")), "trip_geometry_built",
		slog.Int("shapes", shapes),
		slog.Int("shape_points", shapePoints),
		slog.Int("trips", trips),
		slog.Int("shapeless_trips", len(b.shapelessTrips)),
		slog.Int("stop_distances", stopDistances))
	return nil
}

func (b *tripGeometryBuilder) close() {
	b.shapeDistances.close()
	b.tripGeometries.close()
	b.stopDistances.close()
}

func stopIDsOfRows(rows []GetBlockStopTimesForTripIDsRow) []string {
	stopIDs := make([]string, len(rows))
	for i, r := range rows {
		stopIDs[i] = r.StopID
	}
	return stopIDs
}

// encodeStopPatternKey builds an injective, length-prefixed key for an ordered
// slice of stop IDs so embedded delimiters or NUL bytes cannot cause collisions.
func encodeStopPatternKey(stopIDs []string) string {
	var b strings.Builder
	for _, id := range stopIDs {
		b.WriteString(strconv.Itoa(len(id)))
		b.WriteByte(':')
		b.WriteString(id)
		b.WriteByte('|')
	}
	return b.String()
}
