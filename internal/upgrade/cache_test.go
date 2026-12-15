package upgrade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCache(t *testing.T) {
	body, sent, asked := "entries:\n  c:\n  - {version: 1.0.0, urls: [c.tgz], digest: a}\n", 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path == "/index.yaml" {
			tag := `"` + body[len(body)-3:len(body)-2] + `"`
			w.Header().Set("ETag", tag)
			if r.Header.Get("If-None-Match") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			sent++
			_, _ = w.Write([]byte(body))
			return
		}
		sent++
		_, _ = w.Write(chartTGZ(t, "c", "a: 1\n"))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "cache")
	run := func() {
		t.Helper()
		c := &Client{HTTP: srv.Client(), CacheDir: dir}
		idx, err := c.FetchIndex(context.Background(), srv.URL, "c")
		if err != nil {
			t.Fatal(err)
		}
		cv, ok := idx.Find("c", "1.0.0")
		if !ok {
			t.Fatal("no version")
		}
		if ch, err := c.fetchChart(context.Background(), idx, "c", cv); err != nil || ch.flat["a"] == nil {
			t.Fatal(ch, err)
		}
	}
	run()
	if run(); sent != 2 || asked != 3 {
		t.Errorf("sent %d of %d, want 2 of 3: the index once, the chart once, and a question", sent, asked)
	}
	// A new index, with a chart published again under the same version.
	body = "entries:\n  c:\n  - {version: 1.0.0, urls: [c.tgz], digest: b}\n"
	if run(); sent != 4 {
		t.Errorf("sent %d, want both again", sent)
	}
	old := time.Now().Add(-2 * cacheFor)
	files, _ := os.ReadDir(dir)
	_ = os.Chtimes(filepath.Join(dir, files[0].Name()), old, old)
	(&Client{CacheDir: dir}).CleanCache()
	if left, _ := os.ReadDir(dir); len(left) != len(files)-1 {
		t.Errorf("%d files left of %d", len(left), len(files))
	}
}

func TestTurnedOff(t *testing.T) {
	dir := writeTree(t, map[string]string{"main.tf": `terraform {
  backend "x" {}
}
resource "helm_release" "a" {
  repository = "https://a.example"
  chart      = "c"
  version    = "1.0.0"
  set {
    name  = "s.off"
    value = "false"
  }
  set_sensitive = [{ name = "s.on", value = true }, { name = "s.list_off", value = false }]
  values = [
    "y:\n  off: false\n  quoted: \"false\"\n  both: false\n",
    yamlencode({ o = { off = false, on = true, unknown = var.x }, y = { both = true } }),
  ]
}
`})
	rs, _, err := Scan(dir)
	if err != nil || len(rs) != 1 {
		t.Fatal(rs, err)
	}
	if want := []string{"s.off", "s.list_off", "o.off", "y.off"}; !reflect.DeepEqual(rs[0].Off, want) {
		t.Errorf("off: %v, want %v", rs[0].Off, want)
	}
	flat := map[string]any{}
	for _, k := range append(rs[0].SetNames, rs[0].ValueKeys...) {
		flat[k] = true
	}
	rep := Report{Release: rs[0]}
	diffValues(&rep, &chart{flat: flat}, &chart{flat: map[string]any{}})
	if len(rep.OffGone) != 4 || len(rep.OverridesGone) != 5 {
		t.Errorf("turned off %v, others %v", rep.OffGone, rep.OverridesGone)
	}
}
