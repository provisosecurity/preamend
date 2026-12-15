package upgrade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestGitHubNotes(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/repos/o/app/releases":
			_, _ = w.Write([]byte(`[
{"tag_name":"v2.1.0","html_url":"https://github.com/o/app/releases/tag/v2.1.0","body":"## Breaking changes\n- drops @old ` + "`flag`" + ` ([#1](https://x))\n## Fixes\n- a fix\n- revert a breaking change\n\nBREAKING CHANGES:\n\n* second list\n\nFix:\n* other\n**Action required before upgrade**\n- apply it"},
{"tag_name":"v2.1.0-rc.1","body":"breaking"},
{"tag_name":"v2.2.0","body":"too new"},
{"tag_name":"v2.0.0","body":"already running"},
{"tag_name":"app-1.1.0","html_url":"u","body":"No breaking changes"}]`))
		case "/repos/o/limited/releases":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), github: srv.URL, GitHubToken: "secret"}
	rep := Report{Release: Release{Chart: "app"}, From: "1.0.0", To: "1.1.0", AppFrom: "2.0.0", AppTo: "v2.1.0"}
	c.githubNotes(context.Background(), &rep, ChartVersion{Home: "https://github.com/o/gone", Sources: []string{"https://github.com/o/app.git", "https://github.com/../x", "https://evil.example/github.com/o/y"}})
	if len(rep.Notes) != 2 || len(rep.Skipped) != 0 || auth != "Bearer secret" {
		t.Fatalf("notes %+v, skipped %v, auth %q", rep.Notes, rep.Skipped, auth)
	}
	md := rep.Markdown()
	for _, want := range []string{"- app v2.1.0: `drops @old 'flag' (#1)`", "`second list`", "`apply it`", "[app v2.1.0](https://github.com/o/app/releases/tag/v2.1.0)", "[chart 1.1.0](u)"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in\n%s", want, md)
		}
	}
	if strings.Contains(md, "a fix") || strings.Contains(md, "No breaking") || strings.Contains(md, "revert") || strings.Contains(md, "other") || strings.Contains(md, "BREAKING") {
		t.Errorf("quotes too much:\n%s", md)
	}
	c.githubNotes(context.Background(), &rep, ChartVersion{Home: "https://github.com/o/limited"})
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0], "GITHUB_TOKEN") {
		t.Errorf("skipped %v", rep.Skipped)
	}
	// The token goes to GitHub only.
	_, _ = (&Client{HTTP: srv.Client(), GitHubToken: "secret"}).get(context.Background(), srv.URL+"/x", 1)
	if auth != "" {
		t.Errorf("sent the token to a chart repository")
	}
}

func TestCRDs(t *testing.T) {
	crd := func(name, spec string) []byte {
		return []byte("# comment\n---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: " + name + "\nspec:\n" + spec)
	}
	build := func(files map[string][]byte) *chart {
		files["Chart.yaml"] = []byte("dependencies:\n- name: sub\n  condition: sub.enabled\n- name: crds\n")
		files["values.yaml"] = []byte("sub:\n  enabled: false\n")
		for name := range files {
			if !wanted(name) {
				delete(files, name)
			}
		}
		c, err := buildChart(files, 0)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	from := build(map[string][]byte{
		"crds/a.yaml":           append(crd("same", "  x: 1\n  description: old\n"), crd("changed", "  x: 1\n")...),
		"templates/crds/t.yaml": crd("helm-updates-this", "  x: 1\n"),
	})
	to := build(map[string][]byte{
		"crds/b.yaml":             append(crd("same", "  x: 1\n  description: new\n"), crd("changed", "  x: 2\n")...),
		"templates/crds/t.yaml":   crd("helm-updates-this", "  x: 2\n"),
		"charts/sub/crds/s.yaml":  crd("sub-is-off", "  x: 1\n"),
		"charts/crds/crds/c.yaml": crd("from-crds-subchart", "  x: 1\n"),
	})
	rep := Report{}
	diffValues(&rep, from, to)
	if !reflect.DeepEqual(rep.CRDsNew, []string{"from-crds-subchart"}) || !reflect.DeepEqual(rep.CRDsChanged, []string{"changed"}) {
		t.Errorf("new %v, changed %v", rep.CRDsNew, rep.CRDsChanged)
	}
	rep = Report{Release: Release{SetNames: []string{"sub.enabled"}}}
	if diffValues(&rep, from, to); len(rep.CRDsNew) != 2 {
		t.Errorf("with the subchart on: new %v", rep.CRDsNew)
	}
}
