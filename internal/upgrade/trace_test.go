package upgrade

import (
	"os"
	"strings"
	"testing"
)

func TestVersionInsideObject(t *testing.T) {
	const release = `resource "helm_release" "NAME" {
  repository = "https://a.example"
  chart      = "c"
  version    = VERSION
}
`
	rel := func(name, version string) string {
		return strings.NewReplacer("NAME", name, "VERSION", version).Replace(release)
	}
	const stack = "terraform {\n  backend \"x\" {}\n}\n"
	dir := writeTree(t, map[string]string{
		"m/main.tf": "variable \"app\" {\n  default = { version = \"1.0.0\" }\n}\n" + rel("a", `var.app.version`),
		"stage/main.tf": stack + `module "a" {
  source = "../m"
  app    = { name = "x", "version" = "1.1.0" }
}
`,
		"prod/main.tf": stack + `locals {
  apps = { a = { version = "1.2.0" }, b = { version = "1.3.0" } }
}
module "b" {
  source = "../m"
  app    = local.apps.a
}
module "c" {
  source = "../m"
  app    = local.apps.b
}
`,
		"dev/main.tf":   stack + "module \"a\" {\n  source = \"../m\"\n}\n",
		"one/main.tf":   stack + "locals {\n  v = \"2.0.0\"\n}\n" + rel("base", `local.v`) + rel("istiod", `local.v`),
		"try/main.tf":   stack + "locals {\n  x = { other = 1 }\n  v = { w = \"3.0.0\" }\n  y = try(local.x.version, local.v[\"w\"])\n}\n" + rel("tried", `local.y`),
		"vars/main.tf":  stack + "variable \"o\" {}\n" + rel("in_tfvars", `var.o.version`),
		"vars/a.tfvars": "o = { version = \"1.0.0\" }\n",
		"loop/main.tf":  stack + "locals {\n  a = local.b\n  b = local.a\n}\n" + rel("loop", `local.a.v`),
		"lost/main.tf":  "variable \"o\" {}\n" + rel("lost", `var.o.version`),
	})
	rs, skips, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	keys := map[string]bool{}
	for _, r := range rs {
		var where []string
		for _, in := range r.Instances {
			where = append(where, in.Stack+":"+in.Address)
		}
		got[r.Name+" "+r.Version] = r.Pin.String() + " " + r.Rel + " " + strings.Join(where, ",")
		if keys[r.Key()] {
			t.Errorf("two upgrades share the key %s", r.Key())
		}
		keys[r.Key()] = true
		if (len(r.Shared) == 1) != (r.Version == "2.0.0") {
			t.Errorf("%s shared with %v", r.Name, r.Shared)
		}
		src, _ := os.ReadFile(r.File)
		// Find it again after the file has moved on.
		out, err := VersionChange(r, "9.9.9").Apply(append([]byte("# a new line\n"), src...))
		if want := "# a new line\n" + strings.Replace(string(src), r.Version, "9.9.9", 1); err != nil || string(out) != want {
			t.Errorf("%s: %v\n%s", r.Name, err, out)
		}
	}
	for k, want := range map[string]string{
		"a 1.0.0":         "app.version m/main.tf dev:module.a.helm_release.a",
		"a 1.1.0":         "app.version stage/main.tf stage:module.a.helm_release.a",
		"a 1.2.0":         "apps.a.version prod/main.tf prod:module.b.helm_release.a",
		"a 1.3.0":         "apps.b.version prod/main.tf prod:module.c.helm_release.a",
		"base 2.0.0":      "v one/main.tf one:helm_release.base",
		"istiod 2.0.0":    "v one/main.tf one:helm_release.istiod",
		"tried 3.0.0":     "v.w try/main.tf try:helm_release.tried",
		"in_tfvars 1.0.0": "o.version vars/a.tfvars vars/a.tfvars:helm_release.in_tfvars",
	} {
		if got[k] != want {
			t.Errorf("%s: %q, want %q", k, got[k], want)
		}
	}
	if len(rs) != 8 || len(skips) != 2 {
		t.Errorf("%d releases, want 8; skips %+v, want loop and lost", len(rs), skips)
	}
}
