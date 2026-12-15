package upgrade

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const tf = `
# Asset inventory.
resource "helm_release" "helpdesk" {
  name       = "helpdesk"
  namespace  = "tools"
  repository = "https://charts.example.com/stable"
  chart      = "helpdesk"
  version    = "3.4.0" # pinned

  values = [<<-EOT
    config:
      helpdesk:
        version = "9.9.9"
        url: "https://assets.example.com/{weird}"
    EOT
  ]

  set {
    name  = "image.tag"
    value = "v6.1.0"
  }
  set_sensitive {
    name  = "config.mysql.password"
    value = var.db_password
  }
  set {
    name  = "ingress.annotations.nginx\\.ingress\\.kubernetes\\.io/proxy-body-size"
    value = "${var.size}m"
  }
}

resource "helm_release" "ingress" {
  name       = "ingress-nginx"
  repository = "https://kubernetes.github.io/ingress-nginx"
  chart      = "ingress-nginx"
  version    = "4.10.1"
  /* a { brace } in a comment */
  timeout    = "${format("%ds", 300)}"
}

resource "helm_release" "from_var" {
  repository = var.repo
  chart      = "x"
  version    = var.version
}
`

func TestParseReleases(t *testing.T) {
	rs := parseReleases("main.tf", []byte(tf))
	if len(rs) != 3 || rs[2].repoRef == nil || rs[2].VersionVar != "version" {
		t.Fatalf("got %d releases, want 3, the last to be looked up by Scan: %+v", len(rs), rs)
	}
	s := rs[0]
	if s.Name != "helpdesk" || s.Chart != "helpdesk" || s.Version != "3.4.0" || s.Repository != "https://charts.example.com/stable" {
		t.Errorf("helpdesk = %+v", s)
	}
	if want := []string{"image.tag", "config.mysql.password"}; !reflect.DeepEqual(s.SetNames, want) {
		t.Errorf("set names = %v, want %v (the escaped one has a backslash and is skipped)", s.SetNames, want)
	}
	if got := tf[s.VersionAt[0]:s.VersionAt[1]]; got != "3.4.0" {
		t.Errorf("version range points at %q", got)
	}
	if rs[1].Name != "ingress" || rs[1].Version != "4.10.1" {
		t.Errorf("ingress = %+v", rs[1])
	}
}

func TestSetVersion(t *testing.T) {
	rs := parseReleases("main.tf", []byte(tf))
	out, ok := SetVersion([]byte(tf), rs[0], "3.5.1")
	if !ok {
		t.Fatal("SetVersion refused")
	}
	if strings.Count(string(out), `version    = "3.5.1" # pinned`) != 1 || !strings.Contains(string(out), `version = "9.9.9"`) {
		t.Errorf("edit touched the wrong place:\n%s", out)
	}
	if len(out) != len(tf) {
		t.Errorf("only the version should change: %d vs %d bytes", len(out), len(tf))
	}
	if _, ok := SetVersion([]byte(strings.Replace(tf, "3.4.0", "3.4.2", 1)), rs[0], "3.5.1"); ok {
		t.Error("SetVersion should refuse a file that changed since the scan")
	}
}

// Helm provider 3 takes set as a list of objects, on one line or several.
func TestParseReleasesSetList(t *testing.T) {
	src := `
resource "helm_release" "podinfo" {
  repository = "https://stefanprodan.github.io/podinfo"
  chart      = "podinfo"
  version    = "6.9.0"
  set = [
    { name = "replicaCount", value = "1" },
    {
      name  = "ui.message"
      value = "hi [there]"
    },
  ]
  set_sensitive = [{ name = "redis.password", value = var.pw }]
  values = [yamlencode({ name = "not-a-set" })]
}
`
	rs := parseReleases("main.tf", []byte(src))
	if len(rs) != 1 {
		t.Fatalf("got %d releases, want 1", len(rs))
	}
	want := []string{"replicaCount", "ui.message", "redis.password"}
	if !reflect.DeepEqual(rs[0].SetNames, want) {
		t.Fatalf("SetNames = %q, want %q", rs[0].SetNames, want)
	}
	if rs[0].Version != "6.9.0" {
		t.Fatalf("Version = %q", rs[0].Version)
	}
}

// The plan names a release by its full address in one stack. A module
// used by several stacks, or twice in one, creates one release per use.
func TestScanInstances(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	release := func(name string) string {
		return `
resource "helm_release" "` + name + `" {
  repository = "https://charts.example"
  chart      = "x"
  version    = "1.0.0"
}
`
	}
	backend := "terraform {\n  backend \"s3\" {}\n}\n"
	write("envs/prod/main.tf", backend+`module "cert_manager" {
  source = "../../modules/cert-manager"
}
module "eu" {
  source = "../../modules/region"
}
module "us" {
  source = "../../modules/region"
}
module "remote" {
  source = "git::https://example.com/x.git"
}
`+release("top"))
	write("envs/prod/monitoring.tf", `
resource "helm_release" "from_var" {
  repository = "https://charts.example"
  chart      = "monitoring"
  version    = var.monitoring_version
}
resource "helm_release" "local_chart" {
  chart = "./charts/app"
}
`)
	write("envs/stage/main.tf", backend+`module "cert_manager" {
  source = "../../modules/cert-manager"
}
`)
	write("modules/cert-manager/main.tf", release("cert_manager"))
	write("modules/region/main.tf", `module "ingress" {
  source = "../ingress"
}
`)
	write("modules/ingress/main.tf", release("nginx"))
	write("modules/unused/main.tf", release("console"))                   // loaded from another repository, maybe
	write("standalone/main.tf", "provider \"helm\" {}\n"+release("solo")) // a stack nothing loads

	rs, skips, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]Instance{}
	for _, r := range rs {
		got[r.Name] = r.Instances
	}
	want := map[string][]Instance{
		"top":          {{"envs/prod", "helm_release.top"}},
		"cert_manager": {{"envs/prod", "module.cert_manager.helm_release.cert_manager"}, {"envs/stage", "module.cert_manager.helm_release.cert_manager"}},
		"nginx":        {{"envs/prod", "module.eu.module.ingress.helm_release.nginx"}, {"envs/prod", "module.us.module.ingress.helm_release.nginx"}},
		"console":      nil,
		"solo":         {{"standalone", "helm_release.solo"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instances:\n got %v\nwant %v", got, want)
	}

	if len(skips) != 2 {
		t.Fatalf("skips = %+v, want 2", skips)
	}
	if k := skips[0]; k.Name != "from_var" || k.Rel != filepath.Join("envs", "prod", "monitoring.tf") || k.Line != 2 || k.Reason != "version = var.monitoring_version, and it has no default" {
		t.Errorf("skip 0 = %+v", k)
	}
	if k := skips[1]; k.Name != "local_chart" || k.Line != 7 || k.Reason != "no repository, no version" {
		t.Errorf("skip 1 = %+v", k)
	}

	labels := map[string]string{}
	for _, r := range rs {
		labels[r.Name] = Label(r)
	}
	if l := labels["cert_manager"]; l != "module.cert_manager.helm_release.cert_manager in envs/prod, envs/stage (modules/cert-manager/main.tf)" {
		t.Errorf("label = %q", l)
	}
	if l := labels["console"]; !strings.Contains(l, "address unknown") {
		t.Errorf("label = %q", l)
	}
}

// A release whose version is var.X is upgraded where X is set: in each
// module call, so each stack gets its own upgrade, or in the default.
func TestScanVersionVar(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backend := "terraform {\n  backend \"gcs\" {}\n}\n"
	call := func(args string) string {
		return backend + "module \"argocd\" {\n  source = \"../../modules/argocd\"\n" + args + "}\n"
	}
	write("modules/argocd/main.tf", `resource "helm_release" "argocd" {
  repository = "https://argoproj.github.io/argo-helm"
  chart      = "argo-cd"
  version    = var.chart_version # set per stack
}
`)
	write("modules/argocd/variables.tf", `variable "chart_version" {
  type    = string
  default = "7.0.0"
}
`)
	write("envs/stage/main.tf", call("  chart_version = \"7.3.0\" # stage goes first\n"))
	write("envs/prod/main.tf", call("  chart_version = \"7.1.0\"\n"))
	write("envs/demo/main.tf", call(""))
	write("envs/dev/main.tf", call("  chart_version = var.argocd_version\n"))

	rs, skips, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	type got struct {
		version, rel, pin string
		stacks            []string
	}
	var gs []got
	for _, r := range rs {
		g := got{version: r.Version, rel: r.Rel, pin: r.PinModule}
		for _, in := range r.Instances {
			g.stacks = append(g.stacks, in.Stack+" "+in.Address)
		}
		gs = append(gs, g)
	}
	addr := "module.argocd.helm_release.argocd"
	want := []got{
		{"7.1.0", "envs/prod/main.tf", "argocd", []string{"envs/prod " + addr}},
		{"7.3.0", "envs/stage/main.tf", "argocd", []string{"envs/stage " + addr}},
		{"7.0.0", "modules/argocd/variables.tf", "", []string{"envs/demo " + addr}},
	}
	if !reflect.DeepEqual(gs, want) {
		t.Fatalf("releases:\n got %+v\nwant %+v", gs, want)
	}
	if len(skips) != 1 || skips[0].Reason != "version = var.chart_version, and module.argocd in envs/dev/main.tf sets it to var.argocd_version" {
		t.Fatalf("skips = %+v", skips)
	}

	// The upgrade edits the module call's argument, and only that, after
	// finding it again in a fresh copy of the file.
	stage := rs[1]
	src, _ := os.ReadFile(stage.File)
	src = append([]byte("# a line added on the base branch\n"), src...)
	fresh, ok := Relocate(stage, src)
	if !ok || fresh.Version != "7.3.0" {
		t.Fatalf("Relocate = %+v %v", fresh, ok)
	}
	out, ok := SetVersion(src, fresh, "7.4.1")
	if !ok || !strings.Contains(string(out), `chart_version = "7.4.1" # stage goes first`) || strings.Count(string(out), "7.4.1") != 1 {
		t.Fatalf("SetVersion:\n%s", out)
	}
	if k := stage.Key(); k != "argocd-envs/stage" {
		t.Errorf("Key = %q", k)
	}
	if l := Label(stage); l != addr+" in envs/stage (modules/argocd/main.tf, version set by module.argocd in envs/stage/main.tf)" {
		t.Errorf("Label = %q", l)
	}

	def := rs[2]
	src, _ = os.ReadFile(def.File)
	fresh, ok = Relocate(def, src)
	if out, ok2 := SetVersion(src, fresh, "7.0.5"); !ok || !ok2 || !strings.Contains(string(out), `default = "7.0.5"`) {
		t.Fatalf("default SetVersion: %v %v\n%s", ok, ok2, out)
	}
}

func parseReleases(file string, src []byte) []Release {
	body, _ := parseBody(file, src)
	rs, _ := readReleases(file, src, body)
	return rs
}
