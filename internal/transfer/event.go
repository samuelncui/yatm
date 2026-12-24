package transfer

// EventHandler observes the events of one run. The engine calls it from one goroutine and never
// concurrently, so a handler may keep unguarded state between events. WithEventHandler is
// last-wins, so a run has at most one handler.
type EventHandler func(Event)

// Event is one observation of a run's progress.
type Event interface {
	iEvent()
}

// EventUpdateCount reports the indexed totals of the items submitted so far; Finished marks the
// totals of the whole feed.
type EventUpdateCount struct {
	Bytes, Files int64
	Finished     bool
}

func (*EventUpdateCount) iEvent() {}

// EventUpdateProgress reports the bytes and files the copy stage has consumed so far; Finished
// marks its last report.
type EventUpdateProgress struct {
	Bytes, Files int64
	Finished     bool
}

func (*EventUpdateProgress) iEvent() {}

// EventSignatureCacheSummary reports the aggregate signature-cache activity of one run once its
// pipeline ends; a run whose hash policy produces no hash reports none.
type EventSignatureCacheSummary struct {
	Summary SignatureCacheSummary
}

func (*EventSignatureCacheSummary) iEvent() {}
