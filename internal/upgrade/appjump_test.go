package upgrade

import (
	"strings"
	"testing"
)

func TestAppJump(t *testing.T) {
	for _, c := range []struct{ from, to, appFrom, appTo, want string }{
		{"1.24.43", "1.24.44", "2.41.6", "2.49.8", "app jumps 2.41 → 2.49"},
		{"1.24.43", "1.25.0", "v2.41.6", "3.0.0", "app jumps 2.41 → 3.0"},
		{"1.24.43", "1.24.44", "2.49.8", "2.41.6", "app goes back 2.49 → 2.41"},
		{"1.24.43", "1.24.44", "2.41.6", "2.41.9", ""},
		{"6.9.0", "6.17.0", "6.9.0", "6.17.0", ""}, // the chart says as much
		{"1.0.0", "1.0.1", "", "2.0.0", ""},
		{"1.0.0", "1.0.1", "sha-12ab", "sha-34cd", ""},
	} {
		r := Report{Release: Release{Name: "x", Chart: "x"}, From: c.from, To: c.to, AppFrom: c.appFrom, AppTo: c.appTo}
		if got := r.AppJump(); got != c.want {
			t.Errorf("chart %s to %s, app %s to %s: %q, want %q", c.from, c.to, c.appFrom, c.appTo, got, c.want)
		}
		if has := strings.Contains(r.Markdown(), "moves further than the chart"); has != (c.want != "") {
			t.Errorf("app %s to %s: warning in the pull request = %v", c.appFrom, c.appTo, has)
		}
	}
}

func TestZeroX(t *testing.T) {
	for _, c := range []struct{ from, to, want string }{
		{"0.9.13", "0.20.4", "0.9 → 0.20 can break (0.x chart)"},
		{"v0.13.1", "v0.16.3", "0.13 → 0.16 can break (0.x chart)"},
		{"0.9.13", "0.9.20", ""},
		{"1.9.0", "1.20.0", ""},
		{"10.9.0", "10.20.0", ""},
	} {
		r := Report{Release: Release{Name: "x", Chart: "x"}, From: c.from, To: c.to}
		if got := r.ZeroX(); got != c.want {
			t.Errorf("%s to %s: %q, want %q", c.from, c.to, got, c.want)
		}
		if has := strings.Contains(r.Markdown(), "still on 0.x"); has != (c.want != "") {
			t.Errorf("%s to %s: warning in the pull request = %v", c.from, c.to, has)
		}
	}
}
