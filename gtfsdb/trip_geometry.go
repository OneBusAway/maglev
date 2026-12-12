package gtfsdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/geometry"
	"maglev.onebusaway.org/internal/logging"
)

const (
	// Batch sizes kept well below SQLite's bind variable limit (32766 in modern
	// SQLite, 999 in older builds).
	geometryShapeDistBatchSize = 250 // 3 params/row = 750
	geometryTripBatchSize      = 120 // 7 params/row = 840
	geometryStopDistBatchSize  = 250 // 3 params/row = 750
	geometryTripReadBatchSize  = 500
)

type shapeDerivedDistanceRow struct {
	shapeID             string
	shapePtSequence     int64
	cumulativeDistanceM float64
}

type tripGeometryRow struct {
	tripID         string
	totalDistanceM float64
	hasShape       int64
	shapeStartLat  sql.NullFloat64
	shapeStartLon  sql.NullFloat64
	shapeEndLat    sql.NullFloat64
	shapeEndLon    sql.NullFloat64
}

type tripStopDistanceRow struct {
	tripID             string
	stopSequence       int64
	distanceAlongTripM float64
}

type shapePointWithSeq struct {
	seq int64
	pt  gtfs.ShapePoint
}

type tripStopRef struct {
	stopSequence int64
	stopID       string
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

	shapeDistBuf := make([]shapeDerivedDistanceRow, 0, geometryShapeDistBatchSize)
	tripGeomBuf := make([]tripGeometryRow, 0, geometryTripBatchSize)
	stopDistBuf := make([]tripStopDistanceRow, 0, geometryStopDistBatchSize)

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
			shapeDistBuf = append(shapeDistBuf, shapeDerivedDistanceRow{
				shapeID:             shapeID,
				shapePtSequence:     sp.seq,
				cumulativeDistanceM: cumDist[i],
			})
			if len(shapeDistBuf) >= geometryShapeDistBatchSize {
				if err := flushShapeDerivedDistances(ctx, tx, shapeDistBuf); err != nil {
					return err
				}
				shapeDistBuf = shapeDistBuf[:0]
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
			stopTimesByTrip, err := loadTripStopRefsTx(ctx, tx, batchIDs)
			if err != nil {
				return fmt.Errorf("error loading stop times for shape %q: %w", shapeID, err)
			}

			for _, tripID := range batchIDs {
				tripGeomBuf = append(tripGeomBuf, tripGeometryRow{
					tripID:         tripID,
					totalDistanceM: totalDist,
					hasShape:       1,
					shapeStartLat:  sql.NullFloat64{Float64: endpoints.startLat, Valid: true},
					shapeStartLon:  sql.NullFloat64{Float64: endpoints.startLon, Valid: true},
					shapeEndLat:    sql.NullFloat64{Float64: endpoints.endLat, Valid: true},
					shapeEndLon:    sql.NullFloat64{Float64: endpoints.endLon, Valid: true},
				})
				if len(tripGeomBuf) >= geometryTripBatchSize {
					if err := flushTripGeometries(ctx, tx, tripGeomBuf); err != nil {
						return err
					}
					tripGeomBuf = tripGeomBuf[:0]
				}

				refs := stopTimesByTrip[tripID]
				if len(refs) == 0 {
					continue
				}
				stopIDs := make([]string, len(refs))
				for i, r := range refs {
					stopIDs[i] = r.stopID
				}
				patternKey := strings.Join(stopIDs, "\x00")
				distances, ok := patternCache[patternKey]
				if !ok {
					distances = geometry.ProjectStopsInSequence(stopIDs, stopCoords, points, cumDist)
					patternCache[patternKey] = distances
				}

				for i, r := range refs {
					stopDistBuf = append(stopDistBuf, tripStopDistanceRow{
						tripID:             tripID,
						stopSequence:       r.stopSequence,
						distanceAlongTripM: distances[i],
					})
					if len(stopDistBuf) >= geometryStopDistBatchSize {
						if err := flushTripStopDistances(ctx, tx, stopDistBuf); err != nil {
							return err
						}
						stopDistBuf = stopDistBuf[:0]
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
		stopTimesByTrip, err := loadTripStopRefsTx(ctx, tx, batchIDs)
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
					stopIDs[i] = r.stopID
				}
				distances, totalDist = geometry.HaversineStopDistances(stopIDs, stopCoords)
			}

			row := tripGeometryRow{
				tripID:         tripID,
				totalDistanceM: totalDist,
				hasShape:       0,
			}
			if shapeID, ok := tripShapeByID[tripID]; ok {
				if ep, hasEP := singlePointShapes[shapeID]; hasEP {
					row.shapeStartLat = sql.NullFloat64{Float64: ep.startLat, Valid: true}
					row.shapeStartLon = sql.NullFloat64{Float64: ep.startLon, Valid: true}
					row.shapeEndLat = sql.NullFloat64{Float64: ep.endLat, Valid: true}
					row.shapeEndLon = sql.NullFloat64{Float64: ep.endLon, Valid: true}
				}
			}

			tripGeomBuf = append(tripGeomBuf, row)
			if len(tripGeomBuf) >= geometryTripBatchSize {
				if err := flushTripGeometries(ctx, tx, tripGeomBuf); err != nil {
					return err
				}
				tripGeomBuf = tripGeomBuf[:0]
			}

			for i, r := range refs {
				stopDistBuf = append(stopDistBuf, tripStopDistanceRow{
					tripID:             tripID,
					stopSequence:       r.stopSequence,
					distanceAlongTripM: distances[i],
				})
				if len(stopDistBuf) >= geometryStopDistBatchSize {
					if err := flushTripStopDistances(ctx, tx, stopDistBuf); err != nil {
						return err
					}
					stopDistBuf = stopDistBuf[:0]
				}
			}
		}
	}

	if err := flushShapeDerivedDistances(ctx, tx, shapeDistBuf); err != nil {
		return err
	}
	if err := flushTripGeometries(ctx, tx, tripGeomBuf); err != nil {
		return err
	}
	if err := flushTripStopDistances(ctx, tx, stopDistBuf); err != nil {
		return err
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

func loadTripStopRefsTx(ctx context.Context, tx *sql.Tx, tripIDs []string) (map[string][]tripStopRef, error) {
	if len(tripIDs) == 0 {
		return nil, nil
	}
	var b strings.Builder
	b.WriteString(`SELECT trip_id, stop_sequence, stop_id FROM stop_times WHERE trip_id IN (`)
	args := make([]any, len(tripIDs))
	for i, id := range tripIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args[i] = id
	}
	b.WriteString(`) ORDER BY trip_id ASC, stop_sequence ASC`)

	rows, err := tx.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	byTrip := make(map[string][]tripStopRef, len(tripIDs))
	for rows.Next() {
		var tripID, stopID string
		var seq int64
		if err := rows.Scan(&tripID, &seq, &stopID); err != nil {
			return nil, err
		}
		byTrip[tripID] = append(byTrip[tripID], tripStopRef{stopSequence: seq, stopID: stopID})
	}
	return byTrip, rows.Err()
}

func flushShapeDerivedDistances(ctx context.Context, tx *sql.Tx, rows []shapeDerivedDistanceRow) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`INSERT INTO shape_derived_distances (shape_id, shape_pt_sequence, cumulative_distance_m) VALUES `)
	args := make([]any, 0, len(rows)*3)
	for i, r := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?)`)
		args = append(args, r.shapeID, r.shapePtSequence, r.cumulativeDistanceM)
	}
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return fmt.Errorf("error inserting shape_derived_distances: %w", err)
	}
	return nil
}

func flushTripGeometries(ctx context.Context, tx *sql.Tx, rows []tripGeometryRow) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`INSERT INTO trip_geometry (trip_id, total_distance_m, has_shape, shape_start_lat, shape_start_lon, shape_end_lat, shape_end_lon) VALUES `)
	args := make([]any, 0, len(rows)*7)
	for i, r := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?,?,?,?,?)`)
		args = append(args, r.tripID, r.totalDistanceM, r.hasShape, r.shapeStartLat, r.shapeStartLon, r.shapeEndLat, r.shapeEndLon)
	}
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return fmt.Errorf("error inserting trip_geometry: %w", err)
	}
	return nil
}

func flushTripStopDistances(ctx context.Context, tx *sql.Tx, rows []tripStopDistanceRow) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`INSERT INTO trip_stop_distances (trip_id, stop_sequence, distance_along_trip_m) VALUES `)
	args := make([]any, 0, len(rows)*3)
	for i, r := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?)`)
		args = append(args, r.tripID, r.stopSequence, r.distanceAlongTripM)
	}
	if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
		return fmt.Errorf("error inserting trip_stop_distances: %w", err)
	}
	return nil
}
