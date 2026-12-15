package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ociRegistry serves the chart charts/podinfo the way ghcr.io does: an
// anonymous token first, tags in pages, the chart metadata as the
// manifest's config and the chart as a layer.
func ociRegistry(t *testing.T, tamper bool) *httptest.Server {
	t.Helper()
	blobs := map[string][]byte{}
	put := func(b []byte) string {
		sum := sha256.Sum256(b)
		d := "sha256:" + hex.EncodeToString(sum[:])
		blobs[d] = b
		return d
	}
	manifests := map[string][]byte{}
	tampered := ""
	for _, v := range []struct{ version, app, values, changes string }{
		{"1.0.0", "1.0.0", "replicas: 1\nlinkerd:\n  enabled: false\n", ""},
		{"1.1.0", "1.1.0", "replicas: 1\nlinkerd:\n  enabled: false\n", "- kind: added\n  description: probes"},
		{"1.2.0", "1.2.0", "replicas: 2\n", "- kind: removed\n  description: linkerd support"},
		{"2.0.0", "2.0.0", "replicas: 2\n", ""},
	} {
		meta, _ := json.Marshal(map[string]any{"name": "podinfo", "version": v.version, "appVersion": v.app,
			"description": "Podinfo", "annotations": map[string]string{"artifacthub.io/changes": v.changes}})
		chart := chartTGZ(t, "podinfo", v.values)
		chartDigest := put(chart)
		if tamper && v.version == "1.2.0" {
			tampered = chartDigest
		}
		m, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociManifestType,
			"config": map[string]any{"mediaType": "application/vnd.cncf.helm.config.v1+json", "digest": put(meta)},
			"layers": []any{map[string]any{"mediaType": helmChartLayer, "digest": chartDigest}}})
		manifests[v.version] = m
	}
	if tampered != "" {
		blobs[tampered] = []byte("not the chart")
	}
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Get("scope") != "repository:charts/podinfo:pull" {
				http.Error(w, "bad scope", http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"token":"anon"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer anon" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test",scope="repository:charts/podinfo:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		const prefix = "/v2/charts/podinfo/"
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		switch {
		case !ok:
			http.NotFound(w, r)
		case rest == "tags/list" && r.URL.Query().Get("last") == "":
			w.Header().Set("Link", `<`+prefix+`tags/list?last=1.1.0&n=1000>; rel="next"`)
			fmt.Fprint(w, `{"tags":["1.0.0","1.1.0"]}`)
		case rest == "tags/list":
			fmt.Fprint(w, `{"tags":["1.2.0","2.0.0","latest","sha256-abc.sig"]}`)
		case strings.HasPrefix(rest, "manifests/"):
			m, ok := manifests[strings.TrimPrefix(rest, "manifests/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", ociManifestType)
			_, _ = w.Write(m)
		case strings.HasPrefix(rest, "blobs/"):
			b, ok := blobs[strings.TrimPrefix(rest, "blobs/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ociURL(srv *httptest.Server) string {
	return "oci://" + strings.TrimPrefix(srv.URL, "https://") + "/charts"
}

func TestOCIPreflight(t *testing.T) {
	srv := ociRegistry(t, false)
	c := &Client{HTTP: srv.Client()}
	ctx := context.Background()
	idx, err := c.FetchIndex(ctx, ociURL(srv), "podinfo")
	if err != nil {
		t.Fatal(err)
	}
	to, ok := idx.Newest("podinfo", "1.0.0", "minor")
	if !ok || to.Version != "1.2.0" {
		t.Fatalf("Newest = %q %v, want 1.2.0 (all pages read, 2.0.0 and latest left out)", to.Version, ok)
	}
	r := Release{Name: "podinfo", Chart: "podinfo", Repository: ociURL(srv), Version: "1.0.0", SetNames: []string{"linkerd.enabled"}}
	rep := Preflight(ctx, c, idx, r, to, nil)
	if len(rep.Skipped) > 0 {
		t.Fatalf("skipped: %q", rep.Skipped)
	}
	if rep.AppFrom != "1.0.0" || rep.AppTo != "1.2.0" {
		t.Errorf("app versions %q -> %q", rep.AppFrom, rep.AppTo)
	}
	if strings.Join(rep.OverridesGone, ",") != "linkerd.enabled" {
		t.Errorf("OverridesGone = %q", rep.OverridesGone)
	}
	notes := ReleaseNotes(rep)
	if !strings.Contains(notes, "podinfo 1.1.0 (app 1.1.0)\nChanges:") || !strings.Contains(notes, "linkerd support") || strings.Contains(notes, "Podinfo\n") {
		t.Errorf("release notes:\n%s", notes)
	}
}

func TestOCIBlobMustMatchDigest(t *testing.T) {
	srv := ociRegistry(t, true)
	c := &Client{HTTP: srv.Client()}
	idx, err := c.FetchIndex(context.Background(), ociURL(srv), "podinfo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.fetchChart(context.Background(), idx, "podinfo", ChartVersion{Version: "1.2.0"}); err == nil || !strings.Contains(err.Error(), "doesn't match its digest") {
		t.Fatalf("tampered chart: err = %v", err)
	}
}

// Releases that say nothing new are left out of the notes, and a chart
// that never says anything gets a plain sentence instead of empty headings.
func TestReleaseNotesSkipEmpty(t *testing.T) {
	rep := Report{Release: Release{Chart: "podinfo"}, From: "6.9.0", To: "6.9.2", fromDesc: "Podinfo",
		Steps: []ChartVersion{{Version: "6.9.1", AppVersion: "6.9.1", Description: "Podinfo"}, {Version: "6.9.2", Description: "Podinfo"}}}
	if n := ReleaseNotes(rep); n != "" {
		t.Fatalf("notes = %q, want none", n)
	}
	if md := rep.Markdown(); !strings.Contains(md, "No release notes found for the 2 release(s)") || strings.Contains(md, "## podinfo") {
		t.Fatalf("markdown:\n%s", md)
	}
}

// Docker Hub's oci:// name isn't where its registry API answers.
func TestOCIDockerHubHost(t *testing.T) {
	for _, repo := range []string{"oci://docker.io/envoyproxy", "oci://index.docker.io/envoyproxy"} {
		r, err := newOCIRepo(&Client{}, repo, "gateway-helm")
		if err != nil || r.base != "https://registry-1.docker.io" || r.name != "envoyproxy/gateway-helm" {
			t.Errorf("%s: %+v %v", repo, r, err)
		}
	}
	if r, _ := newOCIRepo(&Client{}, "oci://ghcr.io/org/charts", "x"); r.base != "https://ghcr.io" {
		t.Errorf("ghcr.io base = %s", r.base)
	}
}

func TestOCIRetriesWhenRateLimited(t *testing.T) {
	old := retryStep
	retryStep = time.Millisecond
	defer func() { retryStep = old }()
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"tags":["1.0.0"]}`)
	}))
	defer srv.Close()
	idx, err := (&Client{HTTP: srv.Client()}).FetchIndex(context.Background(), ociURL(srv), "x")
	if err != nil || len(idx.Entries["x"]) != 1 || calls != 3 {
		t.Fatalf("%v after %d calls: %v", idx.Entries, calls, err)
	}
}
