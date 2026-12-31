package gtfs

import (
	"context"
	"log/slog"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
)

// SearchRoutes performs a full text search against routes.
// Terms are ORed together to match legacy Java's default Lucene operator
// (QueryParserBase defaults to OR_OPERATOR, and RouteCollectionSearchServiceImpl
// never overrides it), so a query where only some terms match still returns those
// partial matches instead of nothing.
func (manager *Manager) SearchRoutes(ctx context.Context, input string, maxCount int) ([]gtfsdb.Route, error) {
	return manager.searchRoutes(ctx, input, gtfsdb.SearchRequest{
		Query:       input,
		Operator:    gtfsdb.SearchOperatorOr,
		PrefixMatch: true,
	}, maxCount)
}

// SearchRoutesByPhrase is SearchRoutes for search/route. Java's search/route
// looks the input up in an index of every word prefix and every whole-name
// prefix of a route's long name (BundleSearchServiceImpl.splitParts), so a
// multi-word input matches only routes whose name starts with that phrase; it
// is never ORed. A single word keeps the prefix match of SearchRoutes.
func (manager *Manager) SearchRoutesByPhrase(ctx context.Context, input string, maxCount int) ([]gtfsdb.Route, error) {
	return manager.searchRoutes(ctx, input, gtfsdb.SearchRequest{
		Query:       input,
		Operator:    gtfsdb.SearchOperatorPhrase,
		PrefixMatch: true,
	}, maxCount)
}

func (manager *Manager) searchRoutes(ctx context.Context, input string, req gtfsdb.SearchRequest, maxCount int) ([]gtfsdb.Route, error) {
	limit := maxCount
	if limit <= 0 {
		limit = 20
	}
	req.Limit = int64(limit)

	reqLogger := logging.ForComponent(ctx, "route_search")
	reqLogger.Debug("route search", slog.String("input", input), slog.Int("limit", limit))

	return manager.GtfsDB.Queries.SearchRoutes(ctx, req)
}
