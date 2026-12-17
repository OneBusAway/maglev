package gtfsdb

import (
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/logging"
)

// normalizeMissingAgencyIDs sets an agency's Id to its Name when go-gtfs left
// it empty (agency_id cell blank) or synthesized "<name>_id" (column omitted).
// That matches Java's GtfsReader and keeps Maglev's agency_code IDs resolvable
// (#1607). An explicit agency_id that happens to equal name+"_id" is rewritten
// too — go-gtfs does not distinguish that from a synthesized ID. Agency names
// that contain "_" still break ExtractAgencyIDAndCodeID, same as in Java.
//
// Skip the rewrite when another agency already uses the target name as its Id:
// CreateAgency is INSERT OR REPLACE, so a collision would silently overwrite
// the explicit row and leave routes pointing at the wrong agency.
func normalizeMissingAgencyIDs(agencies []gtfs.Agency) {
	occupied := make(map[string]struct{}, len(agencies))
	for i := range agencies {
		if id := agencies[i].Id; id != "" {
			occupied[id] = struct{}{}
		}
	}
	for i := range agencies {
		agency := &agencies[i]
		if agency.Id != "" && agency.Id != agency.Name+"_id" {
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
	normalizeMissingAgencyIDs(stream.Static.Agencies)

	stopTimesProblem, err := storedStopTimesProblem(stream, logger)
	if err != nil {
		return nil, err
	}

	if err := validateAndFilterGTFSData(stream.Static, logger, stopTimesProblem); err != nil {
		return nil, fmt.Errorf("GTFS validation failed: %w", err)
	}

	return &GtfsData{Static: stream.Static, Hash: feed.Hash, Source: feed.Source, stream: stream}, nil
}

// storedStopTimesProblem returns the stop-times problem function for a
// streamed feed. For most feeds it checks the total stop-time count; for
// feeds with coordinate-less stops it pre-counts the stop times that will be
// stored and uses those counts instead, because StoreGtfsData skips those
// stops and so drops the stop times that reference them.
func storedStopTimesProblem(stream *gtfs.StaticStream, logger *slog.Logger) (func(int) string, error) {
	if !hasCoordinatelessStops(stream.Static) {
		return streamedStopTimesProblem(stream), nil
	}
	counts, skipped, err := storedStopTimeCounts(stream)
	if err != nil {
		return nil, fmt.Errorf("error reading stop times: %w", err)
	}
	if skipped > 0 {
		logger.Warn("skipping stop times referencing stops without coordinates",
			slog.Int("stop_times", skipped))
	}
	return storedStopTimesCountProblem(counts), nil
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

// storedStopTimeCounts counts each trip's stop times that will be stored, by
// index in Static.Trips, along with how many reference a stop without
// coordinates and so are skipped.
func storedStopTimeCounts(stream *gtfs.StaticStream) (counts []int, skipped int, err error) {
	counts = make([]int, len(stream.Static.Trips))
	err = stream.EachTripStopTimes(func(tripIndex int, stopTimes []gtfs.ScheduledStopTime) error {
		for _, stopTime := range stopTimes {
			if isStoredStopTime(stopTime) {
				counts[tripIndex]++
			} else {
				skipped++
			}
		}
		return nil
	})
	return counts, skipped, err
}

// storedStopTimesCountProblem is streamedStopTimesProblem for a feed with
// coordinate-less stops: a trip needs minStopTimesPerTrip stop times that
// will be stored.
func storedStopTimesCountProblem(counts []int) func(tripIndex int) string {
	return func(tripIndex int) string {
		if counts[tripIndex] < minStopTimesPerTrip {
			return tooFewStoredStopTimesProblem
		}
		return ""
	}
}

// isStoredStopTime reports whether a stop time will be stored: one that
// serves a location or location group (no stop), or a stop with coordinates.
func isStoredStopTime(stopTime gtfs.ScheduledStopTime) bool {
	return stopTime.Stop == nil || stopHasCoordinates(stopTime.Stop)
}

// storedStopTimes returns the stop times that will be stored, dropping those
// that reference a stop without coordinates. It returns stopTimes itself when
// every row is kept.
func storedStopTimes(stopTimes []gtfs.ScheduledStopTime) []gtfs.ScheduledStopTime {
	for i := range stopTimes {
		if isStoredStopTime(stopTimes[i]) {
			continue
		}
		stored := slices.Clone(stopTimes[:i])
		for _, stopTime := range stopTimes[i+1:] {
			if isStoredStopTime(stopTime) {
				stored = append(stored, stopTime)
			}
		}
		return stored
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
	// flexTrips holds a copy of every stored trip with a flex record, its
	// stop times included, once stopTimes has been read to the end. The flex
	// import needs a trip's windowed and timed records together, and a flex
	// feed has few such trips.
	flexTrips []gtfs.ScheduledTrip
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

// stopTimes yields the timed stop times of the stored trips, one trip at a
// time, and records each trip's ends. A trip with fewer than
// minStopTimesPerTrip timed records, such as a flex trip with only windowed
// records or a deviated trip with one timed stop, has no fixed-route
// schedule: it is stored as flex-only, with no stop_times and no ends, so the
// block indexes skip it.
func (r *feedRows) stopTimes() iter.Seq[CreateStopTimeParams] {
	return func(yield func(CreateStopTimeParams) bool) {
		err := r.stream.EachTripStopTimes(func(tripIndex int, stopTimes []gtfs.ScheduledStopTime) error {
			trip := r.stream.Trip(tripIndex)
			if !r.storedTrips[trip.ID] {
				return nil
			}
			stopTimes = storedStopTimes(stopTimes)
			r.keepFlexTrip(trip, stopTimes)
			timed := timedStopTimes(stopTimes)
			if len(timed) < minStopTimesPerTrip {
				return nil
			}
			r.tripEnds = append(r.tripEnds, newTripEnds(trip, timed[0], timed[len(timed)-1]))
			for _, stopTime := range timed {
				if !yield(stopTimeParams(trip.ID, stopTime)) {
					return errStopped
				}
			}
			return nil
		})
		r.recordError(err)
	}
}

// keepFlexTrip keeps a copy of trip, with its stop times, when it has a flex
// record.
func (r *feedRows) keepFlexTrip(trip *gtfs.ScheduledTrip, stopTimes []gtfs.ScheduledStopTime) {
	if !slices.ContainsFunc(stopTimes, gtfs.ScheduledStopTime.IsFlex) {
		return
	}
	flexTrip := *trip
	flexTrip.StopTimes = slices.Clone(stopTimes)
	r.flexTrips = append(r.flexTrips, flexTrip)
}

// flexStatic returns static with only the flex trips, each with its stop
// times, for the flex import. Call it after stopTimes has been read to the
// end.
func (r *feedRows) flexStatic(static *gtfs.Static) *gtfs.Static {
	flex := *static
	flex.Trips = r.flexTrips
	return &flex
}

// shapes yields the points of every shape, one shape at a time.
func (r *feedRows) shapes() iter.Seq[CreateShapeParams] {
	return func(yield func(CreateShapeParams) bool) {
		err := r.stream.EachShape(func(shape gtfs.Shape) error {
			for idx, point := range shape.Points {
				if !yield(shapePointParams(shape.ID, idx, point)) {
					return errStopped
				}
			}
			return nil
		})
		r.recordError(err)
	}
}

func (r *feedRows) recordError(err error) {
	if err != nil && !errors.Is(err, errStopped) && r.err == nil {
		r.err = err
	}
}
