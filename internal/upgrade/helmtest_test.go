package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// chartTGZ packages a chart folder holding only values.yaml.
func chartTGZ(t *testing.T, name, values string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range []struct{ path, body string }{
		{name + "/Chart.yaml", "name: " + name + "\n"},
		{name + "/values.yaml", values},
		{name + "/charts/sub/values.yaml", "ignored: true\n"}, // a subchart's values must not win
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.path, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f.body))
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

const index = `apiVersion: v1
entries:
  helpdesk:
    - version: 4.0.0
      appVersion: v7.0.0
      urls: [helpdesk-4.0.0.tgz]
      description: Helpdesk 7
      annotations:
        artifacthub.io/changes: "- kind: changed\n  description: config.helpdesk.env renamed to config.helpdesk.environment"
    - version: 3.5.1
      appVersion: v6.4.2
      urls: [charts/helpdesk-3.5.1.tgz]
      annotations:
        artifacthub.io/containsSecurityUpdates: "true"
    - version: 3.5.0
      appVersion: v6.4.0
      urls: [charts/helpdesk-3.5.0.tgz]
    - version: 3.6.0-rc.1
      appVersion: v6.5.0
      urls: [charts/helpdesk-3.6.0-rc.1.tgz]
    - version: 3.9.0
      deprecated: true
      urls: [charts/helpdesk-3.9.0.tgz]
    - version: 3.4.0
      appVersion: v6.1.0
      urls: [https://mirror.invalid/helpdesk-3.4.0.tgz]
`

const values340 = `image:
  repository: acme/helpdesk
  tag: v6.1.0
config:
  helpdesk:
    env: production
    url: http://localhost
  mysql:
    password: ""
persistence:
  size: 2Gi
`

const values351 = `image:
  repository: acme/helpdesk
  tag: v6.4.2
config:
  helpdesk:
    environment: production
    url: http://localhost
  mysql:
    password: ""
persistence:
  size: 5Gi
  storageClass: ""
`

// helmRepo serves index.yaml and the charts. The 3.4.0 entry points at an
// absolute URL elsewhere, so the test server answers it through rewrite.
func helmRepo(t *testing.T) *httptest.Server {
	t.Helper()
	charts := map[string][]byte{
		"/charts/helpdesk-3.5.1.tgz": chartTGZ(t, "helpdesk", values351),
		"/charts/helpdesk-3.5.0.tgz": chartTGZ(t, "helpdesk", values351),
		"/helpdesk-3.4.0.tgz":        chartTGZ(t, "helpdesk", values340),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.yaml" {
			_, _ = w.Write([]byte(strings.ReplaceAll(index, "https://mirror.invalid", "http://"+r.Host)))
			return
		}
		if b, ok := charts[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fakeAssessor struct {
	got   Report
	notes string
	err   error
}

func (f *fakeAssessor) Assess(_ context.Context, r Report, notes string) (Assessment, error) {
	f.got, f.notes = r, notes
	if f.err != nil {
		return Assessment{}, f.err
	}
	return Assessment{Risk: "medium", Summary: "config.helpdesk.env was renamed.", BreakingChanges: []string{"config.helpdesk.env renamed"}}, nil
}

func helpdesk(repo string) Release {
	return Release{File: "tools.tf", Name: "helpdesk", Chart: "helpdesk", Repository: repo, Version: "3.4.0",
		SetNames: []string{"config.helpdesk.env", "image.tag", "podAnnotations.team"}}
}

func TestNewestAndBetween(t *testing.T) {
	srv := helmRepo(t)
	c := &Client{HTTP: srv.Client()}
	idx, err := c.FetchIndex(context.Background(), srv.URL+"/", "helpdesk")
	if err != nil {
		t.Fatal(err)
	}
	for jump, want := range map[string]string{"patch": "", "minor": "3.5.1", "major": "4.0.0"} {
		got, ok := idx.Newest("helpdesk", "3.4.0", jump)
		if (want == "") == ok || got.Version != want {
			t.Errorf("Newest(%s) = %q %v, want %q (no rc, no deprecated)", jump, got.Version, ok, want)
		}
	}
	var vs []string
	for _, e := range idx.Between("helpdesk", "3.4.0", "4.0.0") {
		vs = append(vs, e.Version)
	}
	if strings.Join(vs, ",") != "3.5.0,3.5.1,3.9.0,4.0.0" {
		t.Errorf("Between = %v", vs)
	}
}

func TestPreflight(t *testing.T) {
	srv := helmRepo(t)
	c := &Client{HTTP: srv.Client()}
	idx, _ := c.FetchIndex(context.Background(), srv.URL, "helpdesk")
	to, _ := idx.Newest("helpdesk", "3.4.0", "minor")
	ai := &fakeAssessor{}

	rep := Preflight(context.Background(), c, idx, helpdesk(srv.URL), to, ai)
	if len(rep.Skipped) != 0 {
		t.Fatalf("skipped: %v", rep.Skipped)
	}
	if strings.Join(rep.OverridesGone, ",") != "config.helpdesk.env" {
		t.Errorf("overrides gone = %v; podAnnotations.team was never a default, so it stays", rep.OverridesGone)
	}
	if strings.Join(rep.Removed, ",") != "config.helpdesk.env" || strings.Join(rep.Added, ",") != "config.helpdesk.environment,persistence.storageClass" {
		t.Errorf("removed %v added %v", rep.Removed, rep.Added)
	}
	if len(rep.Changed) != 2 || rep.Changed[0].Key != "image.tag" || rep.Changed[1].Key != "persistence.size" {
		t.Errorf("changed = %+v", rep.Changed)
	}
	if rep.AppFrom != "v6.1.0" || rep.AppTo != "v6.4.2" {
		t.Errorf("app versions %s -> %s", rep.AppFrom, rep.AppTo)
	}
	if !strings.Contains(ai.notes, "helpdesk 3.5.1 (app v6.4.2)") || !strings.Contains(ai.notes, "Contains security updates") {
		t.Errorf("release notes sent to the assessor:\n%s", ai.notes)
	}
	md := rep.Markdown()
	for _, want := range []string{"from **3.4.0** to **3.5.1**", "app v6.1.0 to v6.4.2", "**Risk: medium.**", "These overrides would stop working", "`config.helpdesk.env`"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
}

func TestPreflightSurvivesFailures(t *testing.T) {
	srv := helmRepo(t)
	c := &Client{HTTP: srv.Client()}
	idx, _ := c.FetchIndex(context.Background(), srv.URL, "helpdesk")
	to, _ := idx.Find("helpdesk", "3.5.0")

	r := helpdesk(srv.URL)
	r.Version = "3.3.0" // not in the index: no values to compare
	rep := Preflight(context.Background(), c, idx, r, to, &fakeAssessor{err: errors.New("Claude API returned 529")})
	text := strings.Join(rep.Skipped, "\n")
	if !strings.Contains(text, "3.3.0 is not in the repository's index") || !strings.Contains(text, "AI check: Claude API returned 529") || rep.AI != nil {
		t.Fatalf("skipped = %v, ai = %v", rep.Skipped, rep.AI)
	}
	if !strings.Contains(rep.Markdown(), "**Not checked:**") {
		t.Error("the PR body must say what wasn't checked")
	}
}
