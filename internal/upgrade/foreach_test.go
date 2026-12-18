package upgrade

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// found scans files and returns "address version" -> "file|stacks|chart|repo|settings|unread",
// after checking that every upgrade edits exactly its own version.
func found(t *testing.T, files map[string]string) (map[string]string, []Skip) {
	t.Helper()
	rs, skips, err := Scan(writeTree(t, files))
	if err != nil {
		t.Fatal(err)
	}
	out, keys := map[string]string{}, map[string]bool{}
	for _, r := range rs {
		var stacks []string
		for _, in := range r.Instances {
			stacks = append(stacks, in.Stack)
		}
		out[r.Address()+" "+r.Version] = strings.Join([]string{r.Rel, strings.Join(stacks, ","), r.Chart, strings.TrimPrefix(r.Repository, "https://"),
			strings.Join(append(slices.Clone(r.SetNames), r.ValueKeys...), ","), strings.Join(r.ValuesUnread, ",")}, "|")
		if keys[r.Key()] {
			t.Errorf("two upgrades share the key %s", r.Key())
		}
		keys[r.Key()] = true
		src, _ := os.ReadFile(r.File)
		got, err := VersionChange(r, "9.9.9").Apply(append([]byte("\n"), src...))
		want := "\n" + string(src[:r.VersionAt[0]]) + "9.9.9" + string(src[r.VersionAt[1]:])
		if err != nil || string(got) != want {
			t.Errorf("%s: %v\n%s", r.Address(), err, got)
		}
	}
	return out, skips
}

func TestForEach(t *testing.T) {
	const backend = "terraform {\n  backend \"x\" {}\n}\n"
	const release = `resource "helm_release" "this" {
  for_each   = FOR
  chart      = try(each.value.chart, each.key)
  repository = each.value.repo
  version    = each.value.version
  values     = [each.value.values, file("${path.module}/values/${each.key}.yaml")]
}
`
	got, skips := found(t, map[string]string{
		// A map in a local, filtered, with one item that has no version.
		"a/main.tf": backend + strings.Replace(release, "FOR", "{ for k, v in local.charts : k => v if v.on }", 1) + `locals {
  charts = {
    argo = { repo = "https://argo.example", version = "1.0.0", chart = "argo-cd", on = true, values = yamlencode({ a = { b = 1 } }) }
    "cert-manager" = {
      repo    = "https://cert.example"
      version = "1.0.0"
      values  = "x: 1"
    }
    none = { repo = "https://n.example", values = "" }
  }
}
`,
		"a/values/argo.yaml": "from_file: 1\n",
		// Written in the resource itself.
		"b/main.tf": backend + strings.Replace(release, "FOR", `{ x = { repo = "https://x.example", version = "2.0.0", values = "v: 1" } }`, 1),
		// A module that two stacks give different maps.
		"m/main.tf":  "variable \"charts\" {}\n" + strings.Replace(release, "FOR", "var.charts", 1),
		"s1/main.tf": backend + "module \"m\" {\n  source = \"../m\"\n  charts = { p = { repo = \"https://p.example\", version = \"3.0.0\", values = \"\" }, q = { repo = \"https://q.example\", version = \"3.1.0\", values = \"\" } }\n}\n",
		"s2/main.tf": backend + "module \"m\" {\n  source = \"../m\"\n  charts = { p = { repo = \"https://p.example\", version = \"3.2.0\", values = \"\" } }\n}\n",
		// A map made from a list.
		"l/main.tf": backend + strings.Replace(release, "FOR", "local.by_name", 1) + `locals {
  by_name = { for c in local.list : c.name => c if c.name != "z" }
  list = [
    { name = "one", repo = "https://one.example", version = "5.0.0", values = "k: 1" },
    { name = "two", repo = "https://two.example", version = "5.0.0", values = "" },
  ]
}
`,
		// Maps merged, the later one winning.
		"g/main.tf": backend + strings.Replace(release, "FOR", `merge(local.base, { y = { repo = "https://y.example", version = "6.2.0", values = "" } })`, 1) + `locals {
  base = {
    y = { repo = "https://y.example", version = "6.0.0", values = "" }
    w = { repo = "https://w.example", version = "6.1.0", values = "" }
  }
}
`,
		// Computed, so not readable.
		"c/main.tf": backend + strings.Replace(release, "FOR", `{ for c in concat(local.a, local.b) : c.name => c }`, 1),
		// Creates one chart many times: nothing to expand.
		"d/main.tf": backend + "resource \"helm_release\" \"same\" {\n  for_each = toset([\"a\", \"b\"])\n  chart = \"c\"\n  repository = \"https://d.example\"\n  version = \"4.0.0\"\n}\n",
	})
	want := map[string]string{
		`helm_release.this["argo"] 1.0.0`:         "a/main.tf|a|argo-cd|argo.example|a.b,from_file|",
		`helm_release.this["cert-manager"] 1.0.0`: "a/main.tf|a|cert-manager|cert.example|x|a/values/cert-manager.yaml (not found)",
		`helm_release.this["x"] 2.0.0`:            "b/main.tf|b|x|x.example|v|b/values/x.yaml (not found)",
		`helm_release.this["p"] 3.0.0`:            "s1/main.tf|s1|p|p.example||m/values/p.yaml (not found)",
		`helm_release.this["q"] 3.1.0`:            "s1/main.tf|s1|q|q.example||m/values/q.yaml (not found)",
		`helm_release.this["p"] 3.2.0`:            "s2/main.tf|s2|p|p.example||m/values/p.yaml (not found)",
		`helm_release.this["one"] 5.0.0`:          "l/main.tf|l|one|one.example|k|l/values/one.yaml (not found)",
		`helm_release.this["two"] 5.0.0`:          "l/main.tf|l|two|two.example||l/values/two.yaml (not found)",
		`helm_release.this["y"] 6.2.0`:            "g/main.tf|g|y|y.example||g/values/y.yaml (not found)",
		`helm_release.this["w"] 6.1.0`:            "g/main.tf|g|w|w.example||g/values/w.yaml (not found)",
		`helm_release.same 4.0.0`:                 "d/main.tf|d|c|d.example||",
	}
	if !reflect.DeepEqual(got, want) {
		for k, v := range got {
			if want[k] != v {
				t.Errorf("%s: %s\nwant %s", k, v, want[k])
			}
		}
		t.Errorf("%d releases, want %d", len(got), len(want))
	}
	if len(skips) != 2 || skips[0].Kind != NoVersion || skips[1].Kind != Unreadable {
		t.Errorf("skips %+v, want the item without a version and the computed map", skips)
	}
}

func TestTfvars(t *testing.T) {
	release := func(version string) string {
		return "resource \"helm_release\" \"r\" {\n  chart = \"c\"\n  repository = \"https://a.example\"\n  version = " + version + "\n}\n"
	}
	got, skips := found(t, map[string]string{
		// One file for each environment, under the stack.
		"app/main.tf":          "variable \"v\" {\n  default = \"0.1.0\"\n}\n" + release("var.v"),
		"app/env/prod.tfvars":  "# prod\nv = \"1.0.0\"\n",
		"app/env/stage.tfvars": "v = \"1.1.0\"\n",
		// The same in JSON.
		"json/main.tf":               "variable \"o\" {}\n" + release("var.o.v"),
		"json/terraform.tfvars.json": "{\n  \"n\": [1, null],\n  \"o\": {\"v\": \"7.0.0\"}\n}\n",
		"json/bad.tfvars.json":       "{\"o\": ",
		// Loaded by itself, inside an object, through a module.
		"root/main.tf":          "variable \"charts\" {}\nmodule \"m\" {\n  source = \"../m\"\n  v = var.charts.c\n}\n",
		"root/terraform.tfvars": "charts = { c = { version = \"2.0.0\" } }\n",
		"m/main.tf":             "variable \"v\" {}\n" + release("var.v.version"),
		// A stack in a folder under another: its file isn't the outer one's.
		"outer/main.tf":                "variable \"v\" {\n  default = \"3.0.0\"\n}\n" + release("var.v"),
		"outer/inner/main.tf":          "variable \"v\" {}\n",
		"outer/inner/terraform.tfvars": "v = \"6.6.6\"\n",
		// Passed on as it is.
		"pass/main.tf":       "variable \"x\" {}\nmodule \"n\" {\n  source = \"../n\"\n  v = var.x\n}\n",
		"pass/a.auto.tfvars": "x = \"5.0.0\"\n",
		"n/main.tf":          "variable \"v\" {}\n" + release("var.v"),
	})
	want := map[string]string{
		"helm_release.r 1.0.0": "app/env/prod.tfvars|app/env/prod.tfvars|c|a.example||",
		"helm_release.r 1.1.0": "app/env/stage.tfvars|app/env/stage.tfvars|c|a.example||",
		"helm_release.r 2.0.0": "root/terraform.tfvars|root|c|a.example||",
		"helm_release.r 3.0.0": "outer/main.tf||c|a.example||",
		"helm_release.r 7.0.0": "json/terraform.tfvars.json|json|c|a.example||",
		"helm_release.r 5.0.0": "pass/a.auto.tfvars|pass|c|a.example||",
	}
	if !reflect.DeepEqual(got, want) || len(skips) != 0 {
		t.Errorf("got %q\nwant %q\nskips %+v", got, want, skips)
	}
}
