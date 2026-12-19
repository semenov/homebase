// Package schedule turns cron expressions into systemd calendar events. Both
// the client (to reject a typo before building an image) and shipd use it.
package schedule

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type field struct {
	name     string
	min, max int
	names    []string // names[i] stands for min+i
}

var (
	minutes  = field{name: "minute", min: 0, max: 59}
	hours    = field{name: "hour", min: 0, max: 23}
	days     = field{name: "day of month", min: 1, max: 31}
	months   = field{name: "month", min: 1, max: 12, names: []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}}
	weekdays = field{name: "day of week", min: 0, max: 7, names: []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}}
)

var macros = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *",
}

var systemdDays = []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}

// Calendar returns the systemd OnCalendar values equivalent to a five-field
// cron expression in a time zone ("" = UTC).
func Calendar(cron, zone string) ([]string, error) {
	if zone == "" {
		zone = "UTC"
	}
	if zone == "Local" {
		return nil, fmt.Errorf("invalid time zone %q", zone)
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return nil, fmt.Errorf("unknown time zone %q", zone)
	}
	expr := strings.ToLower(strings.TrimSpace(cron))
	if m, ok := macros[expr]; ok {
		expr = m
	}
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return nil, fmt.Errorf("%q is not a cron expression with 5 fields: minute hour day month weekday", cron)
	}
	var sets [5][]int
	for i, f := range []field{minutes, hours, days, months, weekdays} {
		s, err := f.parse(parts[i])
		if err != nil {
			return nil, err
		}
		sets[i] = s
	}
	// Sunday is both 0 and 7
	dow := sets[4]
	if slices.Contains(dow, 7) {
		dow = slices.DeleteFunc(dow, func(d int) bool { return d == 7 })
		if !slices.Contains(dow, 0) {
			dow = append([]int{0}, dow...)
		}
	}
	clock := list(sets[1], hours) + ":" + list(sets[0], minutes) + ":00 " + zone
	event := func(days_ []int, dow []int) string {
		e := "*-" + list(sets[3], months) + "-" + list(days_, days) + " " + clock
		if len(dow) < 7 {
			names := make([]string, len(dow))
			for i, d := range dow {
				names[i] = systemdDays[d]
			}
			e = strings.Join(names, ",") + " " + e
		}
		return e
	}
	allDays, allWeek := full(days), []int{0, 1, 2, 3, 4, 5, 6}
	domSet, dowSet := !strings.HasPrefix(parts[2], "*"), !strings.HasPrefix(parts[4], "*")
	if domSet && !dowSet && len(dow) == 7 && !dayExists(sets[3], sets[2]) {
		return nil, fmt.Errorf("%q never runs: there is no such date", cron)
	}
	if domSet && dowSet { // cron runs when either matches
		return []string{event(sets[2], allWeek), event(allDays, dow)}, nil
	}
	return []string{event(sets[2], dow)}, nil
}

func dayExists(months, days []int) bool {
	for _, m := range months {
		last := time.Date(2024, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day() // a leap year
		if slices.Min(days) <= last {
			return true
		}
	}
	return false
}

func full(f field) []int {
	var all []int
	for v := f.min; v <= f.max; v++ {
		all = append(all, v)
	}
	return all
}

func list(set []int, f field) string {
	if len(set) == f.max-f.min+1 {
		return "*"
	}
	s := make([]string, len(set))
	for i, v := range set {
		s[i] = fmt.Sprintf("%02d", v)
	}
	return strings.Join(s, ",")
}

// parse expands one cron field ("*/15", "1-5", "mon,wed") to sorted values.
func (f field) parse(s string) ([]int, error) {
	bad := func() error { return fmt.Errorf("invalid %s %q (allowed: %d-%d)", f.name, s, f.min, f.max) }
	on := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n < 1 {
				return nil, bad()
			}
			step = n
		}
		lo, hi := f.min, f.max
		if f.max == 7 && rng == "*" {
			hi = 6
		}
		if rng != "*" {
			a, b, isRange := strings.Cut(rng, "-")
			var ok bool
			if lo, ok = f.value(a); !ok {
				return nil, bad()
			}
			switch {
			case isRange:
				if hi, ok = f.value(b); !ok || hi < lo {
					return nil, bad()
				}
			case !hasStep:
				hi = lo
			}
		}
		for v := lo; v <= hi; v += step {
			on[v] = true
		}
	}
	var out []int
	for v := f.min; v <= f.max; v++ {
		if on[v] {
			out = append(out, v)
		}
	}
	return out, nil
}

func (f field) value(s string) (int, bool) {
	if i := slices.Index(f.names, s); i >= 0 {
		return f.min + i, true
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= f.min && n <= f.max
}
