package cli

import (
	"reflect"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/restic"
)

func TestParseOffsite(t *testing.T) {
	const server = "root@base.example.com"
	for in, want := range map[string]string{
		"backup@far.example.com":             "backup@far.example.com:homebase-backups/base.example.com",
		"far":                                "far:homebase-backups/base.example.com",
		"far:":                               "far:homebase-backups/base.example.com",
		"far:~/copies/":                      "far:copies",
		"backup@203.0.113.20:/srv/copies/hb": "backup@203.0.113.20:/srv/copies/hb",
	} {
		if o, err := parseOffsite(in, server); err != nil || o.String() != want {
			t.Errorf("%q: %v, %v", in, o, err)
		}
	}
	for _, bad := range []string{"", ":x", "-oProxyCommand=x", "far:a b", "far:$(x)", "far:it's", "far:/", "far:.", "far:-x", "a b", "me@base.example.com"} {
		if o, err := parseOffsite(bad, server); err == nil {
			t.Errorf("%q gave %s", bad, o)
		}
	}
}

func TestParseDF(t *testing.T) {
	linux := "Filesystem     1024-blocks    Used Available Capacity Mounted on\n/dev/sda1        123 45 1000      38% /\n"
	for in, want := range map[string]int64{linux: 1000 << 10, "": -1, "This service allows sftp connections only.\n": -1} {
		if got := parseDF(in); got != want {
			t.Errorf("%q: %d", in, got)
		}
	}
}

func TestMissing(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2027, 1, d, 4, 0, 0, 0, time.UTC) }
	have := []restic.Snapshot{{Time: day(2), Tags: []string{"id:a"}}, {Time: day(4), Tags: []string{"id:a"}}, {Time: day(9), Tags: []string{"safety:a"}}}
	list := []proto.Snapshot{
		{ID: "dropped", AppID: "a", Time: day(3)}, {ID: "there", AppID: "a", Time: day(4)},
		{ID: "new", AppID: "a", Time: day(5), Bytes: 2}, {ID: "other", AppID: "b", Time: day(1), Bytes: 3},
	}
	if ids, n := missing(have, list); !reflect.DeepEqual(ids, []string{"new", "other"}) || n != 5 {
		t.Errorf("%v, %d", ids, n)
	}
}

// The nightly copy and a first offsite one run side by side, each with a record
// it read earlier.
func TestVaultUpdateKeepsOthersChanges(t *testing.T) {
	t.Setenv("HOMEBASE_CONFIG", t.TempDir()+"/config.toml")
	a, b := openVault("root@x"), openVault("root@x")
	if err := a.update(func(v *vault) { v.Offsite = &offsite{Host: "far", Dir: "d"} }); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := b.update(func(v *vault) { v.Copied = &now }); err != nil {
		t.Fatal(err)
	}
	if v := openVault("root@x"); v.Offsite == nil || v.Copied == nil || b.Offsite == nil {
		t.Errorf("lost a change: %+v", v)
	}
	unlock, err := a.lock("")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := b.lock(""); err == nil {
		t.Error("locked twice")
	}
	if u, err := b.lock(".offsite"); err != nil {
		t.Error(err)
	} else {
		u()
	}
}
