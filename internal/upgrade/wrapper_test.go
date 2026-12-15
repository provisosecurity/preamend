package upgrade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanWrapperModules(t *testing.T) {
	dir := t.TempDir()
	for rel, body := range map[string]string{
		"main.tf": `provider "helm" {}

module "kubecost" {
  source  = "aws-ia/eks-blueprints-addon/aws"
  version = "~> 1.0"

  chart         = "cost-analyzer"
  chart_version = "1.103.3"
  repository    = "oci://public.ecr.aws/kubecost"
  set = [
    { name = "a.b", value = "1" },
  ]
}

module "addons" {
  source  = "aws-ia/eks-blueprints-addons/aws"
  version = "1.16.0"
  argocd = {
    chart_version = "5.0.0"
  }
}

module "plain_module" {
  source  = "terraform-aws-modules/eks/aws"
  version = "20.0.0"
}

module "set_here" {
  source = "./tried_set"
  ecs    = { chart_version = "9.9.9" }
}
`,
		"tried/main.tf": `module "ecs" {
  source        = "aws-ia/eks-blueprints-addon/aws"
  version       = "1.1.1"
  chart         = "ecs-chart"
  chart_version = try(var.ecs.chart_version, "1.0.4")
  repository    = try(var.ecs.repository, "oci://public.ecr.aws/ack")
}
resource "helm_release" "ecs" {
  chart      = try(var.cfg["chart"], local.name)
  repository = try(var.cfg["repository"], "https://a.example")
  version    = try(var.cfg["version"], "2.0.0")
}
locals {
  name = "from-local"
}
`,
		"tried_set/main.tf": `resource "helm_release" "replaced" {
  chart      = "x"
  repository = "https://a.example"
  version    = try(var.ecs.chart_version, "1.0.4")
}
`,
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
		got[r.Address()] = r.Repository + " " + r.Chart + " " + r.Version
		src, _ := os.ReadFile(r.File)
		out, err := VersionChange(r, "7.7.7").Apply(src)
		if err != nil || string(out) != strings.Replace(string(src), `"`+r.Version+`"`, `"7.7.7"`, 1) {
			t.Errorf("%s: wrong edit, %v:\n%s", r.Address(), err, out)
		}
		if r.Name == "kubecost" {
			md := Report{Release: r, From: r.Version, To: "1.104.0"}.Markdown()
			if len(r.SetNames) != 1 || !strings.Contains(md, "Only the `chart_version` line") || !strings.Contains(md, "Upgrades `module.kubecost`") {
				t.Errorf("kubecost: %v\n%s", r.SetNames, md)
			}
		}
	}
	for _, s := range skips {
		got["skip "+s.Name] = s.Reason
	}
	for k, want := range map[string]string{
		"module.kubecost":  "oci://public.ecr.aws/kubecost cost-analyzer 1.103.3",
		"module.ecs":       "oci://public.ecr.aws/ack ecs-chart 1.0.4",
		"helm_release.ecs": "https://a.example from-local 2.0.0",
		"skip addons":      "sets a chart version, but aws-ia/eks-blueprints-addons/aws decides which chart",
		"skip replaced":    "a fallback value that var.ecs replaces here",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if len(got) != 5 {
		t.Errorf("got %d entries: %v", len(got), got)
	}
}
