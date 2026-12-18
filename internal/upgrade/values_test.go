package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestValuesShapes(t *testing.T) {
	release := func(name, values string) string {
		return "resource \"helm_release\" \"" + name + "\" {\n  repository = \"https://a.example\"\n  chart = \"c\"\n  version = \"1.0.0\"\n  values = " + values + "\n}\n"
	}
	cases := []struct{ name, values, keys, unread string }{
		{"encode", `[yamlencode({ a = { b = 1, "c.d/e" = var.x }, list = [{ z = 1 }], empty = {} })]`, "a.b a.c.d/e empty list", ""},
		{"heredoc", "[<<-EOT\n    a:\n      b: ${var.x}\n      c: \"${var.y}-z\"\n    %{ if var.on }\n    d:\n      e: 1\n    %{ endif }\n  EOT\n  ]", "a.b a.c d.e", ""},
		{"wrapped", "[<<EOF\n${yamlencode({ a = 1 })}\nEOF\n]", "a", ""},
		{"file", `[file("${path.module}/v/plain.yaml"), "${file("${path.module}/v/more.yaml")}"]`, "more.x plain.x plain.y", ""},
		{"template", `[templatefile("${path.module}/v/t.yaml.tpl", { n = 1 })]`, "hosts t.n t.on", ""},
		{"local", `concat([local.doc], compact([var.on ? yamlencode(merge(local.obj, { m = 1 })) : ""]))`, "doc.a m obj.a", ""},
		{"variable", `[var.values, yamlencode({ a = var.y })]`, "a", "var.values"},
		{"env_file", `[file("${path.module}/${var.env}.yaml")]`, "", "file(...) with a path that depends on a variable"},
		{"outside", `[file("${path.module}/../../../../../../../../../../etc/hosts")]`, "", "outside"},
		{"missing", `[file("${path.module}/nope.yaml")]`, "", "nope.yaml (not found)"},
	}
	files := map[string]string{
		"v/plain.yaml": "plain:\n  x: 1\n  y: [1, 2]\n", "v/more.yaml": "more: {x: 1}\n",
		"v/t.yaml.tpl": "t:\n  n: ${n}\n%{ if n > 1 }\n  on: true\n%{ endif }\nhosts:\n%{ for h in hosts ~}\n  - ${h}\n%{ endfor ~}\n",
		"z_locals.tf":  "locals {\n  doc = yamlencode({ doc = { a = 1 } })\n  obj = { obj = { a = 1 } }\n}\n",
		"main.tf":      "",
		"w/main.tf":    "module \"m\" {\n  source = \"aws-ia/eks-blueprints-addon/aws\"\n  chart = \"c\"\n  repository = \"https://a.example\"\n  chart_version = \"1.0.0\"\n  values = [yamlencode({ w = { a = 1 } })]\n}\n",
	}
	for _, c := range cases {
		files["main.tf"] += release(c.name, c.values)
	}
	rs, _, err := Scan(writeTree(t, files))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Release{}
	for _, r := range rs {
		got[r.Name] = r
	}
	if k := strings.Join(got["m"].ValueKeys, " "); k != "w.a" {
		t.Errorf("wrapper module: %q", k)
	}
	for _, c := range cases {
		r, ok := got[c.name]
		if !ok {
			t.Errorf("%s: not found", c.name)
			continue
		}
		if k := strings.Join(r.ValueKeys, " "); k != c.keys {
			t.Errorf("%s: keys %q, want %q", c.name, k, c.keys)
		}
		if u := strings.Join(r.ValuesUnread, "; "); (c.unread == "") != (u == "") || !strings.Contains(u, c.unread) {
			t.Errorf("%s: unread %q, want %q", c.name, u, c.unread)
		}
	}
}

func TestValuesFileLinkOutside(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(secret, []byte("secret: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := writeTree(t, map[string]string{"main.tf": "resource \"helm_release\" \"a\" {\n  repository = \"https://a.example\"\n  chart = \"c\"\n  version = \"1.0.0\"\n  values = [file(\"${path.module}/v.yaml\")]\n}\n"})
	if err := os.Symlink(secret, filepath.Join(dir, "v.yaml")); err != nil {
		t.Skip(err)
	}
	rs, _, _ := Scan(dir)
	if len(rs) != 1 || len(rs[0].ValueKeys) != 0 || len(rs[0].ValuesUnread) != 1 {
		t.Fatalf("%+v", rs)
	}
}

func packed(t *testing.T, files map[string]string) *chart {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "c/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = zw.Close()
	c, err := readChart(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSettingsThatStopWorking(t *testing.T) {
	deps := "dependencies:\n- {name: redis, alias: cache}\n- {name: packed}\n"
	from := packed(t, map[string]string{
		"Chart.yaml": deps, "charts/redis/values.yaml": "auth: {password: x}\nold: 1\n",
		"values.yaml":      "tracing: {enabled: false, opts: {}}\nmoved: 1\nhidden: {a: 1}\nspread: {max: 1}\npacked: {x: 1}\nannotations: {}\nindexed: {a: 1}\npass: {a: 1}\n",
		"templates/d.yaml": "{{ if .Values.undocumented.flag }}x{{ end }}{{ toYaml .Values.spread }}",
	})
	to := packed(t, map[string]string{
		"Chart.yaml": deps, "charts/redis/values.yaml": "auth: {password: x}\n",
		"values.yaml": "other: 1\nspread: {max: 1}\nannotations: {}\n",
		"templates/d.yaml": `{{ if .Values.moved }}x{{ end }}{{ .Values.hiddenaway }}{{ tpl "x" (dict "s" .Values.spread) }}` +
			`{{ index .Values "indexed" "a" }}{{- with .Values.pass }}{{ toYaml . }}{{ end }}`,
	})
	rep := Report{Release: Release{
		SetNames: []string{"tracing.enabled", "moved", "tracing.opts.deep[0].name"},
		ValueKeys: []string{"tracing.enabled", "hidden.a", "undocumented.flag", "indexed.a", "pass.a", "spread.labelSelector",
			"annotations.x", "cache.auth.password", "cache.old", "packed.x", "global.z", "never.existed"},
	}}
	diffValues(&rep, from, to)
	want := []string{"cache.old", "hidden.a", "tracing.enabled", "tracing.opts.deep", "undocumented.flag"}
	got := slices.Clone(rep.OverridesGone)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestValuesFromVariables(t *testing.T) {
	module := `variable "values" {
  default = []
}
variable "app" {
  type = any
}
variable "version_" {
  default = "1.0.0"
}
variable "extra" {
  default = { fallback = 1 }
}
resource "helm_release" "a" {
  repository = "https://a.example"
  chart      = "c"
  version    = var.version_
  values     = concat(var.values, [yamlencode(var.app.settings), yamlencode({ extra = var.extra })])
}
`
	dir := writeTree(t, map[string]string{
		"m/main.tf": module,
		"stage/main.tf": `terraform {
  backend "x" {}
}
module "a" {
  source   = "../m"
  version_ = "1.1.0"
  values   = [file("${path.module}/v.yaml")]
  app      = { settings = { stage_only = 1 } }
}
`,
		"stage/v.yaml": "from_file: 1\n",
		"prod/main.tf": `terraform {
  backend "x" {}
}
module "a" {
  source = "../m"
  app    = { settings = { prod_only = 1 } }
  extra  = { given = 1 }
}
`,
		"root/main.tf": `terraform {
  backend "x" {}
}
variable "v" {}
resource "helm_release" "r" {
  repository = "https://a.example"
  chart      = "c"
  version    = "1.0.0"
  values     = [yamlencode(var.v), var.unset]
}
`,
		"root/env/prod.tfvars": "v = { in_tfvars = 1 }\n",
		"alone/main.tf": `variable "values" {
  default = []
}
resource "helm_release" "alone" {
  repository = "https://a.example"
  chart      = "c"
  version    = "1.0.0"
  values     = var.values
}
`,
		"loop/main.tf": `module "self" {
  source = "./"
  v      = var.v
}
resource "helm_release" "loop" {
  repository = "https://a.example"
  chart      = "c"
  version    = "1.0.0"
  values     = [var.v]
}
`,
	})
	rs, _, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rs {
		got[r.Name+" "+r.Version] = strings.Join(r.ValueKeys, " ") + "|" + strings.Join(r.ValuesUnread, " ")
	}
	want := map[string]string{
		"a 1.1.0":     "extra.fallback from_file stage_only|", // stage's own upgrade
		"a 1.0.0":     "extra.given prod_only|",
		"r 1.0.0":     "in_tfvars|var.unset",
		"alone 1.0.0": "|var.values (set by whoever uses this module)",
		"loop 1.0.0":  "|var.v",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %q, want %q", k, got[k], w)
		}
	}
}

func TestDynamicSet(t *testing.T) {
	release := func(name, block string) string {
		return "resource \"helm_release\" \"" + name + "\" {\n  repository = \"https://a.example\"\n  chart = \"c\"\n  version = \"1.0.0\"\n" + block + "}\n"
	}
	cases := []struct{ name, block, keys, off, unread string }{
		{"literal", `dynamic "set" {
  for_each = { "a.b" = 1, "c" = false }
  content {
    name  = set.key
    value = set.value
  }
}
`, "a.b c", "c", ""},
		{"default", `dynamic "set_sensitive" {
  for_each = var.settings
  content {
    name  = set_sensitive.key
    value = set_sensitive.value
  }
}
`, "d.e f", "", ""},
		{"objects", `dynamic "set" {
  for_each = local.sets
  content {
    name  = set.value.name
    value = set.value.value
  }
}
`, "g h.i", "g", ""},
		{"iterator", `dynamic "set" {
  for_each = { "j.k" = 1 }
  iterator = s
  content {
    name  = s.key
    value = s.value
  }
}
`, "j.k", "", ""},
		{"interpolated", `dynamic "set" {
  for_each = { l = 1, m = 2 }
  content {
    name  = "p.${set.key}.on"
    value = set.value
  }
}
`, "p.l.on p.m.on", "", ""},
		{"merged", `dynamic "set" {
  for_each = merge({ q = 1, r = 2 }, { r = false })
  content {
    name  = set.key
    value = set.value
  }
}
`, "q r", "r", ""},
		{"merged_refs", `dynamic "set" {
  for_each = merge(local.more, var.settings, true ? { t = 1 } : {})
  content {
    name  = set.key
    value = set.value
  }
}
`, "d.e f s t", "", ""},
		{"merged_unknown", `dynamic "set" {
  for_each = merge(local.more, data.x.y)
  content {
    name  = set.key
    value = set.value
  }
}
`, "", "", "dynamic set blocks"},
		{"unknown", `dynamic "set" {
  for_each = data.x.y
  content {
    name  = set.key
    value = set.value
  }
}
`, "", "", "dynamic set blocks"},
	}
	files := map[string]string{
		"vars.tf": "variable \"settings\" {\n  default = { \"d.e\" = 1, f = \"x\" }\n}\n" +
			"locals {\n  more = { s = 1, f = 2 }\n  sets = [{ name = \"g\", value = \"false\" }, { name = \"h.i\", value = 1 }]\n}\n",
		"main.tf": "",
	}
	for _, c := range cases {
		files["main.tf"] += release(c.name, c.block)
	}
	rs, _, err := Scan(writeTree(t, files))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Release{}
	for _, r := range rs {
		got[r.Name] = r
	}
	for _, c := range cases {
		r, ok := got[c.name]
		if !ok {
			t.Errorf("%s: not found", c.name)
			continue
		}
		if k := strings.Join(r.ValueKeys, " "); k != c.keys {
			t.Errorf("%s: keys %q, want %q", c.name, k, c.keys)
		}
		if o := strings.Join(r.Off, " "); o != c.off {
			t.Errorf("%s: off %q, want %q", c.name, o, c.off)
		}
		if u := strings.Join(r.ValuesUnread, "; "); u != c.unread {
			t.Errorf("%s: unread %q, want %q", c.name, u, c.unread)
		}
	}
}
