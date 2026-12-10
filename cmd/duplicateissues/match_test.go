package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindMatches(t *testing.T) {
	current := Issue{
		Number: 100,
		Title:  "Trip references missing after GTFS reload",
		Body:   "After reloading GTFS, trip references on blocks are empty and arrivals fail.",
	}
	candidates := []Issue{
		{
			Number: 10,
			Title:  "Trip references missing after GTFS reload",
			Body:   "After reloading GTFS, trip references on blocks are empty and arrivals fail.",
			State:  "open",
		},
		{
			Number: 11,
			Title:  "Trip references missing after GTFS reload on blocks",
			Body:   "After reloading GTFS feeds, trip references on blocks stay empty and arrivals fail to resolve.",
			State:  "closed",
		},
		{
			Number: 12,
			Title:  "Docker compose port conflict on startup",
			Body:   "Local docker-compose fails because port 8080 is already bound.",
			State:  "open",
		},
		{
			Number: 100,
			Title:  "Trip references missing after GTFS reload",
			Body:   "self should be skipped",
			State:  "open",
		},
		{
			Number: 13,
			Title:  "",
			Body:   "empty title skipped",
		},
		{
			Number: 0,
			Title:  "invalid number",
		},
	}

	matches := FindMatches(current, candidates, 0.35, 5)
	require.NotEmpty(t, matches)
	assert.Equal(t, 10, matches[0].Issue.Number)
	assert.GreaterOrEqual(t, matches[0].Score, matches[len(matches)-1].Score)

	numbers := make([]int, 0, len(matches))
	for _, m := range matches {
		numbers = append(numbers, m.Issue.Number)
		assert.NotEqual(t, 100, m.Issue.Number)
		assert.NotEqual(t, 12, m.Issue.Number)
		assert.GreaterOrEqual(t, m.Score, 0.35)
	}
	assert.Contains(t, numbers, 10)
	assert.Contains(t, numbers, 11)
	assert.NotContains(t, numbers, 12)
}

func TestFindMatchesMaxAndThreshold(t *testing.T) {
	current := Issue{Number: 1, Title: "arrival time wrong at stop", Body: "arrivals show stale times"}
	candidates := []Issue{
		{Number: 2, Title: "arrival time wrong at stop", Body: "arrivals show stale times"},
		{Number: 3, Title: "arrival times incorrect for stop", Body: "stale arrival times displayed"},
		{Number: 4, Title: "arrival clock skew at stop", Body: "arrivals appear stale"},
	}

	assert.Nil(t, FindMatches(current, candidates, 0.35, 0))
	// Exact title+body duplicate scores 1.0; a threshold above that yields nothing.
	assert.Empty(t, FindMatches(current, candidates, 1.01, 5))

	matches := FindMatches(current, candidates, 0.2, 2)
	require.Len(t, matches, 2)
	assert.GreaterOrEqual(t, matches[0].Score, matches[1].Score)
}

func TestScoreSimilarityBodyTruncation(t *testing.T) {
	noise := strings.Repeat("stacktrace line about unrelated panic details ", 200)
	current := Issue{
		Number: 1,
		Title:  "shape cache miss",
		Body:   "shape cache miss on cold start\n" + noise,
	}
	similar := Issue{
		Number: 2,
		Title:  "shape cache miss",
		Body:   "shape cache miss on cold start",
	}
	unrelated := Issue{
		Number: 3,
		Title:  "unrelated title about billing",
		Body:   noise,
	}

	similarScore := scoreSimilarity(current, similar)
	unrelatedScore := scoreSimilarity(current, unrelated)
	assert.Greater(t, similarScore, unrelatedScore)
	assert.Greater(t, similarScore, 0.5)
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "abc", truncate("abc", 10))
	assert.Equal(t, "ab", truncate("abc", 2))
}
