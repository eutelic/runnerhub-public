package core

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	minutesPerDay  = 24 * 60
	minutesPerWeek = 7 * minutesPerDay
	// MaxScheduleWindows bounds the work done each time a host is read.
	MaxScheduleWindows = 50
	// MaxMaintenanceReason is in characters.
	MaxMaintenanceReason = 200
)

var scheduleDays = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// AvailabilitySchedule lists the weekly windows in which a host takes new work.
// Times are wall-clock times in TimeZone, so windows follow its DST changes.
type AvailabilitySchedule struct {
	TimeZone string           `json:"timeZone"`
	Windows  []ScheduleWindow `json:"windows"`
}

// ScheduleWindow opens at Start on each of Days ("mon" to "sun") and closes at
// End. An End earlier than Start is on the next day. "24:00" ends at midnight.
type ScheduleWindow struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

// MaintenanceWindow is a single period, [Start, End), without new work.
type MaintenanceWindow struct {
	SavedAt time.Time `json:"savedAt,omitzero"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Reason  string    `json:"reason"`
}

const (
	UnavailableMaintenance = "maintenance"
	UnavailableSchedule    = "schedule"
	UnavailableSleep       = "sleep"
)

// HostUnavailability explains why a host's own settings keep new work off it
// at the moment. It says nothing about whether the host is reachable.
type HostUnavailability struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	// Until is zero if no end is known.
	Until time.Time `json:"until,omitzero"`
}

// UnavailableAt evaluates the maintenance window and schedule at now. Hosts
// with neither are always available. A schedule that cannot be evaluated keeps
// new work off the host, and so does a request to sleep until the host is
// offline: a sleeping host can be woken for work.
func (h Host) UnavailableAt(now time.Time) *HostUnavailability {
	if h.Sleep != nil && h.State != HostOffline {
		return &HostUnavailability{Kind: UnavailableSleep, Reason: "going to sleep because it was idle"}
	}
	if m := h.MaintenanceWindow; m != nil && !now.Before(m.Start) && now.Before(m.End) {
		return &HostUnavailability{
			Kind: UnavailableMaintenance, Until: m.End.UTC(),
			Reason: "in a maintenance window until " + m.End.UTC().Format("2006-01-02 15:04 MST") + " (" + m.Reason + ")",
		}
	}
	if h.AvailabilitySchedule == nil {
		return nil
	}
	open, next, err := h.AvailabilitySchedule.at(now)
	switch {
	case err != nil:
		return &HostUnavailability{Kind: UnavailableSchedule, Reason: "availability schedule cannot be evaluated: " + err.Error()}
	case open:
		return nil
	case next.IsZero():
		return &HostUnavailability{Kind: UnavailableSchedule, Reason: "outside its availability schedule"}
	}
	return &HostUnavailability{
		Kind: UnavailableSchedule, Until: next.UTC(),
		Reason: "outside its availability schedule until " + next.Format("Mon 2006-01-02 15:04 MST"),
	}
}

// UnavailableDuring returns the first time a host's own settings keep new work
// off it from start to end, or nil. Schedules change on whole minutes.
func (h Host) UnavailableDuring(start, end time.Time) *HostUnavailability {
	for t := start; t.Before(end); t = t.Add(time.Minute) {
		if u := h.UnavailableAt(t); u != nil {
			return u
		}
	}
	return h.UnavailableAt(end)
}

// IgnoreAvailability returns a copy of hosts without the effect of schedules and
// maintenance windows, for checks of what a host can run rather than when.
func IgnoreAvailability(hosts []Host) []Host {
	out := slices.Clone(hosts)
	for i := range out {
		out[i].Unavailable = nil
	}
	return out
}

// Validate normalizes the schedule and rejects unusable or overlapping windows.
func (s *AvailabilitySchedule) Validate() error {
	s.TimeZone = strings.TrimSpace(s.TimeZone)
	if _, err := loadZone(s.TimeZone); err != nil {
		return err
	}
	if len(s.Windows) == 0 {
		return errors.New("a schedule needs at least one window; remove the schedule to make the host always available")
	}
	if len(s.Windows) > MaxScheduleWindows {
		return fmt.Errorf("a schedule can have at most %d windows", MaxScheduleWindows)
	}
	type span struct {
		start, end int
		label      string
	}
	var spans []span
	for i := range s.Windows {
		w := &s.Windows[i]
		start, end, err := w.minutes()
		if err != nil {
			return fmt.Errorf("window %d: %w", i+1, err)
		}
		if len(w.Days) == 0 {
			return fmt.Errorf("window %d: choose at least one day", i+1)
		}
		seen := map[int]bool{}
		for j, name := range w.Days {
			name = strings.ToLower(strings.TrimSpace(name))
			day := slices.Index(scheduleDays, name)
			if day < 0 {
				return fmt.Errorf("window %d: unknown day %q; use mon, tue, wed, thu, fri, sat or sun", i+1, name)
			}
			if seen[day] {
				return fmt.Errorf("window %d: day %q is listed twice", i+1, name)
			}
			seen[day] = true
			w.Days[j] = name
			from, to := day*minutesPerDay+start, day*minutesPerDay+end
			label := fmt.Sprintf("%s %s-%s", name, w.Start, w.End)
			if to > minutesPerWeek { // Sunday night into Monday.
				spans = append(spans, span{0, to - minutesPerWeek, label})
				to = minutesPerWeek
			}
			spans = append(spans, span{from, to, label})
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start - b.start })
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return fmt.Errorf("windows overlap: %s and %s", spans[i-1].label, spans[i].label)
		}
	}
	return nil
}

// Validate normalizes the window and rejects one that could never apply.
func (m *MaintenanceWindow) Validate(now time.Time) error {
	m.Reason = strings.TrimSpace(m.Reason)
	switch {
	case m.Start.IsZero() || m.End.IsZero():
		return errors.New("maintenance start and end times are required")
	case !m.End.After(m.Start):
		return errors.New("maintenance must end after it starts")
	case !m.End.After(now):
		return errors.New("maintenance must end in the future")
	case m.Reason == "":
		return errors.New("a maintenance reason is required")
	case utf8.RuneCountInString(m.Reason) > MaxMaintenanceReason:
		return fmt.Errorf("the maintenance reason can have at most %d characters", MaxMaintenanceReason)
	case strings.ContainsFunc(m.Reason, unicode.IsControl):
		return errors.New("the maintenance reason must be a single line of text")
	}
	m.Start, m.End = m.Start.UTC(), m.End.UTC()
	return nil
}

// minutes returns the window relative to midnight on its starting day. The end
// is greater than a day's minutes when the window crosses midnight.
func (w ScheduleWindow) minutes() (start, end int, err error) {
	if start, err = parseClock(w.Start); err != nil {
		return 0, 0, err
	}
	if end, err = parseClock(w.End); err != nil {
		return 0, 0, err
	}
	switch {
	case start == minutesPerDay:
		return 0, 0, errors.New("a window cannot start at 24:00; use 00:00 on the next day")
	case start == end:
		return 0, 0, errors.New("start and end are the same; use 00:00 to 24:00 for a whole day")
	case end < start:
		end += minutesPerDay
	}
	return start, end, nil
}

func parseClock(v string) (int, error) {
	bad := fmt.Errorf("invalid time %q; use 24-hour HH:MM", v)
	if len(v) != 5 || v[2] != ':' {
		return 0, bad
	}
	h, errH := strconv.ParseUint(v[:2], 10, 8)
	m, errM := strconv.ParseUint(v[3:], 10, 8)
	if errH != nil || errM != nil || m > 59 || h > 24 || (h == 24 && m != 0) {
		return 0, bad
	}
	return int(h)*60 + int(m), nil
}

// zones caches parsed locations: hosts are read far more often than edited.
var zones sync.Map

func loadZone(name string) (*time.Location, error) {
	// LoadLocation accepts these two, but neither names a fixed zone.
	if name == "" || name == "Local" {
		return nil, errors.New("an IANA time zone such as Europe/Berlin is required")
	}
	if loc, ok := zones.Load(name); ok {
		return loc.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q", name)
	}
	zones.Store(name, loc)
	return loc, nil
}

// at reports whether the schedule is open at t. If it is closed, next is when
// it opens.
func (s AvailabilitySchedule) at(t time.Time) (open bool, next time.Time, err error) {
	loc, err := loadZone(s.TimeZone)
	if err != nil {
		return false, time.Time{}, err
	}
	local := t.In(loc)
	for _, w := range s.Windows {
		start, end, err := w.minutes()
		if err != nil {
			return false, time.Time{}, err
		}
		// Start before today for windows that cross midnight. Look two weeks
		// ahead because a DST change can remove one occurrence completely.
		for offset := -2; offset <= 15; offset++ {
			day := time.Date(local.Year(), local.Month(), local.Day()+offset, 0, 0, 0, 0, time.UTC)
			if !slices.Contains(w.Days, scheduleDays[(int(day.Weekday())+6)%7]) {
				continue
			}
			from, to := wallInstant(day, start, loc), wallInstant(day, end, loc)
			if !from.Before(to) {
				continue
			}
			if !t.Before(from) && t.Before(to) {
				return true, time.Time{}, nil
			}
			if from.After(t) && (next.IsZero() || from.Before(next)) {
				next = from
			}
		}
	}
	return false, next, nil
}

// wallInstant returns the first instant at which clocks in loc reach the given
// minute of day. A time skipped by a DST change maps to the change itself, and
// a repeated time to its first occurrence, so adjacent windows stay adjacent.
func wallInstant(day time.Time, minute int, loc *time.Location) time.Time {
	wall := day.Add(time.Duration(minute) * time.Minute)
	at := func(probe time.Time) time.Time {
		_, offset := probe.In(loc).Zone()
		return wall.Add(-time.Duration(offset) * time.Second).In(loc)
	}
	matches := func(t time.Time) bool {
		_, offset := t.Zone()
		return t.Add(time.Duration(offset) * time.Second).Equal(wall)
	}
	before, after := at(wall.Add(-24*time.Hour)), at(wall.Add(24*time.Hour))
	first, second := before, after
	if after.Before(before) {
		first, second = after, before
	}
	switch {
	case matches(first):
		return first
	case matches(second):
		return second
	}
	// Skipped: the later candidate lies just after the change.
	change, _ := second.ZoneBounds()
	if change.IsZero() {
		return second
	}
	return change
}
