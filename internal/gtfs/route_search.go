package gtfs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/utils"
)

// splitSearchTerms lowercases input and splits it on whitespace. A null character
// counts as whitespace, because FTS5 stops reading the query there.
func splitSearchTerms(input string) []string {
	return strings.Fields(strings.ReplaceAll(strings.ToLower(input), "\x00", " "))
}

// buildRouteSearchQuery normalizes user input into an FTS5-safe prefix search query.
// Terms are ORed together to match legacy Java's default Lucene operator
// (QueryParserBase defaults to OR_OPERATOR, and RouteCollectionSearchServiceImpl
// never overrides it), so a query where only some terms match still returns those
// partial matches instead of nothing.
func buildRouteSearchQuery(input string) string {
	terms := splitSearchTerms(input)
	safeTerms := make([]string, 0, len(terms))

	for _, term := range terms {
		trimmed := strings.TrimSpace(term)
		// FTS5 tokenizes punctuation-only terms (e.g. "%") to nothing, which
		// raises a syntax error at query time rather than just matching nothing.
		if trimmed == "" || !utils.ContainsLetterOrDigit(trimmed) {
			continue
		}
		escaped := strings.ReplaceAll(trimmed, `"`, `""`)
		safeTerms = append(safeTerms, `"`+escaped+`"*`)
	}

	if len(safeTerms) == 0 {
		return ""
	}

	return strings.Join(safeTerms, " OR ")
}

// buildRoutePhraseQuery builds the search/route query. Java's search/route
// looks the input up in an index of every word prefix and every whole-name
// prefix of a route's long name (BundleSearchServiceImpl.splitParts). So a
// multi-word input matches only names that start with that phrase; it is
// never ORed. A single word keeps the prefix match of buildRouteSearchQuery.
// Separators such as " - " drop out because FTS5 tokenizes them to nothing.
func buildRoutePhraseQuery(input string) string {
	var terms []string
	for _, term := range splitSearchTerms(input) {
		if utils.ContainsLetterOrDigit(term) {
			terms = append(terms, strings.ReplaceAll(term, `"`, `""`))
		}
	}

	switch len(terms) {
	case 0:
		return ""
	case 1:
		return `"` + terms[0] + `"*`
	}
	// "^" anchors the phrase to the start of a column, like a whole-name prefix key.
	return `^"` + strings.Join(terms, " ") + `"*`
}

// SearchRoutes performs a full text search against routes using SQLite FTS5.
// Multi-word input matches routes that contain any of the words.
func (manager *Manager) SearchRoutes(ctx context.Context, input string, maxCount int) ([]gtfsdb.Route, error) {
	return manager.searchRoutes(ctx, input, buildRouteSearchQuery(input), maxCount)
}

// SearchRoutesByPhrase is SearchRoutes for search/route: multi-word input
// matches only routes whose name starts with that phrase.
func (manager *Manager) SearchRoutesByPhrase(ctx context.Context, input string, maxCount int) ([]gtfsdb.Route, error) {
	return manager.searchRoutes(ctx, input, buildRoutePhraseQuery(input), maxCount)
}

func (manager *Manager) searchRoutes(ctx context.Context, input, query string, maxCount int) ([]gtfsdb.Route, error) {
	limit := maxCount
	if limit <= 0 {
		limit = 20
	}

	if query == "" {
		return []gtfsdb.Route{}, nil
	}

	reqLogger := logging.ForComponent(ctx, "route_search")
	reqLogger.Debug("route search", slog.String("input", input), slog.String("query", query), slog.Int("limit", limit))

	routes, err := manager.GtfsDB.Queries.SearchRoutesByFullText(ctx, gtfsdb.SearchRoutesByFullTextParams{
		Query: query,
		Limit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("route search failed for query %q: %w", query, err)
	}
	return routes, nil
}
