package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func checksOf(t *testing.T, cfg *serverConfig, apps ...*proto.App) map[string][]proto.Check {
	t.Helper()
	list, err := planChecks(cfg, apps)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string][]proto.Check{}
	for _, c := range list {
		m[c.App] = append(m[c.App], c)
	}
	return m
}

func TestPlanChecks(t *testing.T) {
	fakeCommands(t, map[string]string{"docker": `case "$*" in *ship-dns-1*) echo 172.18.0.9;; *ship-stopped-1*) echo "invalid IP";; *) exit 1;; esac`})
	withHealth := func(a *proto.App, health string) *proto.App {
		a.HealthPath, a.Current.Container = health, "ship-"+a.Name+"-1"
		return a
	}
	web := withHealth(testApp("web", "example.com", 20001), "/healthz")
	web.Aliases = []string{"www.example.com"}
	relay := withHealth(testApp("relay", "chat.example.com", 20002, "/v1/*", "/healthz"), "/healthz")
	relay.Aliases = []string{"old.example.com"}
	site := withHealth(testApp("site", "chat.example.com", 20003), "/")
	hidden := withHealth(testApp("hidden", "api.example.com", 20004, "/v2/*"), "/internal/health")
	private := withHealth(testApp("private", "", 20005), "/up?full=1")
	private.Private = true
	calls := withHealth(testApp("calls", "", 20006), "tls:8443")
	calls.Private, calls.Ports = true, []string{"8443/tcp", "3478/udp"}
	dns := withHealth(testApp("dns", "", 20007), "tcp:53")
	dns.Private = true
	down := withHealth(testApp("down", "", 20008), "tcp:53")
	down.Private = true
	stopped := withHealth(testApp("stopped", "", 20009), "tcp:53")
	stopped.Private = true
	gone := &proto.App{Name: "gone", Domain: "gone.example.com", HealthPath: "/"}

	got := checksOf(t, &serverConfig{Proxy: proxyCaddy, PublicIP: "203.0.113.10"}, web, relay, site, hidden, private, calls, dns, down, stopped, gone)
	type want struct {
		target, from string
		alias        bool
	}
	for app, list := range map[string][]want{
		"web":     {{"https://example.com/healthz", "anywhere", false}, {"https://www.example.com/healthz", "anywhere", true}},
		"relay":   {{"https://chat.example.com/healthz", "anywhere", false}, {"https://old.example.com/healthz", "anywhere", true}},
		"site":    {{"https://chat.example.com/", "anywhere", false}},
		"hidden":  {{"http://127.0.0.1:20004/internal/health", "server", false}},
		"private": {{"http://127.0.0.1:20005/up?full=1", "server", false}},
		"calls":   {{"203.0.113.10:8443", "anywhere", false}},
		"dns":     {{"172.18.0.9:53", "server", false}},
		"down":    {{"ship-down-1:53", "server", false}}, // still in the list, and it fails
		"stopped": {{"ship-stopped-1:53", "server", false}},
		"gone":    nil,
	} {
		if len(got[app]) != len(list) {
			t.Errorf("%s: %+v", app, got[app])
			continue
		}
		for i, w := range list {
			c := got[app][i]
			if c.Target != w.target || c.From != w.from || c.Alias != w.alias {
				t.Errorf("%s: %+v, want %+v", app, c, w)
			}
		}
	}
	if c := got["web"][0]; c.Type != "http" || c.OKBelow != 500 || c.AnyCertificate || c.Container != "ship-web-1" {
		t.Errorf("%+v", c)
	}
	if c := got["calls"][0]; c.Type != "tls" || c.OKBelow != 0 || !c.AnyCertificate {
		t.Errorf("%+v", c)
	}
	// nginx without certificates serves plain http
	if c := checksOf(t, &serverConfig{Proxy: proxyNginx}, web)["web"][0]; c.Target != "http://example.com/healthz" {
		t.Errorf("%+v", c)
	}
}

func TestChecksCommand(t *testing.T) {
	useState(t)
	run := func() string {
		data, err := cmdChecks(nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(data)
		return string(b)
	}
	if got := run(); got != `{"checks":[],"timers":[]}` {
		t.Errorf("an empty server: %s", got)
	}
	a := testApp("films", "films.example.com", 20001)
	a.HealthPath = "/"
	a.Jobs = []proto.Job{{Name: "daily"}}
	save(t, a)
	if err := writeJSON(dbFile("films"), proto.Database{Name: "films"}); err != nil {
		t.Fatal(err)
	}
	if err := updateBackupState(func(*backupState) {}); err != nil {
		t.Fatal(err)
	}
	var got proto.Checks
	json.Unmarshal([]byte(run()), &got)
	if len(got.Checks) != 1 || len(got.Timers) != 3 ||
		got.Timers[0] != (proto.Timer{Kind: "job", App: "films", Job: "daily", Timer: "ship-job-films.daily.timer", Service: "ship-job-films.daily.service"}) ||
		got.Timers[1].Timer != "ship-snapshots.timer" || got.Timers[2].Timer != "ship-backup.timer" {
		t.Errorf("%+v", got)
	}

	// an app must not drop out of the list because its record is broken
	os.MkdirAll(appDir("broken"), 0o700)
	os.WriteFile(filepath.Join(appDir("broken"), "app.json"), []byte("{"), 0o600)
	if _, err := cmdChecks(nil); err == nil {
		t.Error("a broken record was skipped")
	}
}
