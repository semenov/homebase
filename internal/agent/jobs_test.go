package agent

import (
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestJobUnits(t *testing.T) {
	if jobUnit("a-b", "c") == jobUnit("a", "b-c") {
		t.Error("units of different apps collide")
	}
	timer, err := timerUnit("films", proto.Job{Name: "daily", Schedule: "0 5 * * *", Timezone: "Europe/Belgrade"})
	if err != nil || !strings.Contains(timer, "\nOnCalendar=*-*-* 05:00:00 Europe/Belgrade\n") || !strings.Contains(timer, "Persistent=true") {
		t.Errorf("%v\n%s", err, timer)
	}
	timer, _ = timerUnit("films", proto.Job{Name: "x", Schedule: "0 0 1 * 1"})
	if strings.Count(timer, "OnCalendar=") != 2 {
		t.Errorf("day of month or weekday:\n%s", timer)
	}
	if s := serviceUnit("films", proto.Job{Name: "daily"}); !strings.Contains(s, "ExecStart=/usr/local/bin/shipd job exec --app films --job daily\n") {
		t.Error(s)
	}
}

func TestCheckJobsRejects(t *testing.T) {
	ok := proto.Job{Name: "a", Schedule: "0 5 * * *", Command: "x"}
	for name, change := range map[string]func(*proto.Job){
		"name": func(j *proto.Job) { j.Name = "a.b" }, "unit injection": func(j *proto.Job) { j.Name = "a\nUser=root" },
		"command": func(j *proto.Job) { j.Command = " " }, "memory": func(j *proto.Job) { j.Memory = "lots" },
		"timeout": func(j *proto.Job) { j.Timeout = "4" }, "schedule": func(j *proto.Job) { j.Schedule = "daily" },
	} {
		j := ok
		change(&j)
		if err := checkJobs([]proto.Job{j}); err == nil {
			t.Errorf("%s: accepted %+v", name, j)
		}
	}
	if defaultJobTimeout != jobTimeout(ok) || jobTimeout(proto.Job{Timeout: "4h"}).Hours() != 4 {
		t.Error("timeout")
	}
}

func TestPrivateNames(t *testing.T) {
	for _, n := range []string{"localhost", "ship-postgres", "a.b", ""} {
		if checkPrivateName(n) == nil {
			t.Errorf("accepted %q", n)
		}
	}
	a := &proto.App{Name: "films", Private: true}
	if _, err := addAliases(a, []string{"films", "movies"}); err != nil || len(a.Aliases) != 1 || siteNames(a) != nil {
		t.Errorf("%v %v", a.Aliases, err)
	}
	if _, err := addAliases(a, []string{"films.example.com"}); err == nil {
		t.Error("a private app got a domain")
	}
}

func TestParseNextRun(t *testing.T) {
	if n := parseNextRun("Sun 2026-12-20 04:00:00 UTC\n"); n == nil || n.Unix() != 1797739200 {
		t.Errorf("got %v", n)
	}
	if n := parseNextRun("\n"); n != nil {
		t.Errorf("no next run: got %v", n)
	}
}
