package cli

import (
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func TestPickSnapshot(t *testing.T) {
	at := func(s string) time.Time {
		x, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	list := []proto.Snapshot{ // newest first
		{ID: "dddd1111", Kind: "safety", Time: at("2026-12-20 13:00")},
		{ID: "cccc1111", Kind: "manual", Time: at("2026-12-19 18:00")},
		{ID: "bbbb1111", Kind: "nightly", Time: at("2026-12-19 04:00")},
		{ID: "aaaa1111", Kind: "nightly", Time: at("2026-12-17 04:00")},
	}
	for in, want := range map[string]string{
		"": "cccc1111", "2026-12-20": "cccc1111", "2026-12-19": "cccc1111", "2026-12-19 12:00": "bbbb1111",
		"2026-12-18": "aaaa1111", "2026-12-17 04:00": "aaaa1111", "dddd": "dddd1111", "bbbb1111": "bbbb1111",
	} {
		if s, err := pickSnapshot(list, in); err != nil || s.ID != want {
			t.Errorf("%q: %v, %v", in, s, err)
		}
	}
	for _, bad := range []string{"2026-12-16", "yesterday", "ffff", "a"} {
		if s, err := pickSnapshot(list, bad); err == nil {
			t.Errorf("%q gave %s", bad, s.ID)
		}
	}
}

func TestOfAppAfterRename(t *testing.T) {
	list := []proto.Snapshot{{ID: "3", App: "new", AppID: "old"}, {ID: "2", App: "other", AppID: "other"}, {ID: "1", App: "old", AppID: "old"}}
	if got := ofApp(list, "new"); len(got) != 2 || got[1].ID != "1" {
		t.Errorf("got %v", got)
	}
}
