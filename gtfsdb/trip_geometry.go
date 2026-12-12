package gtfsdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/geometry"
	"maglev.onebusaway.org/internal/logging"
)

const geometryTripReadBatchSize = 500

type shapePointWithSeq struct {
	seq int64
	pt  gtfs.ShapePoint
}

type shapeEndpointCoords struct {
	startLat float64
	startLon float64
	endLat   float64
	endLon   float64
}

// buildTripGeometry derives and persists shape_derived_distances, trip_geometry,
// and trip_stop_distances inside tx using the shared geometry algorithms.
// Shapes are processed one shape_id at a time and stop projections are
// deduplicated per (shape_id, ordered stop pattern) to keep import time and
// peak memory bounded on large feeds.
func (c *Client) buildTripGeometry(ctx context.Context, tx *sql.Tx) error {
	logger := slog.Default().With(slog.String("component", "trip_geometry_builder"))

	q := c.Queries.WithTx(tx)
	if err := q.ClearTripStopDistances(ctx); err != nil {
		return fmt.Errorf("error clearing trip_stop_distances: %w", err)
	}
	if err := q.ClearTripGeometry(ctx); err != nil {
		return fmt.Errorf("error clearing trip_geometry: %w", err)
	}
	if err := q.ClearShapeDerivedDistances(ctx); err != nil {
		return fmt.Errorf("error clearing shape_derived_distances: %w", err)
	}

	stopCoords, err := loadStopCoordsTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("error loading stop coordinates: %w", err)
	}

	tripsByShape, shapelessTrips, err := loadTripShapeGroupsTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("error loading trips for geometry derivation: %w", err)
	}

	shapeIDs, err := loadDistinctShapeIDsTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("error loading distinct shape IDs: %w", err)
	}

	shapeDistStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO shape_derived_distances (shape_id, shape_pt_sequence, cumulative_distance_m) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("error preparing shape_derived_distances insert: %w", err)
	}
	defer func() { _ = shapeDistStmt.Close() }()

	tripGeomStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO trip_geometry (trip_id, total_distance_m, has_shape, shape_start_lat, shape_start_lon, shape_end_lat, shape_end_lon) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("error preparing trip_geometry insert: %w", err)
	}
	defer func() { _ = tripGeomStmt.Close() }()

	stopDistStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO trip_stop_distances (trip_id, stop_sequence, distance_along_trip_m) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("error preparing trip_stop_distances insert: %w", err)
	}
	defer func() { _ = stopDistStmt.Close() }()

	singlePointShapes := make(map[string]shapeEndpointCoords)
	knownShapes := make(map[string]struct{}, len(shapeIDs))

	for _, shapeID := range shapeIDs {
		knownShapes[shapeID] = struct{}{}

		seqPoints, err := loadShapePointsTx(ctx, tx, shapeID)
		if err != nil {
			return fmt.Errorf("error loading shape %q: %w", shapeID, err)
		}
		if len(seqPoints) == 0 {
			continue
		}

		points := make([]gtfs.ShapePoint, len(seqPoints))
		for i, sp := range seqPoints {
			points[i] = sp.pt
		}
		cumDist := geometry.PreCalculateCumulativeDistances(points)

		for i, sp := range seqPoints {
			if _, err := shapeDistStmt.ExecContext(ctx, shapeID, sp.seq, cumDist[i]); err != nil {
				return fmt.Errorf("error inserting shape_derived_distances: %w", err)
			}
		}

		tripIDs := tripsByShape[shapeID]
		if len(tripIDs) == 0 {
			continue
		}

		endpoints := shapeEndpointCoords{
			startLat: points[0].Latitude,
			startLon: points[0].Longitude,
			endLat:   points[len(points)-1].Latitude,
			endLon:   points[len(points)-1].Longitude,
		}

		if len(points) < 2 {
			// A 1-point shape cannot be projected onto segments; trips fall back
			// to haversine while still preserving shape endpoints for gap calc.
			singlePointShapes[shapeID] = endpoints
			shapelessTrips = append(shapelessTrips, tripIDs...)
			continue
		}

		totalDist := cumDist[len(cumDist)-1]
		patternCache := make(map[string][]float64)

		for start := 0; start < len(tripIDs); start += geometryTripReadBatchSize {
			batchIDs := tripIDs[start:min(start+geometryTripReadBatchSize, len(tripIDs))]
			stopTimesByTrip, err := loadTripStopRefsTx(ctx, q, batchIDs)
			if err != nil {
				return fmt.Errorf("error loading stop times for shape %q: %w", shapeID, err)
			}

			for _, tripID := range batchIDs {
				if _, err := tripGeomStmt.ExecContext(ctx,
					tripID, totalDist, 1,
					sql.NullFloat64{Float64: endpoints.startLat, Valid: true},
					sql.NullFloat64{Float64: endpoints.startLon, Valid: true},
					sql.NullFloat64{Float64: endpoints.endLat, Valid: true},
					sql.NullFloat64{Float64: endpoints.endLon, Valid: true},
				); err != nil {
					return fmt.Errorf("error inserting trip_geometry: %w", err)
				}

				refs := stopTimesByTrip[tripID]
				if len(refs) == 0 {
					continue
				}
				stopIDs := make([]string, len(refs))
				for i, r := range refs {
					stopIDs[i] = r.StopID
				}
				patternKey := encodeStopPatternKey(stopIDs)
				distances, ok := patternCache[patternKey]
				if !ok {
					distances = geometry.ProjectStopsInSequence(stopIDs, stopCoords, points, cumDist)
					patternCache[patternKey] = distances
				}

				for i, r := range refs {
					if _, err := stopDistStmt.ExecContext(ctx, tripID, r.StopSequence, distances[i]); err != nil {
						return fmt.Errorf("error inserting trip_stop_distances: %w", err)
					}
				}
			}
		}
	}

	// Any trip whose shape_id did not exist in the shapes table falls back to
	// shapeless haversine distances.
	tripShapeByID := make(map[string]string)
	for shapeID, tripIDs := range tripsByShape {
		if _, exists := knownShapes[shapeID]; !exists {
			shapelessTrips = append(shapelessTrips, tripIDs...)
		} else if _, isSingle := singlePointShapes[shapeID]; isSingle {
			for _, id := range tripIDs {
				tripShapeByID[id] = shapeID
			}
		}
	}

	for start := 0; start < len(shapelessTrips); start += geometryTripReadBatchSize {
		batchIDs := shapelessTrips[start:min(start+geometryTripReadBatchSize, len(shapelessTrips))]
		stopTimesByTrip, err := loadTripStopRefsTx(ctx, q, batchIDs)
		if err != nil {
			return fmt.Errorf("error loading stop times for shapeless trips: %w", err)
		}

		for _, tripID := range batchIDs {
			refs := stopTimesByTrip[tripID]
			var distances []float64
			var totalDist float64
			if len(refs) > 0 {
				stopIDs := make([]string, len(refs))
				for i, r := range refs {
					stopIDs[i] = r.StopID
				}
				distances, totalDist = geometry.HaversineStopDistances(stopIDs, stopCoords)
			}

			var startLat, startLon, endLat, endLon sql.NullFloat64
			if shapeID, ok := tripShapeByID[tripID]; ok {
				if ep, hasEP := singlePointShapes[shapeID]; hasEP {
					startLat = sql.NullFloat64{Float64: ep.startLat, Valid: true}
					startLon = sql.NullFloat64{Float64: ep.startLon, Valid: true}
					endLat = sql.NullFloat64{Float64: ep.endLat, Valid: true}
					endLon = sql.NullFloat64{Float64: ep.endLon, Valid: true}
				}
			}

			if _, err := tripGeomStmt.ExecContext(ctx, tripID, totalDist, 0, startLat, startLon, endLat, endLon); err != nil {
				return fmt.Errorf("error inserting trip_geometry: %w", err)
			}

			for i, r := range refs {
				if _, err := stopDistStmt.ExecContext(ctx, tripID, r.StopSequence, distances[i]); err != nil {
					return fmt.Errorf("error inserting trip_stop_distances: %w", err)
				}
			}
		}
	}

	logging.LogOperation(logger, "trip_geometry_built",
		slog.Int("shapes", len(shapeIDs)),
		slog.Int("shapeless_trips", len(shapelessTrips)))
	return nil
}

func loadStopCoordsTx(ctx context.Context, tx *sql.Tx) (map[string]geometry.StopCoord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, lat, lon FROM stops`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	coords := make(map[string]geometry.StopCoord)
	for rows.Next() {
		var id string
		var lat, lon float64
		if err := rows.Scan(&id, &lat, &lon); err != nil {
			return nil, err
		}
		coords[id] = geometry.StopCoord{Lat: lat, Lon: lon}
	}
	return coords, rows.Err()
}

func loadTripShapeGroupsTx(ctx context.Context, tx *sql.Tx) (map[string][]string, []string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, shape_id FROM trips ORDER BY id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	tripsByShape := make(map[string][]string)
	var shapeless []string
	for rows.Next() {
		var tripID string
		var shapeID sql.NullString
		if err := rows.Scan(&tripID, &shapeID); err != nil {
			return nil, nil, err
		}
		if shapeID.Valid && shapeID.String != "" {
			tripsByShape[shapeID.String] = append(tripsByShape[shapeID.String], tripID)
		} else {
			shapeless = append(shapeless, tripID)
		}
	}
	return tripsByShape, shapeless, rows.Err()
}

func loadDistinctShapeIDsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT shape_id FROM shapes ORDER BY shape_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var shapeIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		shapeIDs = append(shapeIDs, id)
	}
	return shapeIDs, rows.Err()
}

func loadShapePointsTx(ctx context.Context, tx *sql.Tx, shapeID string) ([]shapePointWithSeq, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT shape_pt_sequence, lat, lon FROM shapes WHERE shape_id = ? ORDER BY shape_pt_sequence ASC`,
		shapeID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var pts []shapePointWithSeq
	for rows.Next() {
		var seq int64
		var lat, lon float64
		if err := rows.Scan(&seq, &lat, &lon); err != nil {
			return nil, err
		}
		pts = append(pts, shapePointWithSeq{
			seq: seq,
			pt:  gtfs.ShapePoint{Latitude: lat, Longitude: lon},
		})
	}
	return pts, rows.Err()
}

func loadTripStopRefsTx(ctx context.Context, q *Queries, tripIDs []string) (map[string][]GetBlockStopTimesForTripIDsRow, error) {
	if len(tripIDs) == 0 {
		return nil, nil
	}
	rows, err := q.GetBlockStopTimesForTripIDs(ctx, tripIDs)
	if err != nil {
		return nil, err
	}
	byTrip := make(map[string][]GetBlockStopTimesForTripIDsRow, len(tripIDs))
	for _, r := range rows {
		byTrip[r.TripID] = append(byTrip[r.TripID], r)
	}
	return byTrip, nil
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
