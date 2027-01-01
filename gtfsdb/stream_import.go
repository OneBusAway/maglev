package gtfsdb

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"

	"github.com/OneBusAway/go-gtfs"
	"github.com/OneBusAway/go-gtfs/constants"
	gtfscsv "github.com/OneBusAway/go-gtfs/csv"
	"maglev.onebusaway.org/internal/logging"
)

// normalizeMissingAgencyIDs uses the agency name for a blank ID or for the
// ID go-gtfs synthesizes when the entire agency_id column is missing.
func normalizeMissingAgencyIDs(agencies []gtfs.Agency, hasIDColumn bool) {
	occupied := make(map[string]struct{}, len(agencies))
	for i := range agencies {
		if id := agencies[i].Id; id != "" {
			occupied[id] = struct{}{}
		}
	}
	for i := range agencies {
		agency := &agencies[i]
		if agency.Id != "" && (hasIDColumn || agency.Id != agency.Name+"_id") {
			continue
		}
		target := agency.Name
		if target == "" {
			continue
		}
		if _, taken := occupied[target]; taken && agency.Id != target {
			continue
		}
		if agency.Id != "" {
			delete(occupied, agency.Id)
		}
		agency.Id = target
		occupied[target] = struct{}{}
	}
}

// hasAgencyIDColumn follows the parser's archive entry and CSV header rules.
// Only the header is needed to distinguish synthesized IDs from explicit IDs.
func hasAgencyIDColumn(r io.ReaderAt, size int64) (bool, error) {
	archive, err := zip.NewReader(r, size)
	if err != nil {
		return false, err
	}
	for i := len(archive.File) - 1; i >= 0; i-- {
		entry := archive.File[i]
		if entry.Name != string(constants.AgencyFile) {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			return false, err
		}
		defer reader.Close()
		header, err := gtfscsv.BOMAwareCSVReader(reader).Read()
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(header, func(column string) bool { return strings.TrimSpace(column) == "agency_id" }), nil
	}
	return false, nil
}

// ParseGtfsStream parses the feed in r without its stop times and shape
// points, and validates it. StoreGtfsData then reads those from r one trip or
// shape at a time, so r must stay open, and unchanged, until it returns.
func ParseGtfsStream(r io.ReaderAt, size int64, feed FeedIdentity) (*GtfsData, error) {
	logger := slog.Default().With(slog.String("component", "gtfs_parser"))
	logging.LogOperation(logger, "parsing_gtfs_data", slog.Int64("bytes", size))
	stream, err := gtfs.ParseStaticStream(r, size, gtfs.ParseStaticOptions{})
	if err != nil {
		return nil, fmt.Errorf("error parsing GTFS data: %w", err)
	}
	// go-gtfs synthesizes agency IDs that break Maglev's agency_code split when
	// agency_id is omitted or empty. Use the agency name, matching Java's
	// GtfsReader (#1607). Routes hold pointers into Agencies, so they pick this up.
	hasIDColumn := false
	if slices.ContainsFunc(stream.Static.Agencies, func(agency gtfs.Agency) bool {
		return agency.Id == agency.Name+"_id"
	}) {
		hasIDColumn, err = hasAgencyIDColumn(r, size)
		if err != nil {
			return nil, fmt.Errorf("error reading agency_id header: %w", err)
		}
	}
	normalizeMissingAgencyIDs(stream.Static.Agencies, hasIDColumn)

	stopTimesProblem, err := flexAwareStopTimesProblem(stream, logger)
	if err != nil {
		return nil, err
	}

	if err := validateAndFilterGTFSData(stream.Static, logger, stopTimesProblem); err != nil {
		return nil, fmt.Errorf("GTFS validation failed: %w", err)
	}

	return &GtfsData{Static: stream.Static, Hash: feed.Hash, Source: feed.Source, FeedID: feed.FeedID, stream: stream}, nil
}

// flexAwareStopTimesProblem returns the stop-times problem function for a
// streamed feed. For plain feeds it checks the total stop-time count; for
// feeds with Flex locations or coordinate-less stops it pre-counts stop times
// that serve a storable stop and uses those counts instead, because stop times
// without a storable stop are dropped.
func flexAwareStopTimesProblem(stream *gtfs.StaticStream, logger *slog.Logger) (func(int) string, error) {
	if !hasFlexLocations(stream.Static) && !hasCoordinatelessStops(stream.Static) {
		return streamedStopTimesProblem(stream), nil
	}
	counts, flexSkipped, coordinatelessSkipped, err := stopTimeCountsAtStops(stream)
	if err != nil {
		return nil, fmt.Errorf("error reading stop times: %w", err)
	}
	if flexSkipped > 0 {
		logger.Warn("skipping GTFS-Flex stop times that serve no stop; Flex import is not supported yet",
			slog.Int("stop_times", flexSkipped))
	}
	if coordinatelessSkipped > 0 {
		logger.Warn("skipping stop times referencing stops without coordinates",
			slog.Int("stop_times", coordinatelessSkipped))
	}
	return stopTimesAtStopsProblem(counts), nil
}

// hasFlexLocations reports whether the feed has GTFS-Flex locations or
// location groups, the only things a stop time can serve instead of a stop.
func hasFlexLocations(static *gtfs.Static) bool {
	return static.Locations != nil || static.LocationGroups != nil
}

// hasCoordinatelessStops reports whether the feed contains any stop missing
// coordinates, which StoreGtfsData omits from the stops table.
func hasCoordinatelessStops(static *gtfs.Static) bool {
	for i := range static.Stops {
		if !stopHasCoordinates(&static.Stops[i]) {
			return true
		}
	}
	return false
}

// stopTimeCountsAtStops counts each trip's stop times that serve a storable
// stop, by index in Static.Trips, along with how many Flex and
// coordinate-less stop times are skipped.
func stopTimeCountsAtStops(stream *gtfs.StaticStream) (counts []int, flexSkipped, coordinatelessSkipped int, err error) {
	counts = make([]int, len(stream.Static.Trips))
	err = stream.EachTripStopTimes(func(tripIndex int, stopTimes []gtfs.ScheduledStopTime) error {
		for _, stopTime := range stopTimes {
			switch {
			case stopTime.Stop == nil:
				flexSkipped++
			case !stopHasCoordinates(stopTime.Stop):
				coordinatelessSkipped++
			default:
				counts[tripIndex]++
			}
		}
		return nil
	})
	return counts, flexSkipped, coordinatelessSkipped, err
}

// stopTimesAtStopsProblem is streamedStopTimesProblem for a feed with Flex
// locations or coordinate-less stops: a trip needs minStopTimesPerTrip stop
// times at storable stops, because others aren't stored.
func stopTimesAtStopsProblem(counts []int) func(tripIndex int) string {
	return func(tripIndex int) string {
		if counts[tripIndex] < minStopTimesPerTrip {
			return tooFewStopTimesAtStopsProblem
		}
		return ""
	}
}

// stopTimesAtStops returns the stop times that serve a storable stop, dropping
// GTFS-Flex rows without a stop and rows referencing stops without coordinates.
// It returns stopTimes itself when every row is kept.
func stopTimesAtStops(stopTimes []gtfs.ScheduledStopTime) []gtfs.ScheduledStopTime {
	for i := range stopTimes {
		if stopHasCoordinates(stopTimes[i].Stop) {
			continue
		}
		atStops := slices.Clone(stopTimes[:i])
		for _, stopTime := range stopTimes[i+1:] {
			if stopHasCoordinates(stopTime.Stop) {
				atStops = append(atStops, stopTime)
			}
		}
		return atStops
	}
	return stopTimes
}

// feedRows reads a feed's stop times and shape points from its stream for
// StoreGtfsData, one trip or shape at a time.
type feedRows struct {
	stream      *gtfs.StaticStream
	storedTrips map[string]bool

	// tripEnds holds the ends of every stored trip once stopTimes has been
	// read to the end.
	tripEnds []tripEnds
	// err holds the first error reading from the stream.
	err error
}

func (data *GtfsData) rows() *feedRows {
	storedTrips := make(map[string]bool, len(data.Static.Trips))
	for _, trip := range data.Static.Trips {
		storedTrips[trip.ID] = true
	}
	return &feedRows{stream: data.stream, storedTrips: storedTrips}
}

// errStopped ends a stream early when the rows' consumer stops reading.
var errStopped = errors.New("stopped reading")

// stopTimes yields the stop times of the stored trips, one trip at a time,
// and records each trip's ends.
func (r *feedRows) stopTimes() iter.Seq[CreateStopTimeParams] {
	return func(yield func(CreateStopTimeParams) bool) {
		err := r.stream.EachTripStopTimes(func(tripIndex int, stopTimes []gtfs.ScheduledStopTime) error {
			trip := r.stream.Trip(tripIndex)
			if !r.storedTrips[trip.ID] {
				return nil
			}
			// Validation already removed trips left with too few.
			stopTimes = stopTimesAtStops(stopTimes)
			r.tripEnds = append(r.tripEnds, newTripEnds(trip, stopTimes[0], stopTimes[len(stopTimes)-1]))
			for _, stopTime := range stopTimes {
				if !yield(stopTimeParams(trip.ID, stopTime)) {
					return errStopped
				}
			}
			return nil
		})
		r.recordError(err)
	}
}

// shapes yields the points of every shape, one shape at a time. A point the shapes table cannot
// store is skipped and counted, so a feed whose shape columns are broken shows up in the logs
// instead of importing with every shape empty. Consecutive points at the same coordinates are
// dropped, matching Java's ShapePointHelper.deduplicateShapePoints.
func (r *feedRows) shapes() iter.Seq[CreateShapeParams] {
	return func(yield func(CreateShapeParams) bool) {
		skipped := 0
		err := r.stream.EachShape(func(shape gtfs.Shape) error {
			var pending CreateShapeParams
			hasPending := false
			for idx, point := range shape.Points {
				if !coordinatesStorable(point.Latitude, point.Longitude) {
					skipped++
					continue
				}
				row := shapePointParams(shape.ID, idx, point)
				if hasPending && row.Lat == pending.Lat && row.Lon == pending.Lon {
					if !pending.ShapeDistTraveled.Valid && row.ShapeDistTraveled.Valid {
						pending.ShapeDistTraveled = row.ShapeDistTraveled
					}
					continue
				}
				if hasPending && !yield(pending) {
					return errStopped
				}
				pending = row
				hasPending = true
			}
			if hasPending && !yield(pending) {
				return errStopped
			}
			return nil
		})
		if skipped > 0 {
			logger := slog.Default().With(slog.String("component", "gtfs_parser"))
			logger.Warn("skipping shape points with unusable coordinates",
				slog.Int("shape_points", skipped))
		}
		r.recordError(err)
	}
}

func (r *feedRows) recordError(err error) {
	if err != nil && !errors.Is(err, errStopped) && r.err == nil {
		r.err = err
	}
}
