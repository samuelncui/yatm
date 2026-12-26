package entity

// Request limits that both the service and its clients apply.
const (
	// MaxJobResultPageSize bounds every Job manifest result page.
	MaxJobResultPageSize = 1000
	// MaxMediaPositionPageSize bounds one page of the Positions of a Media.
	MaxMediaPositionPageSize = 1000
	// MaxFileSearchLimit bounds one page of a File search.
	MaxFileSearchLimit = 500
	// MaxCompressionWorkers bounds the compressing goroutines of one write.
	MaxCompressionWorkers = 256
	// MaxCompressionFrameMiB is the largest compression frame: the largest window `zstd -d` decodes
	// without options.
	MaxCompressionFrameMiB = 128
)
