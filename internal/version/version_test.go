package version

import "testing"

func TestOlder(t *testing.T) {
	// each one is older than all that follow
	order := []string{"v0.9.0", "v0.14.0", "v0.14.0-5-gce083ea", "v0.14.0-12-g1877219-dirty", "0.14.1", "v0.15.0", "v1.0.0"}
	for i, a := range order {
		for j, b := range order {
			if got := Older(a, b); got != (i < j) {
				t.Errorf("Older(%s, %s) = %v", a, b, got)
			}
		}
	}
	if Older("0.15.0", "v0.15.0") || Older("v0.15.0", "0.15.0") || Older("v0.15.0", "v0.15.0-dirty") {
		t.Error("the same version is older than itself")
	}
	for _, s := range []string{"", "dev", "ce083ea", "ce083ea-dirty", "v1.2", "v99999999999999999999.0.0"} {
		if Known(s) || Older(s, "v1.0.0") || Older("v1.0.0", s) {
			t.Errorf("%q compares", s)
		}
	}
}
