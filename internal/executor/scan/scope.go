package scan

// Scope describes one selected range during an execution attempt.
type Scope struct {
	LocationID int64
	Path       string
	// Unlisted is set when a Media Scan's listing stopped early or skipped an entry: a recorded copy
	// the listing did not report is unread, not gone.
	Unlisted bool
	// Skipped holds the entries a Media Scan's listing skipped, each with its reason. The comparison
	// reports each as an unread entry, which makes the result incomplete.
	Skipped []SkippedEntry
	// series is a Media Scan's check of a recorded Media series member, nil for any other source.
	series *seriesCheck
}

// SkippedEntry is an entry the listing could not read, skipped with what lies below it, or the
// place where the listing stopped.
type SkippedEntry struct {
	Path   string
	Reason string
}
