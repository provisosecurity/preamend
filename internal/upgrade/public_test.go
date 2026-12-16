package upgrade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Layouts found in public Terraform repositories.
func TestScanPublicLayouts(t *testing.T) {
	dir := t.TempDir()
	for rel, body := range map[string]string{
		"crlf/main.tf": "resource \"helm_release\" \"jenkins\" {\r\n  chart = \"jenkins\"\r\n  repository = \"https://charts.jenkins.io\"\r\n  version = \"3.11.3\"\r\n}\r\n",
		"vars/main.tf": `variable "chart" { 
  default = "cert-manager"
}
variable "repo" {
  default = "https://charts.jetstack.io"
}
variable "ver" {
  default = "1.2.3"
}
locals {
  chart = var.chart
}
resource "helm_release" "by_ref" {
  chart      = local.chart
  repository = var.repo
  version    = var.ver
}
`,
		"oci/main.tf":         "resource \"helm_release\" \"oci\" {\n  chart = \"oci://ghcr.io/acme/charts/app\"\n  version = \"1.0.0\"\n}\n",
		"tfvars/main.tf":      "variable \"v\" {\n  default = \"1.0.0\"\n}\nresource \"helm_release\" \"in_tfvars\" {\n  chart = \"a\"\n  repository = \"https://a.example\"\n  version = var.v\n}\n",
		"tfvars/env/p.tfvars": "v = \"2.0.0\"\n",
		"shared/main.tf":      "variable \"chart\" {\n  default = \"a\"\n}\nresource \"helm_release\" \"differs\" {\n  chart = var.chart\n  repository = \"https://a.example\"\n  version = \"1.0.0\"\n}\n",
		"one/main.tf":         "module \"s\" {\n  source = \"../shared\"\n}\n",
		"two/main.tf":         "module \"s\" {\n  source = \"../shared\"\n  chart = \"b\"\n}\n",
		"unpinned/main.tf":    "resource \"helm_release\" \"unpinned\" {\n  chart = \"a\"\n  repository = \"https://a.example\"\n}\n",
		"localchart/main.tf":  "resource \"helm_release\" \"folder\" {\n  chart = \"${path.module}/chart\"\n}\n",
		"broken/main.tf":      "resource \"helm_release\" \"broken\" {\n  chart = \"a\"\n",
	} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rs, skips, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rs {
		got[r.Name] = r.Repository + " " + r.Chart + " " + r.Version
		if r.Name == "jenkins" {
			src, _ := os.ReadFile(r.File)
			out, err := VersionChange(r, "3.12.0").Apply(src)
			if err != nil || string(out) != strings.Replace(string(src), "3.11.3", "3.12.0", 1) {
				t.Errorf("edit with Windows line endings: %q, %v", out, err)
			}
		}
	}
	for _, s := range skips {
		got[s.Name] = s.Kind
	}
	for name, want := range map[string]string{
		"jenkins":   "https://charts.jenkins.io jenkins 3.11.3",
		"by_ref":    "https://charts.jetstack.io cert-manager 1.2.3",
		"oci":       "oci://ghcr.io/acme/charts app 1.0.0",
		"in_tfvars": "https://a.example a 2.0.0",
		"differs":   Unreadable, // two callers, two charts
		"unpinned":  NoVersion,
		"folder":    LocalChart,
		"":          Unreadable, // broken/main.tf
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
}

func TestStageChangeWindowsLineEndings(t *testing.T) {
	src := "module \"a\" {\r\n  source = \"../a\"\r\n}\r\n"
	c := CallRef{File: "main.tf", Module: "a"}
	out, err := StageChange(c, "v", "1.0.0").Apply([]byte(src))
	if err != nil || strings.Count(string(out), "\n") != strings.Count(string(out), "\r\n") || !strings.Contains(string(out), StageMarker) {
		t.Fatalf("got %q, %v", out, err)
	}
	back, err := UnstageChange(c, "v").Apply(out)
	if err != nil || string(back) != src {
		t.Fatalf("after removal %q, %v", back, err)
	}
}

// cert-manager publishes v1.21.3; Terraform may say 1.19.4.
func TestVersionPrefix(t *testing.T) {
	idx := Index{Entries: map[string][]ChartVersion{"cm": {{Version: "v1.21.3"}, {Version: "v1.20.0"}, {Version: "v1.19.4"}}}}
	for from, want := range map[string]string{"1.19.4": "1.21.3", "v1.19.4": "v1.21.3"} {
		to, ok := idx.Newest("cm", from, "minor")
		if _, found := idx.Find("cm", from); !ok || to.Version != want || !found || len(idx.Between("cm", from, to.Version)) != 2 {
			t.Errorf("from %s: %q, want %q", from, to.Version, want)
		}
	}
	idx.oci = &ociRepo{} // a tag must match exactly
	if to, ok := idx.Newest("cm", "1.19.4", "minor"); ok {
		t.Errorf("OCI: %q", to.Version)
	}
}

func TestKeySeparatesFolders(t *testing.T) {
	a := Release{Name: "operator", ResourceRel: "prod/eu/main.tf"}
	b := Release{Name: "operator", ResourceRel: "prod/us/main.tf"}
	c := Release{Name: "this", ResourceRel: "modules/x/main.tf", Rel: "prod/main.tf", PinModule: "x"}
	d := Release{Name: "this", ResourceRel: "modules/y/main.tf", Rel: "prod/main.tf", PinModule: "y"}
	if a.Key() == b.Key() || c.Key() == d.Key() {
		t.Errorf("%q %q %q %q", a.Key(), b.Key(), c.Key(), d.Key())
	}
}
