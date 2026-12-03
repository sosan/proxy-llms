// Package rtk ports the TypeScript RTK filter system: autodetection of
// command-shaped tool output, individual compressors, the request-body
// compressor and the "caveman" system-prompt injector.
package rtk

// RTK limits, mirroring src/transformers/rtk/constants.ts.
const (
	// RawCap is the maximum tool-result size eligible for compression (10 MiB).
	RawCap = 10 * 1024 * 1024
	// MinCompressSize skips tiny blobs (measured in bytes/length).
	MinCompressSize = 500
	// DetectWindow is the number of leading bytes used by autodetection.
	DetectWindow = 1024

	// GitDiffHunkMaxLines caps the number of lines shown per diff hunk.
	GitDiffHunkMaxLines = 100
	// GitDiffContextKeep is the number of context lines kept around changes.
	GitDiffContextKeep = 3
	// DedupLineMax is the hard line cap of the dedup-log filter.
	DedupLineMax = 2000

	// GrepPerFileMax limits matches shown per file.
	GrepPerFileMax = 10
	// FindPerDirMax limits files shown per directory.
	FindPerDirMax = 10
	// FindTotalDirMax limits the number of directories shown.
	FindTotalDirMax = 20

	// StatusMaxFiles caps files listed per git-status category.
	StatusMaxFiles = 10
	// StatusMaxUntracked caps untracked files listed by git-status.
	StatusMaxUntracked = 10

	// LSExtSummaryTop is the number of extensions in the ls summary.
	LSExtSummaryTop = 5
	// TreeMaxLines caps tree output length.
	TreeMaxLines = 200

	// SearchListPerDirMax limits entries per directory in Cursor Glob output.
	SearchListPerDirMax = 10
	// SearchListTotalDirMax limits directories in Cursor Glob output.
	SearchListTotalDirMax = 20

	// SmartTruncateHead/Tail are the lines kept from each end of a blob.
	SmartTruncateHead = 120
	SmartTruncateTail = 60
	// SmartTruncateMinLines gates the head/tail truncation filters.
	SmartTruncateMinLines = 250

	// ReadNumberedMinHitRatio is the ratio of numbered lines required to
	// recognize a numbered file dump.
	ReadNumberedMinHitRatio = 0.7
)

// LSNoiseDirs are directory names always omitted from compact ls output.
var LSNoiseDirs = []string{
	"node_modules", ".git", "target", "__pycache__",
	".next", "dist", "build", ".venv", "venv",
	".cache", ".idea", ".vscode", ".DS_Store",
}

// Filter names used by the registry and by compression statistics.
const (
	FilterGitDiff       = "git-diff"
	FilterGitStatus     = "git-status"
	FilterGitLog        = "git-log"
	FilterGrep          = "grep"
	FilterFind          = "find"
	FilterLS            = "ls"
	FilterTree          = "tree"
	FilterDedupLog      = "dedup-log"
	FilterSmartTruncate = "smart-truncate"
	FilterReadNumbered  = "read-numbered"
	FilterSearchList    = "search-list"
	FilterBuildOutput   = "build-output"
)

// Caveman intensity levels.
const (
	CavemanLevelLite  = "lite"
	CavemanLevelFull  = "full"
	CavemanLevelUltra = "ultra"
)
