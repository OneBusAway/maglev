package main

import "strings"

// Issue is one GitHub issue considered for duplicate matching.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
}

// Match is a ranked candidate with a similarity score in [0, 1].
type Match struct {
	Issue Issue
	Score float64
}

const (
	// titleWeight keeps title similarity dominant; bodies are noisier and
	// often share boilerplate from issue templates.
	titleWeight = 0.75
	bodyWeight  = 0.25

	// bodyTokenLimit caps how much body text we score so long dumps of logs
	// or stack traces don't drown out the description.
	bodyTokenLimit = 4000
)

// scoreSimilarity returns a weighted Jaccard score for two issues.
func scoreSimilarity(current, candidate Issue) float64 {
	titleScore := jaccard(tokenize(current.Title), tokenize(candidate.Title))
	bodyScore := jaccard(
		tokenize(truncate(current.Body, bodyTokenLimit)),
		tokenize(truncate(candidate.Body, bodyTokenLimit)),
	)
	return titleWeight*titleScore + bodyWeight*bodyScore
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// FindMatches ranks candidates against current and returns those at or above
// threshold, highest score first, capped at maxResults. The current issue
// number is skipped when present in candidates. Pull-request-shaped records
// should already be filtered out by the workflow before calling this.
func FindMatches(current Issue, candidates []Issue, threshold float64, maxResults int) []Match {
	if maxResults <= 0 {
		return nil
	}
	matches := make([]Match, 0)
	for _, candidate := range candidates {
		if candidate.Number == 0 || candidate.Number == current.Number {
			continue
		}
		if strings.TrimSpace(candidate.Title) == "" {
			continue
		}
		score := scoreSimilarity(current, candidate)
		if score < threshold {
			continue
		}
		matches = append(matches, Match{Issue: candidate, Score: score})
	}

	// Insertion sort is fine: maxResults is small and candidate lists are
	// capped by the workflow for API rate limits.
	for i := 1; i < len(matches); i++ {
		j := i
		for j > 0 && matches[j].Score > matches[j-1].Score {
			matches[j], matches[j-1] = matches[j-1], matches[j]
			j--
		}
	}
	if len(matches) > maxResults {
		matches = matches[:maxResults]
	}
	return matches
}
