package schedule

import (
	"slices"
	"testing"
)

func TestCalendar(t *testing.T) {
	for _, c := range []struct {
		cron, zone string
		want       []string
	}{
		{"0 5 * * *", "Europe/Belgrade", []string{"*-*-* 05:00:00 Europe/Belgrade"}},
		{"*/15 * * * *", "", []string{"*-*-* *:00,15,30,45:00 UTC"}},
		{"30 9-11 * * mon-fri", "UTC", []string{"Mon,Tue,Wed,Thu,Fri *-*-* 09,10,11:30:00 UTC"}},
		{"0 0 * * 7", "UTC", []string{"Sun *-*-* 00:00:00 UTC"}},
		{"0 0 * * 5-7", "UTC", []string{"Sun,Fri,Sat *-*-* 00:00:00 UTC"}},
		{"0 0 1 jan,jul *", "UTC", []string{"*-01,07-01 00:00:00 UTC"}},
		{"0 0 13 * 5", "UTC", []string{"*-*-13 00:00:00 UTC", "Fri *-*-* 00:00:00 UTC"}}, // either day
		{"0 0 */10 * *", "UTC", []string{"*-*-01,11,21,31 00:00:00 UTC"}},
		{"5/20 * * * *", "UTC", []string{"*-*-* *:05,25,45:00 UTC"}},
		{"@weekly", "UTC", []string{"Sun *-*-* 00:00:00 UTC"}},
	} {
		got, err := Calendar(c.cron, c.zone)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%q: got %q, %v; want %q", c.cron, got, err, c.want)
		}
	}
	for _, c := range [][2]string{{"0 5 * *", ""}, {"60 * * * *", ""}, {"* 24 * * *", ""}, {"0 0 0 * *", ""}, {"0 0 31 2 *", ""},
		{"a * * * *", ""}, {"*/0 * * * *", ""}, {"5-1 * * * *", ""}, {"0 5 * * *", "Europe/Belgrad"}, {"", ""}, {"0 5 * * *\nExecStart=x", ""}} {
		if got, err := Calendar(c[0], c[1]); err == nil {
			t.Errorf("%q %q: accepted as %q", c[0], c[1], got)
		}
	}
}
