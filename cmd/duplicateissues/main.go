// Command duplicateissues ranks existing Maglev issues against a newly
// opened or edited issue and prints an advisory Markdown comment when
// potential duplicates are found.
//
//	go run ./cmd/duplicateissues \
//	  -issue-number 123 -issue-title "..." -issue-body body.md \
//	  -candidates candidates.json [-threshold 0.35] [-max 5]
//
// Exit 0 prints the comment (or nothing when there are no matches). Exit 2
// is a usage or input error. The workflow creates or updates a sticky issue
// comment from the printed body; it never closes or labels the issue.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

const (
	exitOK     = 0
	exitErrors = 2

	defaultThreshold = 0.35
	defaultMax       = 5
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("duplicateissues", flag.ContinueOnError)
	flags.SetOutput(stderr)
	issueNumber := flags.Int("issue-number", 0, "number of the issue being checked")
	issueTitle := flags.String("issue-title", "", "title of the issue being checked")
	issueBodyPath := flags.String("issue-body", "", "path to a file holding the issue body")
	candidatesPath := flags.String("candidates", "", "path to JSON array of candidate issues")
	threshold := flags.Float64("threshold", defaultThreshold, "minimum similarity score in [0,1]")
	maxResults := flags.Int("max", defaultMax, "maximum matches to report")
	if err := flags.Parse(args); err != nil {
		return exitErrors
	}
	if *issueNumber <= 0 || strings.TrimSpace(*issueTitle) == "" || *issueBodyPath == "" || *candidatesPath == "" {
		fmt.Fprintln(stderr, "-issue-number, -issue-title, -issue-body, and -candidates are required")
		return exitErrors
	}
	if math.IsNaN(*threshold) || *threshold < 0 || *threshold > 1 {
		fmt.Fprintln(stderr, "-threshold must be between 0 and 1")
		return exitErrors
	}
	if *maxResults <= 0 {
		fmt.Fprintln(stderr, "-max must be positive")
		return exitErrors
	}

	body, err := os.ReadFile(*issueBodyPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitErrors
	}
	candidatesRaw, err := os.ReadFile(*candidatesPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitErrors
	}
	var candidates []Issue
	if err := json.Unmarshal(candidatesRaw, &candidates); err != nil {
		fmt.Fprintf(stderr, "candidates: %v\n", err)
		return exitErrors
	}

	current := Issue{
		Number: *issueNumber,
		Title:  *issueTitle,
		Body:   string(body),
	}
	matches := FindMatches(current, candidates, *threshold, *maxResults)
	if _, err := fmt.Fprint(stdout, RenderComment(matches)); err != nil {
		fmt.Fprintln(stderr, err)
		return exitErrors
	}
	return exitOK
}
