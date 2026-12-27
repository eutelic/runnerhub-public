package provider

import (
	"io"
	"os"
)

// MaxRunnerOutput bounds the output that is searched for GitHub's refusal of a
// runner. The log of a refused runner is under 20 KiB. Longer output is not
// searched at all: without its start, a job's text could pass for the runner's.
const MaxRunnerOutput = 256 << 10

// ReadRunnerOutput returns a worker's whole output file, or "" if it cannot be
// read or is longer than MaxRunnerOutput. The text is unredacted and must not
// leave the provider.
func ReadRunnerOutput(path string) string {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return "" // Opening a pipe that a job left here would block.
	}
	f, err := os.Open(path) // #nosec G304 -- a fixed name in the provider's own state directory.
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxRunnerOutput+1))
	if err != nil || len(raw) > MaxRunnerOutput {
		return ""
	}
	return string(raw)
}
