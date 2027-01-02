-- name: GetAgency :one
SELECT
    *
FROM
    agencies
WHERE
    id = ?
LIMIT
    1;

-- name: GetAgenciesByIDs :many
SELECT
    *
FROM
    agencies
WHERE
    id IN (sqlc.slice('agency_ids'));

-- name: ListAgencies :many
SELECT
    *
FROM
    agencies
ORDER BY
    id;

-- name: ListAgencyIds :many
SELECT
    id
FROM
    agencies
ORDER BY
    id;

-- name: CreateAgency :one
INSERT
OR REPLACE INTO agencies (
    id,
    name,
    url,
    timezone,
    lang,
    phone,
    fare_url,
    email
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: CreateRoute :one
INSERT
OR REPLACE INTO routes (
    id,
    agency_id,
    short_name,
    long_name,
    desc,
    type,
    url,
    color,
    text_color,
    continuous_pickup,
    continuous_drop_off
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: CreateStop :one
INSERT
OR REPLACE INTO stops (
    id,
    code,
    name,
    desc,
    lat,
    lon,
    zone_id,
    url,
    location_type,
    timezone,
    wheelchair_boarding,
    platform_code,
    direction,
    parent_station,
    tts_stop_name
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: CreateCalendar :one
INSERT
OR REPLACE INTO calendar (
    id,
    monday,
    tuesday,
    wednesday,
    thursday,
    friday,
    saturday,
    sunday,
    start_date,
    end_date
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: CreateShape :one
INSERT
OR REPLACE INTO shapes (shape_id, lat, lon, shape_pt_sequence, shape_dist_traveled)
VALUES
    (?, ?, ?, ?, ?) RETURNING *;

-- name: CreateStopTime :one
INSERT
OR REPLACE INTO stop_times (
    trip_id,
    arrival_time,
    departure_time,
    stop_id,
    stop_sequence,
    stop_headsign,
    pickup_type,
    drop_off_type,
    shape_dist_traveled,
    timepoint
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: CreateFrequency :exec
INSERT OR IGNORE INTO frequencies (
    trip_id,
    start_time,
    end_time,
    headway_secs,
    exact_times
) VALUES (?, ?, ?, ?, ?);

-- name: GetFrequenciesForTrip :many
SELECT * FROM frequencies
WHERE trip_id = ?
ORDER BY start_time;

-- name: GetFrequenciesForTrips :many
SELECT * FROM frequencies
WHERE trip_id IN (sqlc.slice('trip_ids'))
ORDER BY trip_id, start_time;

-- name: GetFrequencyTripIDs :many
SELECT DISTINCT trip_id FROM frequencies;

-- name: CreateTrip :one
INSERT
OR REPLACE INTO trips (
    id,
    route_id,
    service_id,
    trip_headsign,
    trip_short_name,
    direction_id,
    block_id,
    shape_id,
    wheelchair_accessible,
    bikes_allowed,
    min_arrival_time,
    max_departure_time
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *;

-- name: BulkUpdateTripTimeBounds :exec
UPDATE trips
SET
    min_arrival_time   = (SELECT MIN(arrival_time)   FROM stop_times WHERE trip_id = trips.id),
    max_departure_time = (SELECT MAX(departure_time) FROM stop_times WHERE trip_id = trips.id)
WHERE min_arrival_time IS NULL OR max_departure_time IS NULL;

-- name: ClearStopAgencies :exec
-- WHERE TRUE is redundant to SQLite but keeps static analysis from reading this as an
-- accidentally unbounded DELETE. The table is a derived index and is always cleared whole.
DELETE FROM stop_agencies WHERE TRUE;

-- name: BuildStopAgencies :exec
-- Reads stop_routes, so build that first; it already holds every (stop, route) pair a
-- trip produces, which saves a second walk over stop_times.
INSERT INTO
    stop_agencies (stop_id, agency_id)
SELECT DISTINCT
    stop_routes.stop_id,
    routes.agency_id
FROM
    stop_routes
    JOIN routes ON stop_routes.route_id = routes.id;

-- name: ClearStopRoutes :exec
DELETE FROM stop_routes
WHERE
    TRUE;

-- name: BuildStopRoutes :exec
-- Joins routes so a trip whose route_id resolves to nothing contributes no pair.
INSERT INTO
    stop_routes (stop_id, route_id)
SELECT DISTINCT
    stop_times.stop_id,
    routes.id
FROM
    stop_times
    JOIN trips ON stop_times.trip_id = trips.id
    JOIN routes ON trips.route_id = routes.id;

-- name: CreateCalendarDate :one
INSERT
OR REPLACE INTO calendar_dates (service_id, date, exception_type)
VALUES
    (?, ?, ?) RETURNING *;

-- name: ListRoutes :many
SELECT
    id,
    agency_id,
    short_name,
    long_name,
    "desc",
    type,
    url,
    color,
    text_color,
    continuous_pickup,
    continuous_drop_off
FROM
    routes
ORDER BY
    agency_id,
    id;


-- name: GetRouteIDsForAgency :many
SELECT
    r.id
FROM
    routes r
    JOIN agencies a ON r.agency_id = a.id
WHERE
    a.id = ?
ORDER BY
    r.rowid;

-- name: GetRoutesForAgency :many
SELECT
    routes.id,
    routes.short_name,
    routes.long_name,
    routes."desc",
    routes.type,
    routes.url,
    routes.color,
    routes.text_color
FROM
    routes
WHERE
    routes.agency_id = ?
ORDER BY
    routes.rowid;

-- name: GetAgencyForStop :one
SELECT DISTINCT
    a.id,
    a.name,
    a.url,
    a.timezone,
    a.lang,
    a.phone,
    a.fare_url,
    a.email
FROM
    agencies a
    JOIN routes r ON a.id = r.agency_id
    JOIN trips t ON r.id = t.route_id
    JOIN stop_times st ON t.id = st.trip_id
WHERE
    st.stop_id = ?
ORDER BY
    a.id
LIMIT
    1;

-- name: GetAllStopIDs :many
SELECT
    id
FROM
    stops;

-- name: GetStopIDsForAgency :many
SELECT
    stop_id
FROM
    stop_agencies
WHERE
    agency_id = ?
ORDER BY
    stop_id;

-- name: GetTrip :one
SELECT
    *
FROM
    trips
WHERE
    id = ?;

-- name: GetRoute :one
SELECT
    *
FROM
    routes
WHERE
    id = ?;

-- name: GetStop :one
SELECT
    id,
    code,
    name,
    desc,
    lat,
    lon,
    zone_id,
    url,
    location_type,
    timezone,
    wheelchair_boarding,
    platform_code,
    direction,
    parent_station,
    tts_stop_name
FROM
    stops
WHERE
    id = ?
LIMIT
    1;

-- name: GetStopsByCode :many
-- A stop without a code is shown with its id as the code, so match the id
-- for those stops too, as Java's stop search index does.
SELECT
    id,
    code,
    name,
    desc,
    lat,
    lon,
    zone_id,
    url,
    location_type,
    timezone,
    wheelchair_boarding,
    platform_code,
    direction,
    parent_station,
    tts_stop_name
FROM
    stops
WHERE
    code = sqlc.arg(code)
    OR (COALESCE(code, '') = '' AND id = sqlc.arg(code))
ORDER BY
    id
LIMIT
    10;

-- name: GetStopForAgency :one
-- Return the stop only if it is served by any route that belongs to the specified agency.
-- We join stop_times -> trips -> routes and filter by routes.agency_id to enforce agency ownership.
SELECT DISTINCT
    stops.id,
    stops.code,
    stops.name,
    stops."desc",
    stops.lat,
    stops.lon,
    stops.zone_id,
    stops.url,
    stops.location_type,
    stops.timezone,
    stops.wheelchair_boarding,
    stops.platform_code,
    stops.direction,
    stops.tts_stop_name
FROM
    stops
    JOIN stop_times ON stops.id = stop_times.stop_id
    JOIN trips ON stop_times.trip_id = trips.id
    JOIN routes ON trips.route_id = routes.id
WHERE
    stops.id = ?
    AND routes.agency_id = ?;

-- name: ListStops :many
SELECT
    *
FROM
    stops
ORDER BY
    id;

-- name: GetActiveStops :many
SELECT DISTINCT
    s.*
FROM
    stops s
    INNER JOIN stop_times st ON s.id = st.stop_id;

-- name: GetRoutesForStop :many
-- Reads the routes stop_routes lists for the stop rather than walking its stop_times.
SELECT
    routes.id,
    routes.agency_id,
    routes.short_name,
    routes.long_name,
    routes."desc",
    routes.type,
    routes.url,
    routes.color,
    routes.text_color
FROM
    stop_routes
    JOIN routes ON stop_routes.route_id = routes.id
WHERE
    stop_routes.stop_id = ?;

-- name: GetShapeByID :many
SELECT
    *
FROM
    shapes
WHERE
    shape_id = ?
ORDER BY
    shape_pt_sequence;

-- name: ShapeHasTripForAgency :one
-- Returns 1 if a trip on one of the agency's routes uses the shape, 0 otherwise.
SELECT CAST(EXISTS (
    SELECT 1
    FROM trips t
    JOIN routes r ON r.id = t.route_id
    WHERE t.shape_id = sqlc.arg(shape_id)
      AND r.agency_id = sqlc.arg(agency_id)
) AS INTEGER) AS has_trip;

-- name: GetStopIDsForRoute :many
SELECT DISTINCT
    stop_times.stop_id
FROM
    stop_times
        JOIN trips ON stop_times.trip_id = trips.id
WHERE
    trips.route_id = ?;

-- name: GetAllTripsForRoute :many
SELECT DISTINCT *
FROM trips t
WHERE t.route_id = @route_id
ORDER BY t.direction_id, t.trip_headsign;

-- name: GetStopIDsForTrip :many
SELECT DISTINCT
    stop_times.stop_id
FROM
    stop_times
WHERE
    stop_times.trip_id = ?;

-- name: GetShapesGroupedByTripHeadSign :many
SELECT DISTINCT s.lat, s.lon, s.shape_pt_sequence
FROM shapes s
         JOIN (
    SELECT shape_id
    FROM trips
    WHERE route_id = @route_id
      AND trip_headsign = @trip_headsign
      AND shape_id IS NOT NULL
    ORDER BY id
    LIMIT 1
) t ON s.shape_id = t.shape_id
ORDER BY s.shape_pt_sequence;

-- name: GetActiveServiceIDsForDate :many
-- Written without CTEs: the CTE form cost twice as much per call and, through
-- SQLite's allocator, contended badly when many requests ran it at once.
SELECT c.id AS service_id
FROM calendar c
WHERE c.start_date <= ?1
  AND c.end_date >= ?1
  AND CASE STRFTIME('%w', SUBSTR(?1, 1, 4) || '-' || SUBSTR(?1, 5, 2) || '-' || SUBSTR(?1, 7, 2))
      WHEN '0' THEN c.sunday
      WHEN '1' THEN c.monday
      WHEN '2' THEN c.tuesday
      WHEN '3' THEN c.wednesday
      WHEN '4' THEN c.thursday
      WHEN '5' THEN c.friday
      WHEN '6' THEN c.saturday
  END = 1
  AND c.id NOT IN (
    SELECT service_id FROM calendar_dates WHERE date = ?1 AND exception_type = 2
  )
UNION
SELECT service_id FROM calendar_dates WHERE date = ?1 AND exception_type = 1;

-- name: GetTripsForRouteInActiveServiceIDs :many
SELECT DISTINCT *
FROM trips t
WHERE t.route_id = @route_id
  AND t.service_id IN (sqlc.slice(('service_ids')))
ORDER BY t.direction_id, t.trip_headsign;

-- name: GetScheduleForStop :many
SELECT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_headsign,
    t.service_id,
    t.route_id,
    t.trip_headsign,
    t.block_id,
    t.min_arrival_time,
    t.max_departure_time,
    r.id as route_id,
    r.agency_id
FROM
    stop_times st
    JOIN trips t ON st.trip_id = t.id
    JOIN routes r ON t.route_id = r.id
WHERE
    st.stop_id = ?
ORDER BY
    r.id, st.departure_time;

-- name: GetScheduleForStopOnDate :many
SELECT
    st.trip_id,
    st.stop_sequence,
    st.arrival_time,
    st.departure_time,
    st.stop_headsign,
    t.service_id,
    t.trip_headsign,
    t.block_id,
    t.min_arrival_time,
    t.max_departure_time,
    t.direction_id,
    r.id as route_id,
    r.agency_id,
    CAST((SELECT MIN(first_st.stop_sequence) FROM stop_times first_st WHERE first_st.trip_id = st.trip_id) AS INTEGER) AS min_stop_sequence,
    CAST((SELECT MAX(last_st.stop_sequence) FROM stop_times last_st WHERE last_st.trip_id = st.trip_id) AS INTEGER) AS max_stop_sequence
FROM
    stop_times st
    JOIN trips t ON st.trip_id = t.id
    JOIN routes r ON t.route_id = r.id
    LEFT JOIN (
        SELECT c.id AS service_id
        FROM calendar c
        WHERE c.start_date <= @target_date
          AND c.end_date >= @target_date
          AND (
            (@weekday = 'sunday' AND c.sunday = 1) OR
            (@weekday = 'monday' AND c.monday = 1) OR
            (@weekday = 'tuesday' AND c.tuesday = 1) OR
            (@weekday = 'wednesday' AND c.wednesday = 1) OR
            (@weekday = 'thursday' AND c.thursday = 1) OR
            (@weekday = 'friday' AND c.friday = 1) OR
            (@weekday = 'saturday' AND c.saturday = 1)
          )
    ) base ON t.service_id = base.service_id
    LEFT JOIN (
        SELECT cd.service_id
        FROM calendar_dates cd
        WHERE cd.date = @target_date AND cd.exception_type = 2
    ) removed ON t.service_id = removed.service_id
    LEFT JOIN (
        SELECT cd.service_id
        FROM calendar_dates cd
        WHERE cd.date = @target_date AND cd.exception_type = 1
    ) added ON t.service_id = added.service_id
WHERE
    st.stop_id = @stop_id
    AND (
        (base.service_id IS NOT NULL AND removed.service_id IS NULL)
        OR
        added.service_id IS NOT NULL
    )
    AND r.id IN (sqlc.slice('route_ids'))
ORDER BY
    r.id, COALESCE(t.direction_id, 0), st.departure_time;


-- name: GetImportMetadata :one
SELECT
    *
FROM
    import_metadata
WHERE
    id = 1;

-- name: UpsertImportMetadata :one
INSERT
OR REPLACE INTO import_metadata (
    id,
    file_hash,
    import_time,
    file_source
)
VALUES
    (1, ?, ?, ?) RETURNING *;

-- name: UpdateFeedExpiresAt :exec
INSERT INTO import_metadata (id, file_hash, import_time, file_source, feed_expires_at)
VALUES (1, '', 0, '', ?)
ON CONFLICT(id) DO UPDATE SET feed_expires_at = excluded.feed_expires_at;

-- name: UpdateImportTime :exec
INSERT INTO import_metadata (id, file_hash, import_time, file_source)
VALUES (1, '', ?, '')
ON CONFLICT(id) DO UPDATE SET import_time = excluded.import_time;

-- name: ClearStopTimes :exec
DELETE FROM stop_times;

-- name: ClearFrequencies :exec
DELETE FROM frequencies;

-- name: ClearShapes :exec
DELETE FROM shapes;

-- name: ClearTrips :exec
DELETE FROM trips;

-- name: ClearCalendar :exec
DELETE FROM calendar;

-- name: ClearCalendarDates :exec
DELETE FROM calendar_dates;

-- name: ClearStops :exec
DELETE FROM stops;

-- name: ClearRoutes :exec
DELETE FROM routes;

-- name: ClearAgencies :exec
DELETE FROM agencies;

-- name: CreateFeedInfo :exec
INSERT
OR REPLACE INTO feed_info (
    feed_id,
    publisher_name,
    publisher_url,
    lang,
    default_lang,
    start_date,
    end_date,
    version,
    contact_email,
    contact_url
)
VALUES
    (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListFeedInfo :many
SELECT
    feed_id,
    publisher_name,
    publisher_url,
    lang,
    default_lang,
    start_date,
    end_date,
    version,
    contact_email,
    contact_url
FROM
    feed_info
ORDER BY
    feed_id ASC;

-- name: ClearFeedInfo :exec
DELETE FROM feed_info WHERE TRUE;


-- Batch queries to solve N+1 problems

-- name: GetRoutesForStops :many
-- Reads the (stop, route) pairs stop_routes holds rather than walking every stop_time at
-- these stops, which grows with how many trips serve them. stop_id breaks ties so rows
-- for one route at several stops come back in a fixed order.
SELECT
    routes.id,
    routes.agency_id,
    routes.short_name,
    routes.long_name,
    routes."desc",
    routes.type,
    routes.url,
    routes.color,
    routes.text_color,
    stop_routes.stop_id
FROM
    stop_routes
    JOIN routes ON stop_routes.route_id = routes.id
WHERE
    stop_routes.stop_id IN (sqlc.slice('stop_ids'))
ORDER BY
    routes.agency_id ASC,
    routes.id ASC,
    stop_routes.stop_id ASC;

-- name: GetRouteIDsForStops :many
-- Reads the (stop, route) pairs stop_routes holds rather than walking every stop_time at
-- these stops. Returns the route names too, so callers can order each stop's routes by name.
SELECT
    routes.id AS route_id,
    routes.agency_id,
    routes.short_name,
    routes.long_name,
    stop_routes.stop_id
FROM
    stop_routes
    JOIN routes ON stop_routes.route_id = routes.id
WHERE
    stop_routes.stop_id IN (sqlc.slice('stop_ids'));

-- name: GetActiveRouteIDsForStopsOnDate :many
SELECT DISTINCT
    routes.id AS route_id,
    routes.agency_id,
    routes.short_name,
    routes.long_name,
    stop_times.stop_id
FROM
    stop_times
    JOIN trips ON stop_times.trip_id = trips.id
    JOIN routes ON trips.route_id = routes.id
WHERE
    stop_times.stop_id IN (sqlc.slice('stop_ids'))
    AND trips.service_id IN (sqlc.slice('service_ids'));

-- name: GetActiveRouteIDsForStopsInInterval :many
-- Like GetActiveRouteIDsForStopsOnDate, but a route also needs a visit at the
-- stop that starts no later than interval_end (nanoseconds since the start of
-- the service day), matching Java's service-interval route lookup.
-- The scalar comes before the slices so its ?1 numbering survives slice
-- expansion; after the slices, sqlc's ?3 would bind to a stop ID instead.
SELECT DISTINCT
    routes.id AS route_id,
    routes.agency_id,
    stop_times.stop_id
FROM
    stop_times
    JOIN trips ON stop_times.trip_id = trips.id
    JOIN routes ON trips.route_id = routes.id
WHERE
    stop_times.arrival_time <= sqlc.arg('interval_end')
    AND stop_times.stop_id IN (sqlc.slice('stop_ids'))
    AND trips.service_id IN (sqlc.slice('service_ids'));

-- name: GetAgenciesForStops :many
-- Reads the (stop, agency) pairs stop_agencies holds rather than walking every
-- stop_time at these stops, which grows with how many trips serve them.
SELECT
    a.id,
    a.name,
    a.url,
    a.timezone,
    a.lang,
    a.phone,
    a.fare_url,
    a.email,
    stop_agencies.stop_id
FROM
    stop_agencies
    JOIN agencies a ON stop_agencies.agency_id = a.id
WHERE
    stop_agencies.stop_id IN (sqlc.slice('stop_ids'))
ORDER BY
    stop_agencies.stop_id ASC,
    a.id ASC;

-- name: GetStopTimesForTrip :many
SELECT
    *
FROM
    stop_times
WHERE
    trip_id = ?
ORDER BY
    stop_sequence;

-- name: GetTripsByBlockID :many
-- Agencies can share a block_id, so the rows can belong to several blocks.
-- TripsInBlockOf narrows them to one trip's block.
SELECT
    t.id,
    t.route_id,
    r.agency_id,
    t.service_id,
    t.trip_headsign,
    t.trip_short_name,
    t.direction_id,
    t.block_id,
    t.shape_id
FROM
    trips t
    JOIN routes r ON r.id = t.route_id
WHERE
    (t.block_id = @block_id) OR (t.id = @block_id AND COALESCE(t.block_id, '') = '');

-- name: GetCalendarByServiceID :one
SELECT
    *
FROM
    calendar
WHERE
    id = ?;

-- name: GetCalendarDateExceptionsForServiceID :many
SELECT
    *
FROM
    calendar_dates
WHERE
    service_id = ?;

-- name: GetStopsForRoute :many
SELECT DISTINCT
    stops.id,
    stops.code,
    stops.name,
    stops."desc",
    stops.lat,
    stops.lon,
    stops.zone_id,
    stops.url,
    stops.location_type,
    stops.timezone,
    stops.wheelchair_boarding,
    stops.platform_code,
    stops.direction,
    stops.tts_stop_name
FROM
    stop_times
    JOIN trips ON stop_times.trip_id = trips.id
    JOIN routes ON trips.route_id = routes.id
    JOIN stops ON stop_times.stop_id = stops.id
WHERE
    routes.id = ?;

-- name: GetShapePointsByTripID :many
SELECT
    s.lat,
    s.lon
FROM
    shapes s
    JOIN trips t ON t.shape_id = s.shape_id
WHERE
    t.id = ?
ORDER BY
    s.shape_pt_sequence ASC;

-- name: GetStopsWithShapeContextByIDs :many
SELECT
    st.stop_id,
    t.shape_id,
    s.lat,
    s.lon,
    st.shape_dist_traveled
FROM stop_times st
JOIN trips t ON st.trip_id = t.id
JOIN stops s ON st.stop_id = s.id
WHERE st.stop_id IN (sqlc.slice('stop_ids'));

-- name: GetTripsByBlockIDOrdered :many
-- A block is keyed by agency and block_id; see GetBlockDetails.
SELECT
    t.id,
    t.block_id,
    t.service_id,
    t.min_arrival_time AS earliest_time,
    t.max_departure_time AS latest_time
FROM trips t
JOIN routes r ON r.id = t.route_id
WHERE ((t.block_id = @block_id) OR (t.id = @block_id AND COALESCE(t.block_id, '') = ''))
  AND r.agency_id = sqlc.arg(agency_id)
  AND t.service_id IN (sqlc.slice('service_ids'))
ORDER BY t.min_arrival_time, t.id;

-- name: GetStopsByIDs :many
SELECT
    *
FROM
    stops
WHERE
    id IN (sqlc.slice('stop_ids'))
ORDER BY
    id;

-- name: GetRoutesByIDs :many
SELECT
    *
FROM
    routes
WHERE
    id IN (sqlc.slice('route_ids'))
ORDER BY
    id;

-- name: GetTripsByIDs :many
SELECT
    *
FROM
    trips
WHERE
    id IN (sqlc.slice('trip_ids'))
ORDER BY
    id;

-- name: GetBlockDetailsForTrip :many
SELECT
    t.service_id,
    t.id as trip_id,
    t.route_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.pickup_type,
    st.drop_off_type,
    s.lat,
    s.lon
FROM
    trips t
        JOIN
    routes r ON r.id = t.route_id
        JOIN
    stop_times st ON t.id = st.trip_id
        JOIN
    stops s ON st.stop_id = s.id
WHERE
    t.id = sqlc.arg(trip_id)
    AND r.agency_id = sqlc.arg(agency_id)
    AND (t.block_id IS NULL OR length(t.block_id) = 0)
ORDER BY
    t.id ASC, st.stop_sequence ASC;

-- name: GetBlockDetails :many
-- A block is keyed by agency and block_id, as in Java, so trips on another
-- agency's routes that share the block_id belong to that agency's block.
SELECT
    t.service_id,
    t.id as trip_id,
    t.route_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.pickup_type,
    st.drop_off_type,
    s.lat,
    s.lon
FROM
    trips t
        JOIN
    routes r ON r.id = t.route_id
        JOIN
    stop_times st ON t.id = st.trip_id
        JOIN
    stops s ON st.stop_id = s.id
WHERE
    t.block_id = sqlc.arg(block_id)
    AND r.agency_id = sqlc.arg(agency_id)
ORDER BY
    t.id, st.stop_sequence;

-- name: GetInServiceTripIDsForStops :many
-- Blockless trips that serve one of the given stops, run on one of the given
-- services, and whose scheduled span overlaps [window_start, window_end] --
-- the same runningLate/runningEarly grace window trips-for-route's runsOn
-- applies, so a trip that just ended or is about to start is still offered as
-- a candidate. The caller passes an offset past 24h to match trips belonging
-- to the previous service day.
--
-- Blocked trips are excluded: a bus in a scheduled layover between two block
-- trips is active in neither trip's own span, so per-trip containment misses
-- it. GetBlockIDsForStops + GetTripSpansForBlocks handle blocked trips by the
-- block's whole span instead.
SELECT DISTINCT
    t.id
FROM
    trips t
    JOIN stop_times st ON st.trip_id = t.id
WHERE
    t.block_id IS NULL
    AND t.min_arrival_time <= sqlc.arg('window_end')
    AND t.max_departure_time >= sqlc.arg('window_start')
    AND st.stop_id IN (sqlc.slice('stop_ids'))
    AND t.service_id IN (sqlc.slice('service_ids'));

-- name: GetBlockIDsForStops :many
-- Blocks having at least one trip that serves one of these stops on one of
-- these services. Time is deliberately not filtered here: a block in layover
-- is active while none of its own trips are, so the window is applied to the
-- block's whole span by the caller, via GetTripSpansForBlocks.
SELECT DISTINCT
    t.block_id
FROM
    trips t
    JOIN stop_times st ON st.trip_id = t.id
WHERE
    t.block_id IS NOT NULL
    AND st.stop_id IN (sqlc.slice('stop_ids'))
    AND t.service_id IN (sqlc.slice('service_ids'));

-- name: GetTripSpansForBlocks :many
-- Every trip's scheduled span in the given blocks, ordered so the caller can
-- walk one block's trips at a time to test the block's whole span against a
-- window and pick an anchor trip within it -- see inServiceTripIDs.
SELECT
    t.block_id,
    t.id,
    t.min_arrival_time,
    t.max_departure_time
FROM
    trips t
WHERE
    t.block_id IN (sqlc.slice('block_ids'))
    AND t.service_id IN (sqlc.slice('service_ids'))
ORDER BY
    t.block_id ASC,
    t.min_arrival_time ASC,
    t.id ASC;

-- name: ListTrips :many
SELECT
    *
FROM
    trips;

-- name: ListTripsWithLimit :many
SELECT
    *
FROM
    trips
LIMIT ?;

-- name: CountAgencies :one
SELECT COUNT(*) FROM agencies;

-- name: CountRoutes :one
SELECT COUNT(*) FROM routes;

-- name: CountStops :one
SELECT COUNT(*) FROM stops;

-- name: CountTrips :one
SELECT COUNT(*) FROM trips;

-- name: GetActiveBlockIDsForAgency :many
-- Returns the distinct block IDs active at the given instant for one agency,
-- among the given active service IDs. A block is active from its first trip's
-- start to its last trip's end, so every gap between consecutive trips counts
-- as a layover. This matches upstream's
-- BlockIndexFactoryServiceImpl#createLayoverIndices, which (unlike the
-- block_layover table) doesn't require consecutive trips to share a stop.
-- block_id is optional in GTFS, so trips.id is substituted for trips with no
-- block_id, matching them 1:1 to their own "block" rather than dropping them.
-- The importer stores NULL for missing block_id, but NULLIF handles legacy '' rows.
-- Callers measure the query instant from each service date's own GTFS start
-- (local noon minus twelve elapsed hours), including yesterday's overnight
-- service and tomorrow's service if its start already falls on today's date.
-- The slice param must come last so the other params keep stable ?N
-- numbers once sqlc expands it (see GetActiveLayoverBlockIDsForRoute). `at`
-- is only needed in HAVING, after the slice, so it is bound up front in FROM.
SELECT COALESCE(NULLIF(trips.block_id, ''), trips.id) AS block_id
FROM
    (SELECT CAST(sqlc.arg('at') AS INTEGER) AS at) AS query_instant
    CROSS JOIN trips
    JOIN routes ON trips.route_id = routes.id
WHERE
    routes.agency_id = sqlc.arg('agency_id')
    AND trips.service_id IN (sqlc.slice('service_ids'))
GROUP BY
    COALESCE(NULLIF(trips.block_id, ''), trips.id)
HAVING
    MIN(trips.min_arrival_time) <= query_instant.at
    AND MAX(trips.max_departure_time) >= query_instant.at;

-- name: GetArrivalsAndDeparturesForStop :many
SELECT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_sequence,
    st.stop_headsign,
    t.service_id,
    t.route_id,
    t.trip_headsign,
    t.block_id,
    r.id as route_id,
    r.agency_id,
    r.short_name as route_short_name,
    r.long_name as route_long_name
FROM
    stop_times st
        JOIN trips t ON st.trip_id = t.id
        JOIN routes r ON t.route_id = r.id
WHERE
    st.stop_id = ?
ORDER BY
    st.arrival_time LIMIT 50;
-- name: GetTripsByServiceID :many
SELECT id, route_id, service_id, trip_headsign
FROM trips
WHERE service_id IN (sqlc.slice('service_ids'));

-- name: GetShapePointsForTrip :many
SELECT DISTINCT shapes.lat, shapes.lon, shapes.shape_pt_sequence
FROM shapes
JOIN trips ON trips.shape_id = shapes.shape_id
WHERE trips.id = ?
ORDER BY shapes.shape_pt_sequence;

-- name: GetNextStopInTrip :one
SELECT stops.lat, stops.lon, stops.id
FROM stop_times
JOIN stops ON stops.id = stop_times.stop_id
WHERE stop_times.trip_id = ?
  AND stop_times.stop_sequence > ?
ORDER BY stop_times.stop_sequence ASC
LIMIT 1;

-- name: GetStopsWithTripContext :many
SELECT
    s.id, s.lat, s.lon, s.name, s.code,
    st.trip_id, st.stop_sequence,
    t.shape_id
FROM stops s
JOIN stop_times st ON s.id = st.stop_id
JOIN trips t ON st.trip_id = t.id
WHERE s.id = ?;

-- name: GetStopTimesForStopInWindow :many
SELECT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.stop_headsign,
    t.route_id,
    t.service_id,
    t.trip_headsign,
    t.block_id
FROM stop_times st
         JOIN trips t ON st.trip_id = t.id
WHERE st.stop_id = @stop_id
  AND st.departure_time >= @window_start_nanos
  AND st.arrival_time <= @window_end_nanos
ORDER BY st.arrival_time;

-- name: GetLatestTripDeparture :one
SELECT CAST(COALESCE(MAX(max_departure_time), 0) AS INTEGER) AS latest_departure_nanos
FROM trips;

-- name: GetLatestDepartureForStops :one
-- The latest departure offset served at any of the stops. Trips that run for
-- several days stop past 48:00:00, so arrivals use this to decide how many
-- service days back a trip can still reach the stops.
SELECT CAST(COALESCE(MAX(departure_time), 0) AS INTEGER) AS latest_departure_nanos
FROM stop_times
WHERE stop_id IN (sqlc.slice('stop_ids'));

-- name: GetLatestRunningEndForStops :one
-- The latest end, as an offset from the service day, among the trips ending
-- at or after min_end that serve one of the stops or share a block with a
-- trip that does. trips-for-location offers a trip for as long as it or its
-- block runs, not only until it leaves these stops, so this end rather than
-- the departures here decides how many service days back to look.
--
-- The search starts from the few trips that end late enough and reads their
-- own stop times, so its cost follows the number of multi-day trips and not
-- the number of stop times in the area. The unary plus keeps SQLite off the
-- (stop_id, trip_id) index, which it would probe once per listed stop for
-- each of those trips.
SELECT CAST(COALESCE(MAX(t.max_departure_time), 0) AS INTEGER) AS latest_departure_nanos
FROM trips t
WHERE t.max_departure_time >= sqlc.arg('min_end')
  AND EXISTS (
    SELECT 1
    FROM trips mate
        JOIN stop_times st ON st.trip_id = mate.id
    WHERE (mate.id = t.id OR mate.block_id = t.block_id)
      AND +st.stop_id IN (sqlc.slice('stop_ids'))
  );

-- name: GetLatestRunningEndForRoute :one
-- The latest end, as an offset from the service day, among the route's trips
-- and the trips that share a block with one. trips-for-route offers a block
-- for as long as it runs, whichever route its current trip is on.
SELECT CAST(COALESCE(MAX(t.max_departure_time), 0) AS INTEGER) AS latest_departure_nanos
FROM trips t
WHERE t.route_id = sqlc.arg('route_id')
   OR t.block_id IN (
    SELECT route_trip.block_id FROM trips route_trip WHERE route_trip.route_id = sqlc.arg('route_id')
  );

-- name: GetStopTimesForStopsInWindow :many
SELECT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.stop_headsign,
    t.route_id,
    t.service_id,
    t.trip_headsign,
    t.block_id
FROM stop_times st
         JOIN trips t ON st.trip_id = t.id
WHERE st.departure_time >= @window_start_nanos
  AND st.arrival_time <= @window_end_nanos
  AND st.stop_id IN (sqlc.slice('stop_ids'))
ORDER BY st.stop_id, st.arrival_time;

-- name: GetFrequencyStopTimesForStopsInWindow :many
-- Returns the visits of frequency trips whose stop time or any interval is
-- inside the window. GTFS start_time and end_time are departures from the first
-- stop, so they are moved by the time from that departure to the visit.
SELECT DISTINCT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.stop_headsign,
    t.route_id,
    t.service_id,
    t.trip_headsign,
    t.block_id,
    COALESCE((SELECT first.departure_time
        FROM stop_times first
        WHERE first.trip_id = st.trip_id
        ORDER BY first.stop_sequence
        LIMIT 1), st.departure_time) AS first_departure_time
FROM frequencies f
         JOIN stop_times st ON st.trip_id = f.trip_id
         JOIN trips t ON t.id = f.trip_id
WHERE ((f.end_time + (st.departure_time - first_departure_time) >= @window_start_nanos
        AND f.start_time + (st.arrival_time - first_departure_time) <= @window_end_nanos)
    OR (st.departure_time >= @window_start_nanos AND st.arrival_time <= @window_end_nanos))
  AND st.stop_id IN (sqlc.slice('stop_ids'))
ORDER BY st.stop_id, st.arrival_time;

-- name: UpdateStopDirection :exec
UPDATE stops
SET direction = ?
WHERE id = ?;

-- name: GetStopsWithShapeContext :many
SELECT
    s.id, s.lat, s.lon, s.name, s.code, s.direction,
    st.trip_id, st.stop_sequence, st.shape_dist_traveled,
    t.shape_id
FROM stops s
JOIN stop_times st ON s.id = st.stop_id
JOIN trips t ON st.trip_id = t.id
WHERE s.id = ?;

-- name: GetShapePointWindow :many
SELECT lat, lon, shape_pt_sequence, shape_dist_traveled
FROM shapes
WHERE shape_id = ?
  AND shape_pt_sequence BETWEEN ? AND ?
ORDER BY shape_pt_sequence;

-- name: GetShapePointsWithDistance :many
SELECT lat, lon, shape_pt_sequence, shape_dist_traveled
FROM shapes
WHERE shape_id = ?
ORDER BY shape_pt_sequence;



-- BlockTripIndex queries

-- name: CreateBlockTripIndex :one
INSERT INTO block_trip_index (
    index_key,
    service_ids,
    stop_sequence_key,
    created_at
)
VALUES
    (?, ?, ?, ?)
RETURNING id;

-- name: CreateBlockTripEntry :exec
INSERT INTO block_trip_entry (
    block_trip_index_id,
    trip_id,
    block_id,
    service_id,
    block_trip_sequence
)
VALUES
    (?, ?, ?, ?, ?);

-- name: ClearBlockTripEntries :exec
DELETE FROM block_trip_entry;

-- name: ClearBlockTripIndices :exec
DELETE FROM block_trip_index;

-- name: CreateBlockLayover :exec
INSERT INTO block_layover (
    block_id,
    service_id,
    route_id,
    layover_stop_id,
    layover_start,
    layover_end,
    next_trip_id
)
VALUES
    (?, ?, ?, ?, ?, ?, ?);

-- name: ClearBlockLayovers :exec
DELETE FROM block_layover;

-- name: GetActiveLayoverBlockIDsForRoute :many
-- Return distinct block IDs whose layover overlaps the given time window for the
-- specified route + active service IDs. Replaces the in-memory
-- GetBlocksInTimeRange traversal with one indexed range scan per call.
-- Slice param is last so non-slice param numbering stays contiguous (?1, ?2, ?3)
-- when the slice is empty and sqlc expands it to NULL.
SELECT DISTINCT block_id
FROM block_layover
WHERE route_id = sqlc.arg('route_id')
  AND layover_start < sqlc.arg('time_range_end')
  AND layover_end > sqlc.arg('time_range_start')
  AND service_id IN (sqlc.slice('service_ids'));

-- name: GetBlockTripIndexIDsForRoute :many
-- Get all block_trip_index IDs that contain trips for the specified route and service IDs
SELECT DISTINCT bti.id
FROM block_trip_index bti
JOIN block_trip_entry bte ON bti.id = bte.block_trip_index_id
JOIN trips t ON bte.trip_id = t.id
WHERE t.route_id = sqlc.arg('route_id')
  AND bte.service_id IN (sqlc.slice('service_ids'))
ORDER BY bti.id;

-- name: GetTripsByBlockTripIndexIDs :many
-- Get all trips that belong to the specified block_trip_index IDs within a time window
-- Matches Java's findBlockTripsInRange logic using binary search on maxDepartures and minArrivals
-- A trip is active if: maxDeparture >= timeFrom (could have started) AND minArrival <= timeTo (could still be active)
SELECT DISTINCT
    t.id, t.route_id, t.service_id, t.trip_headsign, t.trip_short_name,
    t.direction_id, t.block_id, t.shape_id, t.wheelchair_accessible, t.bikes_allowed,
    bte.block_trip_sequence
FROM trips t
JOIN block_trip_entry bte ON t.id = bte.trip_id
WHERE t.max_departure_time >= sqlc.arg('from_time')
  AND t.min_arrival_time <= sqlc.arg('to_time')
  AND bte.block_trip_index_id IN (sqlc.slice('index_ids'))
  AND bte.service_id IN (sqlc.slice('service_ids'))
ORDER BY t.route_id, bte.block_trip_sequence, t.id;

-- name: GetActiveTripForRouteAtTime :one
-- Find the ONE trip from a specific route that is active at the given time
-- A trip is active if current_time falls within its stop times
SELECT
    t.id, t.route_id, t.service_id, t.trip_headsign, t.trip_short_name,
    t.direction_id, t.block_id, t.shape_id, t.wheelchair_accessible, t.bikes_allowed
FROM trips t
JOIN block_trip_entry bte ON t.id = bte.trip_id
WHERE t.route_id = sqlc.arg('route_id')
  AND t.min_arrival_time <= sqlc.arg('current_time')
  AND t.max_departure_time >= sqlc.arg('from_time')
  AND bte.block_trip_index_id IN (sqlc.slice('index_ids'))
  AND bte.service_id IN (sqlc.slice('service_ids'))
ORDER BY t.min_arrival_time DESC, t.id DESC
LIMIT 1;

-- name: GetBlockTripIndexIDsForBlocks :many
-- Get all BlockTripIndex IDs that contain trips from the specified blocks
SELECT DISTINCT bte.block_trip_index_id
FROM block_trip_entry bte
WHERE bte.block_id IN (sqlc.slice('block_ids'))
  AND bte.service_id IN (sqlc.slice('service_ids'))
ORDER BY bte.block_trip_index_id;

-- name: GetBlocksForBlockTripIndexIDs :many
-- Get distinct block_ids that have requested-route evidence and whose schedule window
-- overlaps [from_time, to_time]. The route trip itself need not overlap the window: an
-- interlined trip on another route can be the active part of the same block. Mirrors
-- Java's BlockCalendarServiceImpl.getActiveBlocksInTimeRange,
-- which binary-searches maxArrivals/minDepartures so "all E blocks" never includes a block
-- whose trips are hours away from the requested time.
-- Trips with NULL min_arrival_time / max_departure_time (possible only when a trip has
-- no stop_times rows) are implicitly excluded: SQL NULL comparisons return UNKNOWN, which
-- WHERE treats as false. A trip with no stop_times cannot be "active" in any time range.
SELECT DISTINCT active_bte.block_id
FROM block_trip_entry active_bte
JOIN trips active_trip ON active_bte.trip_id = active_trip.id
JOIN block_trip_entry route_bte ON route_bte.block_id = active_bte.block_id
JOIN trips route_trip ON route_bte.trip_id = route_trip.id
WHERE active_trip.max_departure_time >= sqlc.arg('from_time')
  AND active_trip.min_arrival_time <= sqlc.arg('to_time')
  AND route_trip.route_id = sqlc.arg('route_id')
  AND active_bte.block_id IS NOT NULL
  AND route_bte.block_trip_index_id IN (sqlc.slice('index_ids'))
  AND active_bte.service_id IN (sqlc.slice('active_service_ids'))
  AND route_bte.service_id IN (sqlc.slice('route_service_ids'));

-- name: GetActiveTripsWithNullBlockForRoute :many
-- Returns null-block trips whose service window overlaps [time_range_start, time_range_end].
-- Use time_range_start = now - 30 min and time_range_end = now + 10 min to include
-- recently-completed (running late) trips and upcoming trips, matching Java OBA behavior.
SELECT t.id
FROM trips t
WHERE t.route_id = sqlc.arg('route_id')
  AND t.block_id IS NULL
  AND t.min_arrival_time <= sqlc.arg('time_range_end')
  AND t.max_departure_time >= sqlc.arg('time_range_start')
  AND t.service_id IN (sqlc.slice('service_ids'))
ORDER BY t.min_arrival_time ASC;

-- name: GetRoutesInBlockTripIndices :many
-- Get all unique route IDs that have trips in the specified block_trip_index IDs
SELECT DISTINCT t.route_id
FROM trips t
JOIN block_trip_entry bte ON t.id = bte.trip_id
WHERE bte.block_trip_index_id IN (sqlc.slice('index_ids'))
  AND bte.service_id IN (sqlc.slice('service_ids'));


-- name: GetShapePointsByIDs :many
SELECT shape_id, lat, lon, shape_pt_sequence, shape_dist_traveled
FROM shapes
WHERE shape_id IN (sqlc.slice('shape_ids'))
ORDER BY shape_id, shape_pt_sequence;

-- name: GetTripTimeBoundsByIDs :many
-- Returns cached min_arrival_time and max_departure_time (nanoseconds since
-- midnight) for each trip_id. Callers use these to sort a block's trips by
-- start time and to detect temporal overlaps between consecutive trips (the
-- "shift split" logic in keepShiftContainingTrip) without pulling every
-- stop_times row per trip.
SELECT id, min_arrival_time, max_departure_time
FROM trips
WHERE id IN (sqlc.slice('trip_ids'));

-- name: GetStopTimesForTripIDs :many
SELECT * FROM stop_times
WHERE trip_id IN (sqlc.slice('trip_ids'))
ORDER BY trip_id, stop_sequence;

-- name: GetBlockStopTimesForTripIDs :many
SELECT trip_id, stop_id, stop_sequence, arrival_time, departure_time FROM stop_times
WHERE trip_id IN (sqlc.slice('trip_ids'))
ORDER BY trip_id ASC, stop_sequence ASC;

-- name: GetBlockStopTimesWithDistanceForTripIDs :many
-- Every imported trip has geometry rows. The outer joins keep a trip's schedule,
-- with zero distances, if they are ever missing.
SELECT
    st.trip_id,
    st.stop_id,
    st.stop_sequence,
    st.arrival_time,
    st.departure_time,
    CAST(COALESCE(tsd.distance_along_trip_m, 0) AS REAL) AS distance_along_trip_m
FROM stop_times st
LEFT JOIN trip_stop_distances tsd
    ON tsd.trip_id = st.trip_id AND tsd.stop_sequence = st.stop_sequence
WHERE st.trip_id IN (sqlc.slice('trip_ids'))
ORDER BY st.trip_id ASC, st.stop_sequence ASC;

-- name: GetTripGeometryForTripIDs :many
-- Kept apart from GetBlockStopTimesWithDistanceForTripIDs so that each trip's
-- geometry is read once, not once per stop time.
SELECT
    trip_id,
    total_distance_m,
    has_shape,
    shape_start_lat,
    shape_start_lon,
    shape_end_lat,
    shape_end_lon
FROM trip_geometry
WHERE trip_id IN (sqlc.slice('trip_ids'));

-- name: GetStopTimesWithDistanceForTrip :many
SELECT
    st.trip_id,
    st.arrival_time,
    st.departure_time,
    st.stop_id,
    st.stop_sequence,
    st.stop_headsign,
    CAST(COALESCE(tsd.distance_along_trip_m, 0) AS REAL) AS distance_along_trip_m
FROM stop_times st
LEFT JOIN trip_stop_distances tsd
    ON tsd.trip_id = st.trip_id AND tsd.stop_sequence = st.stop_sequence
WHERE st.trip_id = ?
ORDER BY st.stop_sequence ASC;

-- name: GetTripStopDistancesForTrip :many
SELECT
    stop_sequence,
    distance_along_trip_m
FROM trip_stop_distances
WHERE trip_id = ?
ORDER BY stop_sequence ASC;

-- name: ClearTripGeometry :exec
DELETE FROM trip_geometry WHERE TRUE;

-- name: ClearTripStopDistances :exec
DELETE FROM trip_stop_distances WHERE TRUE;

-- name: CreateTripGeometry :exec
INSERT INTO trip_geometry (
    trip_id,
    total_distance_m,
    has_shape,
    shape_start_lat,
    shape_start_lon,
    shape_end_lat,
    shape_end_lon
)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: CreateTripStopDistance :exec
INSERT INTO trip_stop_distances (trip_id, stop_sequence, distance_along_trip_m)
VALUES (?, ?, ?);

-- name: ListStopCoordinates :many
SELECT id, lat, lon FROM stops;

-- name: ListTripShapeIDs :many
SELECT id, shape_id FROM trips ORDER BY id ASC;

-- name: ListShapeIDs :many
SELECT DISTINCT shape_id FROM shapes ORDER BY shape_id ASC;

-- name: GetStopIDsForTripIDs :many
SELECT trip_id, stop_id FROM stop_times
WHERE trip_id IN (sqlc.slice('trip_ids'))
ORDER BY trip_id ASC, stop_sequence ASC;

-- name: GetFirstStopDepartureTimesForTrips :many
SELECT st.trip_id, st.departure_time
FROM stop_times st
WHERE st.trip_id IN (sqlc.slice('trip_ids'))
  AND st.stop_sequence = (
      SELECT MIN(st2.stop_sequence)
      FROM stop_times st2
      WHERE st2.trip_id = st.trip_id
  );

-- name: GetTripsByBlockIDs :many
-- Agencies can share a block_id, so rows for one block_id can belong to several
-- blocks. Callers that need one agency's block group the rows by agency_id too.
SELECT
    t.id,
    t.route_id,
    r.agency_id,
    t.service_id,
    t.trip_headsign,
    t.trip_short_name,
    t.direction_id,
    t.block_id,
    t.shape_id,
    t.min_arrival_time,
    t.max_departure_time
FROM trips t
JOIN routes r ON r.id = t.route_id
WHERE t.block_id IN (sqlc.slice('block_ids'))
  AND t.service_id IN (sqlc.slice('service_ids'))
ORDER BY t.block_id, t.min_arrival_time, t.id;

-- Problem Report Queries

-- name: CreateProblemReportTrip :exec
INSERT INTO problem_reports_trip (
    trip_id,
    service_date,
    vehicle_id,
    stop_id,
    code,
    user_comment,
    user_lat,
    user_lon,
    user_location_accuracy,
    user_on_vehicle,
    user_vehicle_number,
    created_at,
    submitted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: CreateProblemReportStop :exec
INSERT INTO problem_reports_stop (
    stop_id,
    code,
    user_comment,
    user_lat,
    user_lon,
    user_location_accuracy,
    created_at,
    submitted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetProblemReportsByTrip :many
SELECT * FROM problem_reports_trip
WHERE trip_id = ?
ORDER BY created_at DESC;

-- name: GetProblemReportsByStop :many
SELECT * FROM problem_reports_stop
WHERE stop_id = ?
ORDER BY created_at DESC;


-- Only services referenced by trips can extend expiry. Rows with no weekday
-- flags provide no regular service, and type-1 exceptions add service dates.
-- name: GetFeedEndDate :one
SELECT COALESCE(CAST(MAX(max_date) AS TEXT), '') AS feed_end_date
FROM (
    SELECT MAX(end_date) FILTER (WHERE calendar.id IN (SELECT service_id FROM trips)) AS max_date
    FROM calendar
    WHERE (sunday + monday + tuesday + wednesday + thursday + friday + saturday) > 0
    UNION ALL
    SELECT MAX(date) FILTER (WHERE calendar_dates.service_id IN (SELECT service_id FROM trips)) AS max_date
    FROM calendar_dates
    WHERE exception_type = 1
);

-- name: GetRouteServiceSpan :one
-- Planned [first,last] YYYYMMDD service dates for a route. Used by
-- schedule-for-route to distinguish ServiceDateOutOfRange (outside the
-- span) from NoServiceThatDay (inside the span, no trips that day).
-- Weekday-all-zero calendars are excluded (they plan no regular days);
-- type-1 calendar_dates still expand the span. Type-2 removals do not
-- shrink it. Empty first/last means the route has no planned span.
WITH svc AS (
    SELECT DISTINCT service_id
    FROM trips
    WHERE route_id = sqlc.arg(route_id)
)
SELECT
    COALESCE(CAST(MIN(first_date) AS TEXT), '') AS first_date,
    COALESCE(CAST(MAX(last_date) AS TEXT), '') AS last_date
FROM (
    SELECT start_date AS first_date, end_date AS last_date
    FROM calendar
    WHERE id IN (SELECT service_id FROM svc)
      AND (sunday + monday + tuesday + wednesday + thursday + friday + saturday) > 0
    UNION ALL
    SELECT date, date
    FROM calendar_dates
    WHERE exception_type = 1
      AND service_id IN (SELECT service_id FROM svc)
);

-- name: GetBlockTripSequence :one
-- Calculates a trip's zero-based index within its block's ordered sequence.
-- Partitioning by agency keeps out another agency's block with the same block_id,
-- unless merge_agencies is set (see WithMergedAgencyBlocks). sqlc does not see a
-- parameter inside OVER, so merge_agencies is bound in FROM.
WITH BlockTrips AS (
    SELECT id, ROW_NUMBER() OVER (
        PARTITION BY CASE WHEN scope.merge_agencies THEN NULL
            ELSE (SELECT r.agency_id FROM routes r WHERE r.id = trips.route_id) END
        ORDER BY min_arrival_time, id
    ) - 1 AS seq
    FROM (SELECT CAST(@merge_agencies AS BOOLEAN) AS merge_agencies) AS scope
    CROSS JOIN trips
    WHERE ((block_id = @block_id) OR (id = @block_id AND COALESCE(block_id, '') = ''))
      AND service_id IN (sqlc.slice('service_ids'))
)
SELECT seq FROM BlockTrips WHERE id = @trip_id;

-- name: GetNextAndPreviousTripsInBlock :one
-- Uses LAG/LEAD window functions to find prev/next trip IDs in one query.
-- Partitioned by agency for the same reason as GetBlockTripSequence.
WITH NavTrips AS (
    SELECT
        id,
        LAG(id) OVER (
            PARTITION BY CASE WHEN scope.merge_agencies THEN NULL
            ELSE (SELECT r.agency_id FROM routes r WHERE r.id = trips.route_id) END
            ORDER BY min_arrival_time, id
        ) AS prev_trip_id,
        LEAD(id) OVER (
            PARTITION BY CASE WHEN scope.merge_agencies THEN NULL
            ELSE (SELECT r.agency_id FROM routes r WHERE r.id = trips.route_id) END
            ORDER BY min_arrival_time, id
        ) AS next_trip_id
    FROM (SELECT CAST(@merge_agencies AS BOOLEAN) AS merge_agencies) AS scope
    CROSS JOIN trips
    WHERE ((block_id = @block_id) OR (id = @block_id AND COALESCE(block_id, '') = ''))
      AND service_id IN (sqlc.slice('service_ids'))
)
SELECT prev_trip_id, next_trip_id
FROM NavTrips
WHERE id = @trip_id;

-- name: GetFirstStopOfNextTripInBlock :one
-- Uses LEAD() to find the next trip and directly fetches its first stop.
-- Partitioned by agency for the same reason as GetBlockTripSequence.
SELECT st.*
FROM stop_times st
WHERE st.trip_id = (
    SELECT next_trip_id FROM (
        SELECT id, LEAD(id) OVER (
            PARTITION BY CASE WHEN scope.merge_agencies THEN NULL
            ELSE (SELECT r.agency_id FROM routes r WHERE r.id = trips.route_id) END
            ORDER BY min_arrival_time, id
        ) AS next_trip_id
        FROM (SELECT CAST(@merge_agencies AS BOOLEAN) AS merge_agencies) AS scope
        CROSS JOIN trips
        WHERE ((block_id = @block_id) OR (id = @block_id AND COALESCE(block_id, '') = ''))
          AND service_id IN (sqlc.slice('service_ids'))
    ) WHERE id = @trip_id
)
ORDER BY st.stop_sequence ASC
LIMIT 1;

-- name: GetStopBoundsPerAgency :many
SELECT
    r.agency_id,
    COUNT(*) AS cnt,
    CAST(MIN(s.lat) AS REAL) AS min_lat,
    CAST(MAX(s.lat) AS REAL) AS max_lat,
    CAST(MIN(s.lon) AS REAL) AS min_lon,
    CAST(MAX(s.lon) AS REAL) AS max_lon
FROM
    routes r
    JOIN trips t ON t.route_id = r.id
    JOIN stop_times st ON st.trip_id = t.id
    JOIN stops s ON s.id = st.stop_id
GROUP BY
    r.agency_id;

-- name: BackfillTripsBlockID :exec
UPDATE trips SET block_id = NULL WHERE block_id = '';

-- name: BackfillBlockTripEntryBlockID :exec
UPDATE block_trip_entry SET block_id = NULL WHERE block_id = '';

-- name: CreateTranslation :exec
INSERT INTO translations (
    table_name,
    field_name,
    language,
    translation,
    record_id,
    record_sub_id,
    field_value
) VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetAllTranslations :many
SELECT
    id,
    table_name,
    field_name,
    language,
    translation,
    record_id,
    record_sub_id,
    field_value
FROM translations;

-- name: ClearTranslations :exec
DELETE FROM translations;