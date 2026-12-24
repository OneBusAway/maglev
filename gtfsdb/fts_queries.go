package gtfsdb

// Hand-written FTS5 query implementations.
// sqlc cannot handle queries that use FTS5-specific syntax (MATCH operator,
// bm25() function), so these are maintained manually instead of in query.sql.
//
// IMPORTANT: If the 'routes', 'stops', 'stop_agencies', 'routes_fts', or 'stops_fts' table schemas change,
// the SQL and Go types in this file must be updated manually to match.
// Running 'make models' will NOT update this file.

import (
	"context"
	"database/sql"
)

const searchRoutesByFullText = `
SELECT
    r.id,
    r.agency_id,
    r.short_name,
    r.long_name,
    r."desc",
    r.type,
    r.url,
    r.color,
    r.text_color,
    r.continuous_pickup,
    r.continuous_drop_off
FROM
    routes_fts
    JOIN routes r ON r.rowid = routes_fts.rowid
WHERE
    routes_fts MATCH ?
ORDER BY
    bm25(routes_fts),
    r.agency_id,
    r.id
LIMIT
    ?
`

type SearchRoutesByFullTextParams struct {
	Query string
	Limit int64
}

func (q *Queries) SearchRoutesByFullText(ctx context.Context, arg SearchRoutesByFullTextParams) ([]Route, error) {
	// nil stmt: FTS queries are not prepared since they're not managed by sqlc.
	rows, err := q.query(ctx, nil, searchRoutesByFullText, arg.Query, arg.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // closing is also checked explicitly below
	var items []Route
	for rows.Next() {
		var i Route
		if err := rows.Scan(
			&i.ID,
			&i.AgencyID,
			&i.ShortName,
			&i.LongName,
			&i.Desc,
			&i.Type,
			&i.Url,
			&i.Color,
			&i.TextColor,
			&i.ContinuousPickup,
			&i.ContinuousDropOff,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// searchStopsByName orders results by the combined {agency_id}_{stop_id} ID callers see
// rather than by the raw stop ID. The sort key has to be built here, before LIMIT, or the
// wrong set of stops would be truncated away.
//
// stop_agencies holds one row per (stop, agency) pair, so a stop served by more than one
// agency is resolved with MIN() to the single agency whose prefix its combined ID carries -
// otherwise the join would fan out into one result row per agency. A stop no route serves
// has no row at all and therefore no combined ID; those sort last, by raw stop ID.
const searchStopsByName = `
SELECT
    s.id,
    s.code,
    s.name,
    s.lat,
    s.lon,
    s.location_type,
    s.wheelchair_boarding,
    s.direction,
    s.parent_station,
    s.tts_stop_name,
    (
        SELECT MIN(sa.agency_id)
        FROM stop_agencies sa
        WHERE sa.stop_id = s.id
    ) AS agency_id
FROM stops s
JOIN stops_fts fts
  ON s.rowid = fts.rowid
WHERE fts.stop_name MATCH ?
  -- A stop qualifies only if some stop time permits unrestricted pick-up or
  -- drop-off (pickup_type/drop_off_type == 0), matching the legacy
  -- stopHasRevenueService predicate. Types 2 (phone agency) and 3 (coordinate
  -- with driver) are restricted and intentionally do not qualify.
  --
  -- The COALESCE exists because toNullInt64 (gtfsdb/helpers.go) persists a
  -- parsed 0 as NULL, so NULL and 0 both mean unrestricted here.
  --
  -- A stored 1 always means an explicit "not allowed" in the feed: GTFS leaves
  -- pickup_type/drop_off_type optional with an empty value of 0, and go-gtfs
  -- (OneBusAway/go-gtfs#5) parses a blank or absent column as 0, so neither
  -- can reach storage as 1.
  AND EXISTS (
      SELECT 1
      FROM stop_times st
      WHERE st.stop_id = s.id
        AND (
            COALESCE(st.pickup_type, 0) = 0
            OR COALESCE(st.drop_off_type, 0) = 0
        )
  )
  -- Exclude stops that have no serving routes or are served only by a single
  -- special-vehicle route (GTFS extended types 711-714: shuttle bus, school bus,
  -- school & public service bus, rail replacement bus). Filtering here before
  -- LIMIT ensures excluded stops do not displace valid results or trigger a
  -- false limitExceeded.
  AND (
      EXISTS (
          SELECT 1
          FROM stop_routes sr
          JOIN routes r ON sr.route_id = r.id
          WHERE sr.stop_id = s.id
            AND r.type NOT IN (711, 712, 713, 714)
      )
      OR (
          SELECT COUNT(*)
          FROM stop_routes sr
          WHERE sr.stop_id = s.id
      ) > 1
  )
ORDER BY agency_id IS NULL, agency_id || '_' || s.id, s.id
LIMIT ?
`

type SearchStopsByNameParams struct {
	SearchQuery string
	Limit       int64
}

type SearchStopsByNameRow struct {
	ID                 string
	Code               sql.NullString
	Name               sql.NullString
	Lat                float64
	Lon                float64
	LocationType       sql.NullInt64
	WheelchairBoarding sql.NullInt64
	Direction          sql.NullString
	ParentStation      sql.NullString
	TtsStopName        sql.NullString
	// AgencyID is the lowest agency ID among the routes serving the stop, and is null
	// when no route serves it.
	AgencyID sql.NullString
}

func (q *Queries) SearchStopsByName(ctx context.Context, arg SearchStopsByNameParams) ([]SearchStopsByNameRow, error) {
	// nil stmt: FTS queries are not prepared since they're not managed by sqlc.
	rows, err := q.query(ctx, nil, searchStopsByName, arg.SearchQuery, arg.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // closing is also checked explicitly below
	var items []SearchStopsByNameRow
	for rows.Next() {
		var i SearchStopsByNameRow
		if err := rows.Scan(
			&i.ID,
			&i.Code,
			&i.Name,
			&i.Lat,
			&i.Lon,
			&i.LocationType,
			&i.WheelchairBoarding,
			&i.Direction,
			&i.ParentStation,
			&i.TtsStopName,
			&i.AgencyID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
