package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func tgz(t *testing.T, values string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "helpdesk/values.yaml", Mode: 0o644, Size: int64(len(values))})
	_, _ = tw.Write([]byte(values))
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

func repoServer(t *testing.T) *httptest.Server {
	files := map[string][]byte{
		"/index.yaml": []byte(`entries:
  helpdesk:
    - {version: 3.5.1, appVersion: v6.4.2, urls: [helpdesk-3.5.1.tgz]}
    - {version: 3.4.0, appVersion: v6.1.0, urls: [helpdesk-3.4.0.tgz]}
`),
		"/helpdesk-3.4.0.tgz": tgz(t, "config:\n  env: production\n"),
		"/helpdesk-3.5.1.tgz": tgz(t, "config:\n  environment: production\n"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// captureStdout runs f and returns what it printed.
func captureStdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := f()
	w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	return string(b), err
}

func TestOpenPRs(t *testing.T) {
	srv := repoServer(t)
	tmp := t.TempDir()
	remote, work, bin := filepath.Join(tmp, "remote.git"), filepath.Join(tmp, "work"), filepath.Join(tmp, "bin")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	git(t, tmp, "init", "-q", "-b", "main", work)
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	tf := `resource "helm_release" "helpdesk" {
  repository = "` + srv.URL + `"
  chart      = "helpdesk"
  version    = "3.4.0"
  set {
    name  = "config.env"
    value = "staging"
  }
}
`
	if err := os.MkdirAll(filepath.Join(work, "infra"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "infra", "tools.tf"), []byte(tf), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	git(t, work, "remote", "add", "origin", remote)
	git(t, work, "push", "-q", "-u", "origin", "main")
	git(t, work, "switch", "-q", "-c", "feature")

	// A stand-in gh that records what it was asked and answers with a URL.
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ghLog := filepath.Join(tmp, "gh.log")
	script := "#!/bin/sh\necho \"$@\" > " + ghLog + "\ncat >> " + ghLog + "\necho https://github.example/pr/1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := captureStdout(t, func() error { return run([]string{"--dir", filepath.Join(work, "infra"), "--open-prs", "--details"}) })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "helpdesk 3.4.0 → 3.5.1") || !strings.Contains(out, "1 override(s) would stop working: config.env") || !strings.Contains(out, "https://github.example/pr/1") {
		t.Fatalf("output:\n%s", out)
	}

	// Back on the starting branch, untouched.
	if b := git(t, work, "rev-parse", "--abbrev-ref", "HEAD"); b != "feature" {
		t.Errorf("left on branch %s", b)
	}
	if got, _ := os.ReadFile(filepath.Join(work, "infra", "tools.tf")); string(got) != tf {
		t.Error("the starting branch's file changed")
	}
	// The pushed branch changes exactly the version line, from main.
	diff := git(t, remote, "diff", "main", "preamend/upgrade-helpdesk-3.5.1", "--unified=0")
	if !strings.Contains(diff, `-  version    = "3.4.0"`) || !strings.Contains(diff, `+  version    = "3.5.1"`) || strings.Count(diff, "\n+") != 2 {
		t.Errorf("diff:\n%s", diff)
	}
	logged, _ := os.ReadFile(ghLog)
	if !strings.Contains(string(logged), "pr create --base main --head preamend/upgrade-helpdesk-3.5.1") || !strings.Contains(string(logged), "These overrides would stop working") {
		t.Errorf("gh was called with:\n%s", logged)
	}

	// A second run finds the branch already pushed and opens nothing.
	out, _ = captureStdout(t, func() error { return run([]string{"--dir", filepath.Join(work, "infra"), "--open-prs", "--details"}) })
	if !strings.Contains(out, "already exists on origin") {
		t.Errorf("second run:\n%s", out)
	}
}

func TestDirtyWorktreeRefused(t *testing.T) {
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "x.tf"), []byte(`resource "helm_release" "a" {
  repository = "https://charts.example"
  chart = "a"
  version = "1.0.0"
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"--dir", work, "--open-prs", "--details"})
	if err == nil || !strings.Contains(err.Error(), "clean worktree") {
		t.Fatalf("err = %v", err)
	}
}

// A module whose version each stack sets gets one pull request per stack,
// each changing only that stack's module argument: stage can go first.
func TestOpenPRsPerStack(t *testing.T) {
	srv := repoServer(t)
	tmp := t.TempDir()
	remote, work, bin := filepath.Join(tmp, "remote.git"), filepath.Join(tmp, "work"), filepath.Join(tmp, "bin")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	git(t, tmp, "init", "-q", "-b", "main", work)
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	files := map[string]string{
		"infra/modules/helpdesk/main.tf": `resource "helm_release" "helpdesk" {
  repository = "` + srv.URL + `"
  chart      = "helpdesk"
  version    = var.chart_version
}
variable "chart_version" {
  type = string
}
`,
	}
	for _, env := range []string{"stage", "prod"} {
		files["infra/envs/"+env+"/main.tf"] = "terraform {\n  backend \"gcs\" {}\n}\nmodule \"helpdesk\" {\n  source        = \"../../modules/helpdesk\"\n  chart_version = \"3.4.0\"\n}\n"
	}
	for rel, body := range files {
		p := filepath.Join(work, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	git(t, work, "remote", "add", "origin", remote)
	git(t, work, "push", "-q", "-u", "origin", "main")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ncat >/dev/null\necho https://github.example/pr/1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := captureStdout(t, func() error { return run([]string{"--dir", filepath.Join(work, "infra"), "--open-prs", "--details"}) })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if strings.Count(out, "helpdesk 3.4.0 → 3.5.1") != 2 || strings.Contains(out, "Not checked") {
		t.Fatalf("output:\n%s", out)
	}
	for _, env := range []string{"stage", "prod"} {
		diff := git(t, remote, "diff", "main", "preamend/upgrade-helpdesk-envs-"+env+"-3.5.1", "--stat")
		if !strings.Contains(diff, "infra/envs/"+env+"/main.tf") || !strings.Contains(diff, "1 file changed") {
			t.Errorf("%s branch diff:\n%s", env, diff)
		}
	}
}

// The stage-first cycle: one pull request pins the new version in stage,
// the promotion waits for the soak time, then one pull request raises the
// default and removes the pin.
func TestStageFirstCycle(t *testing.T) {
	srv := repoServer(t)
	tmp := t.TempDir()
	remote, work, bin := filepath.Join(tmp, "remote.git"), filepath.Join(tmp, "work"), filepath.Join(tmp, "bin")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	git(t, tmp, "init", "-q", "-b", "main", work)
	git(t, work, "config", "user.email", "test@example.com")
	git(t, work, "config", "user.name", "Test")
	call := "terraform {\n  backend \"gcs\" {}\n}\n\nmodule \"helpdesk\" {\n  source = \"../../modules/helpdesk\"\n}\n"
	files := map[string]string{
		"infra/modules/helpdesk/main.tf":      "resource \"helm_release\" \"helpdesk\" {\n  repository = \"" + srv.URL + "\"\n  chart      = \"helpdesk\"\n  version    = var.chart_version\n}\n",
		"infra/modules/helpdesk/variables.tf": "variable \"chart_version\" {\n  type    = string\n  default = \"3.4.0\"\n}\n",
		"infra/envs/stage/main.tf":            call,
		"infra/envs/prod/main.tf":             call,
	}
	for rel, body := range files {
		p := filepath.Join(work, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	git(t, work, "remote", "add", "origin", remote)
	git(t, work, "push", "-q", "-u", "origin", "main")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ncat >/dev/null\necho https://github.example/pr/1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	infra := filepath.Join(work, "infra")
	preamend := func(extra ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error {
			return run(append([]string{"--dir", infra, "--open-prs", "--details", "--first", "stage"}, extra...))
		})
		if err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		return out
	}

	// 1. Stage first: only envs/stage changes.
	out := preamend()
	if !strings.Contains(out, "helpdesk 3.4.0 → 3.5.1, first in envs/stage") || strings.Count(out, "→") != 1 {
		t.Fatalf("stage run:\n%s", out)
	}
	stageBranch := "preamend/stage-helpdesk-modules-helpdesk-3.5.1"
	if d := git(t, remote, "diff", "main", stageBranch, "--stat"); !strings.Contains(d, "infra/envs/stage/main.tf") || !strings.Contains(d, "1 file changed") {
		t.Fatalf("stage diff:\n%s", d)
	}
	staged := git(t, remote, "show", stageBranch+":infra/envs/stage/main.tf")
	if !strings.Contains(staged, `chart_version = "3.5.1" # preamend: stage-first`) {
		t.Fatalf("stage file:\n%s", staged)
	}

	// 2. Merged; stage has run it for less than the soak time.
	git(t, work, "fetch", "-q", "origin")
	git(t, work, "merge", "-q", "--ff-only", "origin/"+stageBranch)
	git(t, work, "push", "-q", "origin", "main")
	out = preamend()
	if !strings.Contains(out, "stage has run 3.5.1 for 0h; promotion waits until 3d0h") || strings.Contains(out, "first in") {
		t.Fatalf("waiting run:\n%s", out)
	}

	// 3. Promote: the default goes up and the stage line goes away.
	out = preamend("--soak", "0s")
	if !strings.Contains(out, "promote helpdesk 3.4.0 → 3.5.1") {
		t.Fatalf("promote run:\n%s", out)
	}
	promote := "preamend/promote-helpdesk-modules-helpdesk-3.5.1"
	d := git(t, remote, "diff", "main", promote, "--unified=0")
	if !strings.Contains(d, `+  default = "3.5.1"`) || !strings.Contains(d, `-  chart_version = "3.5.1" # preamend: stage-first`) || strings.Count(d, "diff --git") != 2 {
		t.Fatalf("promote diff:\n%s", d)
	}
	if got := git(t, remote, "show", promote+":infra/envs/stage/main.tf"); got+"\n" != call && got != call {
		t.Errorf("stage file after promotion:\n%q\nwant\n%q", got, call)
	}
}
