package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/provisosecurity/preamend/internal/upgrade"
)

// maxComment is under GitHub's limit for a comment, 65,536 characters.
const maxComment = 60_000

// checkAgainst reports on the chart versions that changed since ref: as a
// table, or as one Markdown comment, which is empty if none did.
func checkAgainst(ctx context.Context, root, ref string, now []upgrade.Release, client *upgrade.Client, assessor upgrade.Assessor, names map[string]string, comment bool) error {
	before, err := scanAt(root, ref)
	if err != nil {
		return err
	}
	var rows []row
	var notes, bodies []string
	for _, m := range upgrade.Moves(before, now) {
		r := m.Release
		rep, err := upgrade.Report{}, error(nil)
		if m.Note != "" {
			err = errors.New(m.Note)
		} else {
			rep, err = client.Check(ctx, m, assessor)
		}
		found := "couldn't check"
		if err != nil {
			notes = append(notes, r.Chart+" "+r.Version+": "+err.Error())
		} else {
			found = check(rep)
			bodies = append(bodies, rep.Markdown())
		}
		rows = append(rows, row{chart: r.Chart, from: m.From, to: r.Version, then: stacksOf(r), check: found})
	}
	if !comment {
		if len(rows) == 0 {
			fmt.Printf("No chart version changed since %s.\n", ref)
			return nil
		}
		printTable(os.Stdout, rows, names)
		printList("Notes", notes)
		return nil
	}
	if len(rows) > 0 {
		fmt.Print(commentOf(rows, notes, bodies))
	}
	return nil
}

// commentOf puts the reports in one comment, leaving out what doesn't fit.
func commentOf(rows []row, notes, bodies []string) string {
	var b strings.Builder
	b.WriteString("## What these chart changes do\n\n| Chart | Change | Check |\n| --- | --- | --- |\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s → %s | %s |\n", r.chart, r.from, r.to, r.check)
	}
	b.WriteString("\n")
	for _, n := range notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	b.WriteString("\n")
	left := 0
	for _, body := range bodies {
		if b.Len()+len(body) > maxComment {
			left++
			continue
		}
		b.WriteString(body)
	}
	if left > 0 {
		fmt.Fprintf(&b, "%d report(s) are too long to show here. Run preamend on your machine to read them.\n\n", left)
	}
	b.WriteString("<sub>Checked by [preamend](https://github.com/provisosecurity/preamend).</sub>\n")
	return b.String()
}

// scanAt scans root as it was where the current branch left ref.
func scanAt(root, ref string) ([]upgrade.Release, error) {
	commit, err := cmdOut(root, "git", "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("--against %s: no such commit here (in CI, check out with fetch-depth: 2)", ref)
	}
	if b, err := cmdOut(root, "git", "merge-base", commit, "HEAD"); err == nil {
		commit = b
	}
	tmp, err := os.MkdirTemp("", "preamend-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := checkout(root, commit, tmp); err != nil {
		return nil, fmt.Errorf("reading %s: %w", ref, err)
	}
	rs, _, err := upgrade.Scan(tmp)
	return rs, err
}

// checkout writes the Terraform files of commit under root into dir. It reads
// them from git directly, which leaves the working tree alone and runs none
// of the repository's filters.
func checkout(root, commit, dir string) error {
	list, err := cmdOut(root, "git", "ls-tree", "-r", "-z", commit)
	if err != nil {
		return err
	}
	var ids strings.Builder
	var files []string
	for _, l := range strings.Split(list, "\x00") {
		meta, name, _ := strings.Cut(l, "\t") // "100644 blob <id>"
		f := strings.Fields(meta)
		if len(f) != 3 || !strings.HasPrefix(f[0], "100") || !filepath.IsLocal(name) ||
			!strings.HasSuffix(name, ".tf") && !strings.HasSuffix(name, ".tfvars") {
			continue
		}
		ids.WriteString(f[2] + "\n")
		files = append(files, filepath.Join(dir, name))
	}
	c := exec.Command("git", "cat-file", "--batch")
	c.Dir, c.Stdin = root, strings.NewReader(ids.String())
	out, err := c.Output()
	if err != nil {
		return err
	}
	r := bufio.NewReader(bytes.NewReader(out))
	for _, file := range files {
		head, err := r.ReadString('\n') // "<id> blob <size>"
		if err != nil {
			return err
		}
		f := strings.Fields(head)
		size, err := strconv.Atoi(f[len(f)-1])
		if err != nil {
			return fmt.Errorf("git cat-file said %q", head)
		}
		b := make([]byte, size+1) // and a newline
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, b[:size], 0o644); err != nil {
			return err
		}
	}
	return nil
}
