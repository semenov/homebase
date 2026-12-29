package proto

import (
	"slices"
	"testing"
)

func TestCleanPorts(t *testing.T) {
	got, err := CleanPorts([]string{"3478/udp", "8443", "50000/UDP", "8443/tcp", "443/udp"})
	if want := []string{"3478/udp", "8443/tcp", "50000/udp", "443/udp"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, p := range []string{"", "0", "65536/udp", "x/tcp", "80/sctp", "+53/udp", "8000-8010/udp", "8443:443/tcp", "443", "22/tcp", "20000/tcp", "29999"} {
		if out, err := CleanPorts([]string{p}); err == nil {
			t.Errorf("%q was accepted as %v", p, out)
		}
	}
}

func TestPortHealth(t *testing.T) {
	for in, want := range map[string]struct {
		kind string
		port int
		bad  bool
	}{
		"/":           {},
		"/a:1":        {},
		"/tcp:8443":   {},
		"tcp:8443":    {kind: "tcp", port: 8443},
		"tls:1":       {kind: "tls", port: 1},
		"tls:":        {bad: true},
		"tcp:x":       {bad: true},
		"tcp:70000":   {bad: true},
		"healthz":     {},
		"http://host": {},
	} {
		kind, port, err := PortHealth(in)
		if kind != want.kind || port != want.port || (err != nil) != want.bad {
			t.Errorf("%q: %q %d %v", in, kind, port, err)
		}
	}
}
