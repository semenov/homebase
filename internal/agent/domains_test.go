package agent

import (
	"slices"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestCheckDomain(t *testing.T) {
	for _, d := range []string{"tower.semenov.ai", "a.b.example.com", "app.1-2-3-4.sslip.io", "x-1.example.co"} {
		if err := checkDomain(d); err != nil {
			t.Errorf("%s: %v", d, err)
		}
	}
	for _, d := range []string{"", "localhost", "*.example.com", "-a.example.com", "a..example.com", "a b.com", "https://a.com", "a.com/x"} {
		if checkDomain(d) == nil {
			t.Errorf("%q should be invalid", d)
		}
	}
}

func TestAddAliases(t *testing.T) {
	a := &proto.App{Name: "hegemon", Domain: "hegemon.example.com", Aliases: []string{"tower.example.com"}}
	added, err := addAliases(a, []string{"Tower.Example.com.", "hegemon.example.com", "api.example.com"})
	if err != nil || !slices.Equal(added, []string{"api.example.com"}) ||
		!slices.Equal(a.Aliases, []string{"tower.example.com", "api.example.com"}) {
		t.Errorf("added %v, aliases %v, err %v", added, a.Aliases, err)
	}
	if _, err := addAliases(a, []string{"*.example.com"}); err == nil {
		t.Error("wildcard alias accepted")
	}
}

func TestVolumePrefix(t *testing.T) {
	a := &proto.App{Name: "hegemon", VolumePrefix: "tower"}
	if got := volumeName(volumePrefix(a), "/data"); got != "ship-tower-data" {
		t.Errorf("renamed app volume = %s", got)
	}
	a.VolumePrefix = ""
	if got := volumeName(volumePrefix(a), "/data"); got != "ship-hegemon-data" {
		t.Errorf("volume = %s", got)
	}
}
