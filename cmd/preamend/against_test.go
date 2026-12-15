package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests must not touch the cache of whoever runs them.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "preamend-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CACHE_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func TestAgainst(t *testing.T) {
	srv := repoServer(t)
	repo := t.TempDir()
	work := filepath.Join(repo, "infra") // scan a folder inside the repository
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	module := `variable "v" {
  default = "3.4.0"
}
resource "helm_release" "desk" {
  repository = "` + srv.URL + `"
  chart      = "helpdesk"
  version    = var.v
  set {
    name  = "config.env"
    value = "x"
  }
}
`
	stack := func(v string) string {
		return "terraform {\n  backend \"x\" {}\n}\nmodule \"desk\" {\n  source = \"../m\"\n" + v + "}\n"
	}
	write("m/main.tf", module)
	write("stage/main.tf", stack(""))
	write("prod/main.tf", stack(""))
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "config", "user.email", "test@example.com")
	git(t, repo, "config", "user.name", "Test")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "one")

	against := func(args ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(append([]string{"--dir", work, "--against", "main"}, args...)) })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git(t, repo, "switch", "-qc", "bump")
	if out := against("--show", "all"); out != "" {
		t.Errorf("nothing changed, but got:\n%s", out)
	}
	// One stack moves, by passing a version. The other keeps the default.
	write("stage/main.tf", stack("  v = \"3.5.1\"\n"))
	git(t, repo, "commit", "-qam", "bump")
	out := against("--show", "all")
	for _, want := range []string{"| helpdesk | 3.4.0 → 3.5.1 | ", "1 of your settings stops working", "- `config.env`", "`module.desk.helm_release.desk` in `stage`"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "`prod`") || strings.Contains(out, "Pre-flight") {
		t.Errorf("says too much:\n%s", out)
	}
	// main moving on afterwards isn't this branch's change.
	git(t, repo, "switch", "-q", "main")
	write("prod/main.tf", stack("  v = \"3.5.1\"\n"))
	git(t, repo, "commit", "-qam", "main moves")
	git(t, repo, "switch", "-q", "bump")
	if out := against(); !strings.Contains(out, "stage") || strings.Contains(out, "prod") {
		t.Errorf("table:\n%s", out)
	}
	// A version nobody published.
	write("stage/main.tf", stack("  v = \"3.9.9\"\n"))
	if out := against("--show", "all"); !strings.Contains(out, "version 3.9.9 isn't in the chart repository") {
		t.Errorf("missing version:\n%s", out)
	}
	if err := run([]string{"--dir", work, "--against", "nope"}); err == nil {
		t.Error("an unknown branch was accepted")
	}
}

func TestCommentFits(t *testing.T) {
	long := strings.Repeat("x", maxComment/2)
	out := commentOf([]row{{chart: "a"}}, nil, []string{long, long, "short"})
	if len(out) > 65_000 || !strings.Contains(out, "1 report(s) are too long") || !strings.Contains(out, "short") {
		t.Errorf("%d bytes: %s", len(out), out[len(out)-300:])
	}
}
