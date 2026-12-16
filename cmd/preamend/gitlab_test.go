package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/provisosecurity/preamend/internal/upgrade"
)

func TestIsGitLab(t *testing.T) {
	t.Setenv("GITLAB_HOST", "https://code.example.com")
	for remote, want := range map[string]bool{
		"git@gitlab.com:a/b.git":                true,
		"https://user:x@gitlab.example.com/a/b": true,
		"ssh://git@code.example.com:2222/a/b":   true,
		"git@github.com:gitlab/b.git":           false,
		"https://github.com/a/gitlab":           false,
		"/srv/gitlab/b.git":                     false,
	} {
		if isGitLab(remote) != want {
			t.Errorf("%s: want %v", remote, want)
		}
	}
}

func TestOpenMergeRequest(t *testing.T) {
	bin, work, remote := t.TempDir(), t.TempDir(), t.TempDir()
	args := filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte("#!/bin/sh\nprintf '%s|' \"$@\" > "+args+"\necho https://gitlab.example/mr/1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	git(t, remote, "init", "-q", "--bare", "-b", "main")
	git(t, work, "init", "-q", "-b", "main")
	git(t, work, "config", "user.name", "t")
	git(t, work, "config", "user.email", "t@example.com")
	file := filepath.Join(work, "a.tf")
	if err := os.WriteFile(file, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-qm", "a")
	git(t, work, "remote", "add", "origin", "https://gitlab.example/a/b.git")
	git(t, work, "config", "url."+remote+".pushInsteadOf", "https://gitlab.example/a/b.git")
	g, err := openRepo(work, "main", "origin")
	if err != nil || g.cli != "glab" {
		t.Fatalf("%+v %v", g, err)
	}
	g.remote = remote // ls-remote would go to the network
	url, err := g.openPR("k", "Title", []upgrade.Change{{File: file, Apply: func([]byte) ([]byte, error) { return []byte("new\n"), nil }}}, "Body\nmore")
	got, _ := os.ReadFile(args)
	if want := "mr|create|--source-branch|preamend/k|--target-branch|main|--title|Title|--description|Body\nmore|--yes|"; err != nil || url != "https://gitlab.example/mr/1" || string(got) != want {
		t.Errorf("%q %v\n%s", url, err, got)
	}
	if !strings.Contains(git(t, remote, "show", "preamend/k:a.tf"), "new") {
		t.Error("the branch wasn't pushed")
	}
}
