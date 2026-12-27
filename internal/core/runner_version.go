package core

import "regexp"

// GitHub stops giving jobs to runner versions it no longer supports. The runner
// then registers, prints this message and exits, usually with code 0:
//
//	An error occurred: Runner version v2.337.0 is deprecated and cannot receive messages.
var (
	deprecatedRunnerPattern = regexp.MustCompile(`(?i)\brunner version v?(\d{1,4}\.\d{1,5}\.\d{1,5}) is (?:deprecated|too old|no longer supported)\b`)
	runnerJobPattern        = regexp.MustCompile(`(?i)running job:`)
	deprecatedDetailPattern = regexp.MustCompile(`^runner version (\d{1,4}\.\d{1,5}\.\d{1,5}) is deprecated: `)
)

// DeprecatedRunnerDetail is the fixed text a provider reports instead of the
// runner's own output. An older control plane shows it as the failure reason.
func DeprecatedRunnerDetail(version string) string {
	return "runner version " + version + " is deprecated: GitHub gives it no jobs, so the runner exited; update the runner"
}

// DeprecatedRunnerVersion returns the version in a DeprecatedRunnerDetail text.
func DeprecatedRunnerVersion(detail string) (string, bool) {
	match := deprecatedDetailPattern.FindStringSubmatch(detail)
	if match == nil || detail != DeprecatedRunnerDetail(match[1]) {
		return "", false
	}
	return match[1], true
}

// DetectDeprecatedRunner looks for GitHub's refusal in a runner's own output
// and returns the refused version. The output must be complete: the search stops
// where a job begins, because the rest may be the job's own text, and a tail
// may no longer show where that was.
func DetectDeprecatedRunner(output string) (string, bool) {
	if job := runnerJobPattern.FindStringIndex(output); job != nil {
		output = output[:job[0]]
	}
	match := deprecatedRunnerPattern.FindStringSubmatch(output)
	if match == nil {
		return "", false
	}
	return match[1], true
}
