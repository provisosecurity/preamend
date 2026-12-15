package upgrade

import (
	"strings"
	"testing"
)

const stackTF = `terraform {
  backend "gcs" {}
}

module "argocd" {
  source = "../../modules/argocd"
  name   = "argocd" # keep
}

module "other" {
  source = "../../modules/other"
}
`

// The added line lands after source, and the block comes out the way
// terraform fmt writes it: = and the trailing comments realigned.
func TestStageChangeFormats(t *testing.T) {
	c := CallRef{File: "main.tf", Module: "argocd"}
	out, err := StageChange(c, "chart_version", "7.4.1").Apply([]byte(stackTF))
	if err != nil {
		t.Fatal(err)
	}
	want := `module "argocd" {
  source        = "../../modules/argocd"
  chart_version = "7.4.1"  # preamend: stage-first
  name          = "argocd" # keep
}
`
	if !strings.Contains(string(out), want) {
		t.Fatalf("got:\n%s", out)
	}
	if !strings.Contains(string(out), "module \"other\" {\n  source = \"../../modules/other\"\n}") {
		t.Errorf("another module changed:\n%s", out)
	}
	if _, err := StageChange(c, "chart_version", "7.5.0").Apply(out); err == nil {
		t.Error("a second stage line should be refused")
	}

	// Removing it gives back the original file, byte for byte.
	back, err := UnstageChange(c, "chart_version").Apply(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(back) != stackTF {
		t.Fatalf("after removal:\n%s", back)
	}
}

// A line a person wrote is never removed, and an unformatted block isn't
// reformatted around the edit.
func TestUnstageLeavesPeoplesLines(t *testing.T) {
	src := "module \"argocd\" {\n  source = \"../x\"\n  chart_version = \"7.1.0\"\n}\n"
	c := CallRef{File: "main.tf", Module: "argocd"}
	if _, err := UnstageChange(c, "chart_version").Apply([]byte(src)); err == nil || !strings.Contains(err.Error(), "without the") {
		t.Fatalf("err = %v", err)
	}
	unformatted := "module \"argocd\" {\n  source=\"../x\"\n}\n"
	out, err := StageChange(c, "v", "1.0.0").Apply([]byte(unformatted))
	if err != nil || !strings.HasPrefix(string(out), "module \"argocd\" {\n  source=\"../x\"\n  v = \"1.0.0\"") {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestGroup(t *testing.T) {
	def := Release{Name: "argocd", Chart: "argo-cd", ResourceRel: "modules/argocd/main.tf", VersionVar: "chart_version", Version: "7.0.0",
		Instances: []Instance{{"envs/prod", "module.argocd.helm_release.argocd"}}}
	stage := def
	stage.PinModule, stage.StageFirst, stage.Version = "argocd", true, "7.4.1"
	stage.Instances = []Instance{{"envs/stage", "module.argocd.helm_release.argocd"}}
	own := def
	own.PinModule, own.Version = "argocd", "7.2.0" // a person's pin in another stack
	plain := Release{Name: "nginx", Version: "4.0.0"}

	rest, promos, problems := Group([]Release{def, stage, own, plain})
	if len(problems) != 0 || len(promos) != 1 || promos[0].To != "7.4.1" || len(promos[0].Stage) != 1 {
		t.Fatalf("promos %+v problems %q", promos, problems)
	}
	if len(rest) != 2 || rest[0].Version != "7.2.0" || rest[1].Name != "nginx" {
		t.Fatalf("rest = %+v", rest)
	}
	if n := len(promos[0].Changes()); n != 2 {
		t.Errorf("changes = %d, want the default and one unstage", n)
	}

	// Stage behind the default: only the lines go.
	behind := stage
	behind.Version = "6.9.0"
	_, promos, _ = Group([]Release{def, behind})
	if promos[0].To != "7.0.0" || len(promos[0].Changes()) != 1 {
		t.Errorf("behind: %+v", promos[0])
	}

	// Two stages that disagree are left for a person.
	other := stage
	other.Version = "7.3.0"
	_, promos, problems = Group([]Release{def, stage, other})
	if len(promos) != 0 || len(problems) != 1 || !strings.Contains(problems[0], "disagree") {
		t.Errorf("disagree: %+v %q", promos, problems)
	}
}

func TestSplitStage(t *testing.T) {
	r := Release{DefaultCalls: []CallRef{
		{Module: "argocd", Stacks: []string{"gcp/projects/stage/eu"}},
		{Module: "argocd", Stacks: []string{"gcp/projects/prod/eu"}},
		{Module: "argocd", Stacks: []string{"gcp/projects/prod/us"}},
	}}
	stage, rest := SplitStage(r, []string{"stage"})
	if len(stage) != 1 || len(rest) != 2 {
		t.Fatalf("stage %v rest %v", stage, rest)
	}
	if stage, _ := SplitStage(r, []string{"stage", "prod/us"}); len(stage) != 2 {
		t.Errorf("two patterns: %v", stage)
	}
}
