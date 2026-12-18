package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tmp := t.TempDir()
	infra := filepath.Join(tmp, "infra")
	if err := os.Mkdir(infra, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(tmp, "main.tf")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args      []string
		dir, show string
		err       string
	}{
		{args: nil, dir: "."},
		{args: []string{infra}, dir: infra},
		{args: []string{infra, "--show", "probe"}, dir: infra, show: "probe"},
		{args: []string{"--show", "probe", infra}, dir: infra, show: "probe"},
		{args: []string{"--dir", infra, "--show", "probe"}, dir: infra, show: "probe"},
		{args: []string{infra, infra}, err: "one folder at a time"},
		{args: []string{"--dir", infra, infra}, err: "not both"},
		{args: []string{file}, err: "is not a folder"},
		{args: []string{filepath.Join(tmp, "missing")}, err: "is not a folder"},
	} {
		fs := flag.NewFlagSet("preamend", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("dir", ".", "")
		show := fs.String("show", "", "")
		err := parse(fs, c.args, dir)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: got error %v, want %q", c.args, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		if *dir != c.dir || *show != c.show {
			t.Errorf("%q: got dir %q show %q, want %q %q", c.args, *dir, *show, c.dir, c.show)
		}
	}
}
