package agent

import (
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestProbePort(t *testing.T) {
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	secure := httptest.NewTLSServer(http.NotFoundHandler())
	defer secure.Close()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := l.Addr().String()
	l.Close()
	for _, c := range []struct {
		kind, addr string
		want       bool
	}{
		{"tcp", strings.TrimPrefix(plain.URL, "http://"), true},
		{"tls", strings.TrimPrefix(plain.URL, "http://"), false},
		{"tls", strings.TrimPrefix(secure.URL, "https://"), true}, // self-signed
		{"tcp", closed, false},
	} {
		if got := probePort(c.kind, c.addr); got != c.want {
			t.Errorf("%s %s: %v", c.kind, c.addr, got)
		}
	}
}

func TestPublicPorts(t *testing.T) {
	a := &proto.App{Ports: []string{"8443/tcp", "3478/udp"}}
	if got := publicPorts(a); !slices.Equal(got, []string{"-p", "0.0.0.0:8443:8443/tcp", "-p", "0.0.0.0:3478:3478/udp"}) {
		t.Error(got)
	}
	// nothing changes for an app without the new settings
	if b := (&proto.App{}); publicPorts(b) != nil || b.StopsFirst() {
		t.Error("an app without ports got some")
	}
	if !a.StopsFirst() || !(&proto.App{StopFirst: true}).StopsFirst() {
		t.Error("releases would overlap")
	}
}

func TestPublicPortFree(t *testing.T) {
	c, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(c.LocalAddr().String())
	if publicPortFree(port + "/udp") {
		t.Error("a used port counts as free")
	}
	c.Close()
	if !publicPortFree(port + "/udp") {
		t.Error("a free port counts as used")
	}
}
