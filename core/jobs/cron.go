package jobs

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression: for each element of a date, the
// values that are allowed. Months are 0-11 and weekdays 0-6 (Sunday first), as in the
// cron-schedule package hound vendors — this is that algorithm, ported, so a
// pattern fires at the same instants under both runtimes.
type Schedule struct {
	seconds, minutes, hours, days, months, weekdays []int
}

type cronConstraint struct {
	min, max int
	aliases  map[string]string
}

var (
	secondConstraint = cronConstraint{min: 0, max: 59}
	minuteConstraint = cronConstraint{min: 0, max: 59}
	hourConstraint   = cronConstraint{min: 0, max: 23}
	dayConstraint    = cronConstraint{min: 1, max: 31}
	monthConstraint  = cronConstraint{min: 1, max: 12, aliases: map[string]string{
		"jan": "1", "feb": "2", "mar": "3", "apr": "4", "may": "5", "jun": "6",
		"jul": "7", "aug": "8", "sep": "9", "oct": "10", "nov": "11", "dec": "12",
	}}
	weekdayConstraint = cronConstraint{min: 0, max: 7, aliases: map[string]string{
		"mon": "1", "tue": "2", "wed": "3", "thu": "4", "fri": "5", "sat": "6", "sun": "7",
	}}

	cronNicknames = map[string]string{
		"@yearly":   "0 0 1 1 *",
		"@annually": "0 0 1 1 *",
		"@monthly":  "0 0 1 * *",
		"@weekly":   "0 0 * * 0",
		"@daily":    "0 0 * * *",
		"@hourly":   "0 * * * *",
		"@minutely": "* * * * *",
	}

	// start-end, start-end/step, *, */step — where start and end may be
	// numbers or aliases. Groups: 1 start-end, 2 start, 3 end, 5 step.
	cronRangeRe = regexp.MustCompile(`^(([0-9a-zA-Z]+)-([0-9a-zA-Z]+)|\*)(/([0-9]+))?$`)
)

// ParseCron parses a cron expression of five fields (minute hour day month
// weekday), six (a leading seconds field), or a nickname such as @hourly.
func ParseCron(expr string) (*Schedule, error) {
	if nick, ok := cronNicknames[strings.ToLower(expr)]; ok {
		expr = nick
	}
	el := strings.Fields(expr)
	if len(el) < 5 || len(el) > 6 {
		return nil, errors.New("Invalid cron expression: expected 5 or 6 elements.")
	}
	rawSeconds := "0"
	if len(el) == 6 {
		rawSeconds, el = el[0], el[1:]
	}

	seconds, err := parseCronElement(rawSeconds, &secondConstraint)
	if err != nil {
		return nil, err
	}
	minutes, err := parseCronElement(el[0], &minuteConstraint)
	if err != nil {
		return nil, err
	}
	hours, err := parseCronElement(el[1], &hourConstraint)
	if err != nil {
		return nil, err
	}
	days, err := parseCronElement(el[2], &dayConstraint)
	if err != nil {
		return nil, err
	}
	months, err := parseCronElement(el[3], &monthConstraint)
	if err != nil {
		return nil, err
	}
	weekdays, err := parseCronElement(el[4], &weekdayConstraint)
	if err != nil {
		return nil, err
	}

	// Months are written from 1 and kept from 0; weekday 7 is Sunday again.
	monthSet := map[int]bool{}
	for m := range months {
		monthSet[m-1] = true
	}
	weekdaySet := map[int]bool{}
	for w := range weekdays {
		weekdaySet[w%7] = true
	}
	return &Schedule{
		seconds: sortedSet(seconds), minutes: sortedSet(minutes), hours: sortedSet(hours),
		days: sortedSet(days), months: sortedSet(monthSet), weekdays: sortedSet(weekdaySet),
	}, nil
}

func sortedSet(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func parseCronElement(element string, c *cronConstraint) (map[int]bool, error) {
	result := map[int]bool{}
	if element == "*" {
		for i := c.min; i <= c.max; i++ {
			result[i] = true
		}
		return result, nil
	}

	if list := strings.Split(element, ","); len(list) > 1 {
		for _, part := range list {
			parsed, err := parseCronElement(part, c)
			if err != nil {
				return nil, err
			}
			for v := range parsed {
				result[v] = true
			}
		}
		return result, nil
	}

	single := func(s string) (int, error) {
		if alias, ok := c.aliases[strings.ToLower(s)]; ok {
			s = alias
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("Failed to parse %s: %s is NaN.", element, s)
		}
		if n < c.min || n > c.max {
			return 0, fmt.Errorf("Failed to parse %s: %s is outside of constraint range of %d - %d.", element, s, c.min, c.max)
		}
		return n, nil
	}

	seg := cronRangeRe.FindStringSubmatch(element)
	if seg == nil {
		n, err := single(element)
		if err != nil {
			return nil, err
		}
		result[n] = true
		return result, nil
	}

	start, end := c.min, c.max
	if seg[1] != "*" {
		var err error
		if start, err = single(seg[2]); err != nil {
			return nil, err
		}
		if end, err = single(seg[3]); err != nil {
			return nil, err
		}
	}
	// Sunday parses as 7 but is also legitimate at the start of a range as 0.
	// The end check keeps sun-sun from becoming the whole week.
	if c == &weekdayConstraint && start == 7 && end != 7 {
		start = 0
	}
	if start > end {
		return nil, fmt.Errorf("Failed to parse %s: Invalid range (start: %d, end: %d).", element, start, end)
	}

	step := 1
	if seg[5] != "" {
		n, err := strconv.Atoi(seg[5])
		if err != nil {
			return nil, fmt.Errorf("Failed to parse step: %s is NaN.", seg[5])
		}
		if n < 1 {
			return nil, fmt.Errorf("Failed to parse step: Expected %s to be greater than 0.", seg[5])
		}
		step = n
	}
	for i := start; i <= end; i += step {
		result[i] = true
	}
	return result, nil
}

// firstAtLeast is Array.find(x => x >= n) over a sorted slice.
func firstAtLeast(sorted []int, n int) (int, bool) {
	for _, v := range sorted {
		if v >= n {
			return v, true
		}
	}
	return 0, false
}

// allowedTime is the next allowed time of day at or after the given one —
// except that the second must be strictly later, or Next would return its own
// argument forever.
func (c *Schedule) allowedTime(hour, minute, second int) (h, m, s int, ok bool) {
	h, ok = firstAtLeast(c.hours, hour)
	if !ok {
		return 0, 0, 0, false
	}
	if h != hour {
		return h, c.minutes[0], c.seconds[0], true
	}
	if m, ok = firstAtLeast(c.minutes, minute); ok {
		if m != minute {
			return h, m, c.seconds[0], true
		}
		if s, ok = firstAtLeast(c.seconds, second+1); ok {
			return h, m, s, true
		}
		if m, ok = firstAtLeast(c.minutes, minute+1); ok {
			return h, m, c.seconds[0], true
		}
	}
	if h, ok = firstAtLeast(c.hours, hour+1); ok {
		return h, c.minutes[0], c.seconds[0], true
	}
	return 0, 0, 0, false
}

func daysInMonth(year, month int, loc *time.Location) int {
	return time.Date(year, time.Month(month+2), 0, 0, 0, 0, 0, loc).Day()
}

// allowedDay is the next day of the month, at or after startDay, that the day
// or the weekday field allows. When both are restricted either may match —
// the classic cron rule, and the reason "0 0 13 * 5" is every Friday and every
// 13th rather than Friday the 13th.
func (c *Schedule) allowedDay(year, month, startDay int, loc *time.Location) (int, bool) {
	dim := daysInMonth(year, month, loc)
	daysRestricted := len(c.days) != 31
	weekdaysRestricted := len(c.weekdays) != 7

	if !daysRestricted && !weekdaysRestricted {
		if startDay > dim {
			return 0, false
		}
		return startDay, true
	}

	byDay, haveDay := 0, false
	if daysRestricted {
		if d, ok := firstAtLeast(c.days, startDay); ok && d <= dim {
			byDay, haveDay = d, true
		}
	}

	byWeekday, haveWeekday := 0, false
	if weekdaysRestricted && len(c.weekdays) > 0 {
		startWeekday := int(time.Date(year, time.Month(month+1), startDay, 0, 0, 0, 0, loc).Weekday())
		nearest, ok := firstAtLeast(c.weekdays, startWeekday)
		if !ok {
			nearest = c.weekdays[0]
		}
		between := nearest - startWeekday
		if startWeekday > nearest {
			between = 6 - startWeekday + nearest + 1
		}
		if d := startDay + between; d >= 1 && d <= dim {
			byWeekday, haveWeekday = d, true
		}
	}

	switch {
	case haveDay && haveWeekday:
		return min(byDay, byWeekday), true
	case haveDay:
		return byDay, true
	case haveWeekday:
		return byWeekday, true
	}
	return 0, false
}

// Next is the first instant strictly after start that the schedule allows, in
// start's own location — a "0 9 * * *" job fires at nine wherever the process
// thinks it is, which is the behaviour of a JavaScript Date and therefore of
// hound.
func (c *Schedule) Next(start time.Time) time.Time {
	loc := start.Location()
	startYear, startMonth, startDay := start.Year(), int(start.Month())-1, start.Day()

	minYear := startYear
	startIndex := -1
	for i, m := range c.months {
		if m >= startMonth {
			startIndex = i
			break
		}
	}
	if startIndex == -1 {
		startIndex = 0
		minYear++
	}

	// Five years of allowed months is enough to reach a 29th of February from
	// anywhere, which is the rarest date a pattern can name.
	for i := 0; i < len(c.months)*5; i++ {
		year := minYear + (startIndex+i)/len(c.months)
		month := c.months[(startIndex+i)%len(c.months)]
		isStartMonth := year == startYear && month == startMonth

		from := 1
		if isStartMonth {
			from = startDay
		}
		day, ok := c.allowedDay(year, month, from, loc)
		isStartDay := ok && isStartMonth && day == startDay

		if ok && isStartDay {
			if h, m, s, found := c.allowedTime(start.Hour(), start.Minute(), start.Second()); found {
				return time.Date(year, time.Month(month+1), day, h, m, s, 0, loc)
			}
			day, ok = c.allowedDay(year, month, day+1, loc)
			isStartDay = false
		}
		if ok && !isStartDay {
			return time.Date(year, time.Month(month+1), day, c.hours[0], c.minutes[0], c.seconds[0], 0, loc)
		}
	}
	// Unreachable for anything ParseCron accepts except a day no month has
	// ("0 0 31 2 *"). Hound throws; a year away is the same "never" without a
	// panic inside a worker.
	return start.AddDate(1, 0, 0)
}

// Match reports whether the schedule fires at t.
func (c *Schedule) Match(t time.Time) bool {
	has := func(set []int, v int) bool {
		i := sort.SearchInts(set, v)
		return i < len(set) && set[i] == v
	}
	if !has(c.seconds, t.Second()) || !has(c.minutes, t.Minute()) ||
		!has(c.hours, t.Hour()) || !has(c.months, int(t.Month())-1) {
		return false
	}
	day, weekday := has(c.days, t.Day()), has(c.weekdays, int(t.Weekday()))
	if len(c.days) != 31 && len(c.weekdays) != 7 {
		return day || weekday
	}
	return day && weekday
}

// nextCron is the next fire of pattern after now, in milliseconds. A pattern
// that does not parse answers an error rather than a time, because a cron
// that silently never fires is the failure worth refusing at registration.
func nextCron(pattern string, now time.Time) (int64, error) {
	c, err := ParseCron(pattern)
	if err != nil {
		return 0, err
	}
	return c.Next(now).UnixMilli(), nil
}
