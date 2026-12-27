package fleet

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

const (
	// RunnerSupportWindow is how long GitHub supports a runner version once a
	// newer one is available, when automatic updates are off, as RunnerHub sets
	// them. It is not used for GitHub Enterprise Server, whose documentation
	// gives another limit for each release:
	// https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners
	RunnerSupportWindow = 63 * 24 * time.Hour
	// RunnerSupportWarning is how long before the end of support to warn.
	RunnerSupportWarning = 21 * 24 * time.Hour
)

// Support status of a pool's runner version.
const (
	RunnerSupportCurrent  = "current"  // no newer release
	RunnerSupportOutdated = "outdated" // a newer release exists
	RunnerSupportEnding   = "ending"   // support ends within RunnerSupportWarning
	RunnerSupportEnded    = "ended"    // only by GitHub's own schedule
	RunnerSupportRefused  = "refused"  // GitHub refused a worker
	RunnerSupportUnknown  = "unknown"
)

// RunnerRelease is one published actions/runner release.
type RunnerRelease struct {
	Version     string    `json:"version"`
	PublishedAt time.Time `json:"publishedAt"`
}

// RunnerSchedule is GitHub's end-of-life schedule for one runner version. A
// zero EndsAt means that GitHub has not set a date.
type RunnerSchedule struct {
	TriedAt time.Time `json:"triedAt"`
	KnownAt time.Time `json:"knownAt,omitzero"`
	EndsAt  time.Time `json:"endsAt,omitzero"`
	// Failures counts the attempts in a row without an answer.
	Failures int `json:"failures,omitempty"`
}

// RunnerReleases is what RunnerHub last learned from GitHub.
type RunnerReleases struct {
	TriedAt   time.Time                 `json:"triedAt,omitzero"`
	KnownAt   time.Time                 `json:"knownAt,omitzero"`
	Releases  []RunnerRelease           `json:"releases,omitempty"`
	Schedules map[string]RunnerSchedule `json:"schedules,omitempty"`
	// Failures counts the attempts in a row without an answer.
	Failures int `json:"failures,omitempty"`
	// NoEstimates leaves out dates that GitHub did not give.
	NoEstimates bool `json:"-"`
}

// RunnerVersion describes the runner that one or more pools use.
type RunnerVersion struct {
	Source  string   `json:"-"`
	Image   string   `json:"image,omitempty"` // empty where the host supplies the runner
	Host    string   `json:"host,omitempty"`  // the name of that host, once a worker ran there
	PoolIDs []string `json:"poolIds"`
	Pools   []string `json:"pools"`
	Version string   `json:"version,omitempty"`
	// ReleasedAt and AgeDays describe Version; LatestVersion is GitHub's newest.
	ReleasedAt    time.Time `json:"releasedAt,omitzero"`
	AgeDays       int       `json:"ageDays,omitempty"`
	LatestVersion string    `json:"latestVersion,omitempty"`
	// SupportEndsAt is estimated from release dates unless GitHub's own schedule
	// for this version is known.
	SupportEndsAt        time.Time `json:"supportEndsAt,omitzero"`
	SupportEndsEstimated bool      `json:"supportEndsEstimated,omitempty"`
	Status               string    `json:"status"`
}

var (
	runnerVersionPattern = regexp.MustCompile(`^(\d{1,4})\.(\d{1,5})\.(\d{1,5})$`)
	// Only the official repository's tags are known to be runner versions.
	runnerImageTagPattern = regexp.MustCompile(`(?:^|/)actions-runner:v?(\d{1,4}\.\d{1,5}\.\d{1,5})(?:@sha256:[0-9a-f]{64})?$`)
)

// ParseRunnerVersion returns the version without a leading "v", or "".
func ParseRunnerVersion(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if !runnerVersionPattern.MatchString(v) {
		return ""
	}
	return v
}

// CompareRunnerVersions orders two versions returned by ParseRunnerVersion.
func CompareRunnerVersions(a, b string) int {
	x, y := runnerVersionPattern.FindStringSubmatch(a), runnerVersionPattern.FindStringSubmatch(b)
	if x == nil || y == nil {
		return cmp.Compare(a, b)
	}
	for i := 1; i < len(x); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if c := cmp.Compare(m, n); c != 0 {
			return c
		}
	}
	return 0
}

// RunnerVersions reports the runner of every enabled pool: one entry for each
// image, and one for each host that supplied a runner to recent workers. The
// version comes from the most recent worker that GitHub or the runner named one
// for, and otherwise from the official image's tag.
func RunnerVersions(pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, known RunnerReleases, now time.Time) []RunnerVersion {
	bySource := map[string]*RunnerVersion{}
	hostSources := runnerHostSources(hosts, workers)
	for _, p := range pools {
		if p.ScaleSetDisabled {
			continue
		}
		var uses []RunnerVersion
		if image := core.RunnerImage(p.Isolation, p.Image); image != "" {
			uses = []RunnerVersion{{Source: core.RunnerImageSource(image), Image: image}}
			if match := runnerImageTagPattern.FindStringSubmatch(image); match != nil {
				uses[0].Version = match[1]
			}
		} else if uses = hostSources[hostRunnerPool{p.ID, p.Isolation}]; len(uses) == 0 {
			uses = []RunnerVersion{{Source: "pool:" + p.ID}}
		}
		for _, use := range uses {
			v := bySource[use.Source]
			if v == nil {
				v = &use
				bySource[use.Source] = v
			}
			v.PoolIDs = append(v.PoolIDs, p.ID)
			v.Pools = append(v.Pools, cmp.Or(p.Name, p.ID))
		}
	}
	seenAt := map[string]time.Time{}
	for _, w := range workers {
		source := core.RunnerSource(w)
		version := ParseRunnerVersion(cmp.Or(w.RefusedRunnerVersion, w.GitHubRunnerVersion))
		if v := bySource[source]; v != nil && version != "" && w.CreatedAt.After(seenAt[source]) {
			v.Version, seenAt[source] = version, w.CreatedAt
		}
	}
	refusals := core.RunnerRefusals(workers, now)
	out := make([]RunnerVersion, 0, len(bySource))
	for source, v := range bySource {
		v.assess(known, now)
		if r, refused := refusals[source]; refused && now.Sub(r.LastAt) < runtimeFailureWindow {
			v.Status = RunnerSupportRefused
		}
		out = append(out, *v)
	}
	slices.SortFunc(out, func(a, b RunnerVersion) int { return cmp.Compare(a.Source, b.Source) })
	return out
}

type hostRunnerPool struct {
	poolID    string
	isolation core.IsolationMode
}

// runnerHostSources lists the hosts that supplied a runner to each pool.
func runnerHostSources(hosts []core.Host, workers []core.Worker) map[hostRunnerPool][]RunnerVersion {
	names := map[string]string{}
	for _, h := range hosts {
		if h.State != core.HostArchived {
			names[h.ID] = cmp.Or(h.Name, h.ID)
		}
	}
	out := map[hostRunnerPool][]RunnerVersion{}
	for _, w := range workers {
		name, ok := names[w.HostID]
		if !ok || core.RunnerImage(w.Isolation, w.Image) != "" {
			continue
		}
		key, source := hostRunnerPool{w.PoolID, w.Isolation}, core.RunnerSource(w)
		if !slices.ContainsFunc(out[key], func(v RunnerVersion) bool { return v.Source == source }) {
			out[key] = append(out[key], RunnerVersion{Source: source, Host: name})
		}
	}
	return out
}

func (v *RunnerVersion) assess(known RunnerReleases, now time.Time) {
	v.Status = RunnerSupportUnknown
	var superseded time.Time
	for _, r := range known.Releases {
		if v.LatestVersion == "" || CompareRunnerVersions(r.Version, v.LatestVersion) > 0 {
			v.LatestVersion = r.Version
		}
		if v.Version == "" {
			continue
		}
		switch c := CompareRunnerVersions(r.Version, v.Version); {
		case c == 0:
			v.ReleasedAt = r.PublishedAt
			v.AgeDays = max(0, int(now.Sub(r.PublishedAt)/(24*time.Hour)))
		case c > 0 && (superseded.IsZero() || r.PublishedAt.Before(superseded)):
			superseded = r.PublishedAt
		}
	}
	if v.Version == "" {
		return
	}
	schedule := known.Schedules[v.Version]
	switch {
	case !schedule.KnownAt.IsZero():
		v.SupportEndsAt = schedule.EndsAt
	case !superseded.IsZero() && !known.NoEstimates:
		// A version can become available later than its release date. The real end
		// was one to two weeks after this estimate for 2.336.0 to 2.338.0.
		v.SupportEndsAt, v.SupportEndsEstimated = superseded.Add(RunnerSupportWindow), true
	case len(known.Releases) == 0:
		return
	}
	switch {
	case !v.SupportEndsAt.IsZero() && !now.Before(v.SupportEndsAt) && !v.SupportEndsEstimated:
		v.Status = RunnerSupportEnded
	case !v.SupportEndsAt.IsZero() && v.SupportEndsAt.Sub(now) <= RunnerSupportWarning:
		v.Status = RunnerSupportEnding
	case !superseded.IsZero():
		v.Status = RunnerSupportOutdated
	default:
		v.Status = RunnerSupportCurrent
	}
}
