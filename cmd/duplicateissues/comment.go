package main

import (
	"fmt"
	"strings"
)

// reportMarker tags the bot comment so the workflow can find and update it
// instead of posting a new one each run.
const reportMarker = "<!-- maglev-duplicate-issue-detection -->"

// RenderComment builds the advisory Markdown comment. Callers should not post
// when matches is empty; updating an existing comment to empty content is the
// workflow's job (it deletes the sticky comment instead).
func RenderComment(matches []Match) string {
	if len(matches) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(reportMarker + "\n")
	b.WriteString("### Possible duplicate issues\n\n")
	b.WriteString("This is an automated suggestion based on title and description similarity. ")
	b.WriteString("It does **not** close or label this issue — please review the links ")
	b.WriteString("and decide whether any of them describe the same problem.\n\n")
	for _, m := range matches {
		pct := int(m.Score*100 + 0.5)
		title := sanitizeTitle(m.Issue.Title)
		fmt.Fprintf(&b, "- #%d %s (%s, %d%% similar)\n", m.Issue.Number, title, formatState(m.Issue.State), pct)
	}
	b.WriteString("\nIf none of these match, you can ignore this comment. ")
	b.WriteString("This comment updates when the issue title or body changes.\n")
	return b.String()
}

// sanitizeTitle keeps comment markup from carrying raw issue titles that
// could confuse Markdown (e.g. leading list markers or GFM links).
func sanitizeTitle(title string) string {
	title = strings.ReplaceAll(title, "\n", " ")
	title = strings.ReplaceAll(title, "\r", " ")
	title = strings.TrimSpace(title)
	if title == "" {
		return "(no title)"
	}
	return escapeMarkdown(title)
}

// formatState normalizes the GitHub issue state for the advisory line so
// reporters can tell whether a match is still open or already closed.
func formatState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "open":
		return "open"
	case "closed":
		return "closed"
	default:
		return "unknown"
	}
}

// escapeMarkdown backslash-escapes GFM punctuation, @mentions, and HTML
// delimiters so issue titles render as literal text.
func escapeMarkdown(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\', '`', '*', '_', '{', '}', '[', ']', '(', ')', '#', '+', '-', '.', '!', '@', '<', '>':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
