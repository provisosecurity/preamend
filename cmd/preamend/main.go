// Command preamend finds the Helm charts a Terraform codebase pins, checks
// each repository for a newer version within a jump (patch, minor or
// major), runs a pre-flight check on each upgrade, and with --open-prs
// opens one pull request per upgrade that changes only the version line.
//
//	preamend --dir infra                       # list upgrades and pre-flight findings
//	preamend --dir infra --show argo-cd        # print one chart's pull request body
//	preamend --dir infra --against main        # what the versions changed on this branch break
//	preamend --dir infra --details             # files, addresses and reasons
//	preamend --dir infra --ai                  # add Claude's risk assessment
//	preamend --dir infra --ai --open-prs       # open one pull request per upgrade
//	preamend --dir infra --first stage         # shared modules: stage first, then promote
//
// With --first, a module whose stacks all take a variable's default is
// upgraded in two pull requests: one pins the new version in the matching
// stacks' module calls, and, once those have run it for --soak, one raises
// the default and removes the pins.
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/provisosecurity/preamend/internal/upgrade"
	"github.com/provisosecurity/preamend/internal/versions"
)

// version is set by scripts/release.sh. Otherwise Go's own build info is used.
var version string

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "preamend:", err)
		os.Exit(1)
	}
}

// parse reads flags wherever they are, before or after the folder, and takes
// one folder given without --dir as the folder to scan. Go's flag package stops
// at the first plain argument, so "preamend infra --show x" would otherwise
// scan "." and drop --show without a word.
func parse(fs *flag.FlagSet, args []string, dir *string) error {
	var paths []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		paths = append(paths, args[0])
		args = args[1:]
	}
	if len(paths) == 0 {
		return nil
	}
	if len(paths) > 1 {
		return fmt.Errorf("one folder at a time, got %s", strings.Join(paths, " "))
	}
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "dir" })
	if set {
		return fmt.Errorf("give the folder once: --dir %s or %s, not both", *dir, paths[0])
	}
	if fi, err := os.Stat(paths[0]); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder: give the folder of Terraform files to scan", paths[0])
	}
	*dir = paths[0]
	return nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("preamend", flag.ContinueOnError)
	dir := fs.String("dir", ".", "directory of Terraform files to scan")
	jump := fs.String("jump", versions.Minor, "largest upgrade to look for: patch, minor or major (one major at a time)")
	ai := fs.Bool("ai", false, "ask Claude to assess each upgrade (needs 'ant auth login' or ANTHROPIC_API_KEY)")
	openPRs := fs.Bool("open-prs", false, "open one pull request per upgrade with git and gh, or glab for GitLab; needs a clean worktree")
	base := fs.String("base", "main", "--open-prs: branch the pull requests start from and merge into")
	remote := fs.String("remote", "origin", "--open-prs: remote to push branches to")
	show := fs.String("show", "", "print the pull request body for one chart, by name (or \"all\")")
	details := fs.Bool("details", false, "print files, full addresses and reasons instead of the table")
	against := fs.String("against", "", "check the chart versions changed since this branch or commit, instead of looking for new ones")
	firstFlag := fs.String("first", "", "comma-separated stack path parts (e.g. stage) whose shared-module upgrades go first")
	soak := fs.Duration("soak", 72*time.Hour, "how long the first stacks run a version before preamend promotes it to the rest")
	showVersion := fs.Bool("version", false, "print the version")
	if err := parse(fs, args, dir); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		v := version
		if bi, ok := debug.ReadBuildInfo(); ok && v == "" {
			v = bi.Main.Version
		}
		fmt.Println("preamend", v)
		return nil
	}
	if !versions.ValidJump(*jump) {
		return fmt.Errorf("--jump %q: want patch, minor or major", *jump)
	}
	if *against != "" && (*openPRs || *firstFlag != "" || *details) {
		return errors.New("--against can't be combined with --open-prs, --first or --details")
	}
	root, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	releases, skips, err := upgrade.Scan(root)
	if err != nil {
		return err
	}
	if *details {
		defer printSkips(skips)
	}
	if len(releases) == 0 && *against == "" {
		fmt.Println("No helm_release with a plain chart, repository and version found.")
		if len(skips) > 0 && !*details {
			fmt.Printf("Not checked: %s (--details says why).\n", skipCounts(skips))
		}
		return nil
	}
	var stacks []string
	for _, r := range releases {
		stacks = append(stacks, stacksOf(r)...)
	}
	names := shortNames(stacks)
	if *show != "" && *show != "all" {
		releases = slices.DeleteFunc(releases, func(r upgrade.Release) bool { return r.Chart != *show && r.Name != *show })
		if len(releases) == 0 && *against == "" {
			return fmt.Errorf("--show %s: no chart with that name", *show)
		}
	}
	table := !*details && *show == ""
	var rows []row
	var notes, prs []string // printed under the table
	current, majors := 0, 0
	// say prints a line of --details.
	say := func(format string, a ...any) {
		if *details {
			fmt.Printf(format, a...)
		}
	}
	// note is a line worth reading in either output.
	note := func(chart, format string, a ...any) {
		notes = append(notes, chart+": "+fmt.Sprintf(format, a...))
	}

	ctx := context.Background()
	client := &upgrade.Client{HTTP: &http.Client{Timeout: 60 * time.Second}, GitHubToken: cmp.Or(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN")), Logins: upgrade.LocalLogins()}
	var assessor upgrade.Assessor
	if *ai {
		assessor = upgrade.NewClaudeAssessor()
	}
	if cache, err := os.UserCacheDir(); err == nil {
		client.CacheDir = filepath.Join(cache, "preamend")
		client.CleanCache()
	}
	if *against != "" {
		return checkAgainst(ctx, root, *against, releases, client, assessor, names, *show != "")
	}
	var git *gitRepo
	if *openPRs {
		if git, err = openRepo(root, *base, *remote); err != nil {
			return err
		}
	}

	var first []string
	for _, f := range strings.Split(*firstFlag, ",") {
		if f = strings.TrimSpace(f); f != "" {
			first = append(first, f)
		}
	}
	open := func(key, title string, changes []upgrade.Change, body string) {
		if *show != "" {
			fmt.Printf("%s\n", body)
		}
		if git == nil {
			return
		}
		url, err := git.openPR(key, title, changes, body)
		if err != nil {
			prs = append(prs, fmt.Sprintf("%s: not opened, %v", title, err))
			return
		}
		prs = append(prs, title+": "+url)
	}

	rest, promos, problems := upgrade.Group(releases)
	notes = append(notes, problems...)
	found := 0
	for _, p := range promos {
		label := upgrade.Label(p.Default)
		age, err := stageAge(root, git, p.Stage)
		switch {
		case err != nil:
			say("- %s: stage runs %s; promotion waits, %v\n", label, p.To, err)
			note(p.Default.Chart, "stage runs %s; promotion waits, %v", p.To, err)
			continue
		case age < *soak:
			say("- %s: stage has run %s for %s; promotion waits until %s\n", label, p.To, short(age), short(*soak))
			note(p.Default.Chart, "stage has run %s for %s; promotion waits until %s", p.To, short(age), short(*soak))
			continue
		}
		rep := upgrade.Report{Release: p.Default, From: p.Default.Version, To: p.To}
		if p.To != p.Default.Version {
			idx, err := client.FetchIndex(ctx, p.Default.Repository, p.Default.Chart)
			cv, ok := idx.Find(p.Default.Chart, p.To)
			if err != nil || !ok {
				if err == nil {
					err = fmt.Errorf("%s is not in the chart repository", p.To)
				}
				say("- %s: skipped, %v\n", label, err)
				note(p.Default.Chart, "couldn't check, %v", err)
				continue
			}
			rep = upgrade.Preflight(ctx, client, idx, p.Default, cv, assessor)
		}
		found++
		rep.Promoted, rep.StageAge = p.Stage, short(age)
		rows = append(rows, row{chart: p.Default.Chart, from: p.Default.Version, to: p.To, then: stacksOf(p.Default), check: "ready to promote, " + check(rep)})
		say("- %s: promote %s %s → %s, which stage has run for %s\n", label, p.Default.Chart, p.Default.Version, p.To, short(age))
		open("promote-"+p.Default.Key()+"-"+p.To, fmt.Sprintf("Promote the %s chart %s to every stack", p.Default.Chart, p.To), p.Changes(), rep.Markdown())
	}

	checks := checkAll(ctx, client, rest, *jump, assessor)
	for i, r := range rest {
		label := upgrade.Label(r)
		idx, err, to, ok, rep := checks[i].idx, checks[i].err, checks[i].to, checks[i].ok, checks[i].rep
		if err != nil {
			say("- %s: skipped, %v\n", label, err)
			note(r.Chart, "couldn't check, %v", err)
			continue
		}
		if !ok {
			current++
			major := ""
			if m, ok := idx.Newest(r.Chart, r.Version, versions.Major); ok {
				majors++
				major = ", and " + m.Version + " is a larger jump"
			}
			say("- %s: %s %s is the newest %s-level version%s\n", label, r.Chart, r.Version, *jump, major)
			continue
		}
		found++
		var stage, others []upgrade.CallRef
		if len(first) > 0 && r.VersionVar != "" && r.PinModule == "" {
			stage, others = upgrade.SplitStage(r, first)
		}
		if len(stage) > 0 && len(others) > 0 {
			rep.StageCalls = stage
			var stacks []string
			var changes []upgrade.Change
			for _, c := range stage {
				stacks = append(stacks, c.Stacks...)
				changes = append(changes, upgrade.StageChange(c, r.VersionVar, to.Version))
			}
			var later []string
			for _, c := range others {
				later = append(later, c.Stacks...)
			}
			rows = append(rows, row{chart: r.Chart, from: r.Version, to: to.Version, first: stacks, then: later, check: check(rep)})
			say("- %s: %s %s → %s, first in %s%s\n", label, r.Chart, r.Version, to.Version, strings.Join(stacks, ", "), summary(rep))
			open("stage-"+r.Key()+"-"+to.Version, fmt.Sprintf("Upgrade the %s chart to %s in %s first", r.Chart, to.Version, strings.Join(stacks, ", ")), changes, rep.Markdown())
			continue
		}
		rows = append(rows, row{chart: r.Chart, from: r.Version, to: to.Version, then: stacksOf(r), check: check(rep)})
		say("- %s: %s %s → %s%s\n", label, r.Chart, r.Version, to.Version, summary(rep))
		title := fmt.Sprintf("Upgrade the %s chart to %s", r.Chart, to.Version)
		if p := r.Place(); p != "" {
			title += " in " + p
		}
		open("upgrade-"+r.Key()+"-"+to.Version, title, []upgrade.Change{upgrade.VersionChange(r, to.Version)}, rep.Markdown())
	}
	if table && len(rows) > 0 {
		printTable(os.Stdout, rows, names)
	}
	if found == 0 {
		fmt.Println("Nothing to upgrade.")
	}
	if !*details {
		printList("Notes", notes)
	}
	printList("Pull requests", prs)
	if table {
		fmt.Printf("\nUp to date: %d", current)
		if majors > 0 {
			fmt.Printf(", but %d of them have a larger upgrade (--jump major)", majors)
		}
		fmt.Println()
		if len(skips) > 0 {
			fmt.Printf("Not checked: %s (--details says why)\n", skipCounts(skips))
		}
		if len(rows) > 0 {
			fmt.Printf("Read one: --show %s\n", rows[0].chart)
		}
	}
	return nil
}

// checked is what the chart repository says about one release.
type checked struct {
	idx upgrade.Index
	err error // from fetching the index
	to  upgrade.ChartVersion
	ok  bool // there is an upgrade
	rep upgrade.Report
}

// checkAll looks up every release, several at a time, and returns the
// results in the same order.
func checkAll(ctx context.Context, client *upgrade.Client, rs []upgrade.Release, jump string, assessor upgrade.Assessor) []checked {
	out := make([]checked, len(rs))
	slots := make(chan struct{}, 12)
	var wg sync.WaitGroup
	for i, r := range rs {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			c := &out[i]
			if c.idx, c.err = client.FetchIndex(ctx, r.Repository, r.Chart); c.err != nil {
				return
			}
			if c.to, c.ok = c.idx.Newest(r.Chart, r.Version, jump); c.ok {
				c.rep = upgrade.Preflight(ctx, client, c.idx, r, c.to, assessor)
			}
		}()
	}
	wg.Wait()
	return out
}

func printList(title string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Printf("\n%s:\n", title)
	for _, l := range lines {
		fmt.Printf("  %s\n", l)
	}
}

// skipCounts says in one line what wasn't checked: "3 with no version set, 10
// local charts".
func skipCounts(skips []upgrade.Skip) string {
	var parts []string
	for _, k := range []struct{ kind, words string }{
		{upgrade.NoVersion, "with no version set"}, {upgrade.LocalChart, "local charts"}, {upgrade.Unreadable, "it can't read"},
	} {
		n := 0
		for _, s := range skips {
			if s.Kind == k.kind {
				n++
			}
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, k.words))
		}
	}
	return strings.Join(parts, ", ")
}

// printSkips lists the releases preamend couldn't read, so none goes
// unnoticed: a version from a variable is the usual reason.
func printSkips(skips []upgrade.Skip) {
	if len(skips) == 0 {
		return
	}
	fmt.Printf("\nNot checked: %s:\n", skipCounts(skips))
	for _, k := range skips {
		at := fmt.Sprintf("%s:%d", k.Rel, k.Line)
		switch {
		case k.Module:
			at = "module." + k.Name + " (" + at + ")"
		case k.Name != "":
			at = "helm_release." + k.Name + " (" + at + ")"
		}
		fmt.Printf("- %s: %s\n", at, k.Reason)
	}
}

func summary(r upgrade.Report) string {
	var parts []string
	if r.AI != nil {
		parts = append(parts, r.AI.Risk+" risk")
	}
	if z := r.ZeroX(); z != "" {
		parts = append(parts, z)
	}
	if j := r.AppJump(); j != "" {
		parts = append(parts, j)
	}
	if n := len(r.OverridesGone); n > 0 {
		parts = append(parts, fmt.Sprintf("%d override(s) would stop working: %s", n, strings.Join(r.OverridesGone, ", ")))
	}
	if n := len(r.OffGone); n > 0 {
		parts = append(parts, fmt.Sprintf("%d setting(s) you turned off are gone: %s", n, strings.Join(r.OffGone, ", ")))
	}
	if n := len(r.CRDsNew) + len(r.CRDsChanged); n > 0 {
		parts = append(parts, fmt.Sprintf("%d CRD(s) to apply yourself", n))
	}
	if len(r.Removed)+len(r.Changed) == 0 {
		parts = append(parts, "no default values removed or changed")
	} else {
		parts = append(parts, fmt.Sprintf("%d default(s) removed, %d changed", len(r.Removed), len(r.Changed)))
	}
	if len(r.Skipped) > 0 {
		parts = append(parts, fmt.Sprintf("%d check(s) skipped", len(r.Skipped)))
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

type gitRepo struct {
	root, base, remote, home string // home: the branch to return to
	cli                      string // gh, or glab for GitLab
}

func openRepo(dir, base, remote string) (*gitRepo, error) {
	top, err := cmdOut(dir, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("--open-prs needs a git repository: %w", err)
	}
	g := &gitRepo{root: top, base: base, remote: remote}
	if st, err := cmdOut(top, "git", "status", "--porcelain"); err != nil {
		return nil, err
	} else if st != "" {
		return nil, errors.New("--open-prs needs a clean worktree: commit or set aside your changes first")
	}
	if g.home, err = cmdOut(top, "git", "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return nil, err
	}
	addr, err := cmdOut(top, "git", "remote", "get-url", remote)
	if err != nil {
		return nil, err
	}
	g.cli = "gh"
	if isGitLab(addr) {
		g.cli = "glab"
	}
	if _, err := exec.LookPath(g.cli); err != nil {
		return nil, fmt.Errorf("--open-prs needs the %s CLI", g.cli)
	}
	return g, nil
}

// isGitLab reports whether a git remote is on gitlab.com, a host with gitlab
// in its name, or the one in GITLAB_HOST, which glab also reads.
func isGitLab(remote string) bool {
	_, rest, ok := strings.Cut(remote, "://")
	if !ok {
		rest = remote // git@host:path
	}
	host, _, _ := strings.Cut(rest, "/")
	host = host[strings.LastIndex(host, "@")+1:]
	host, _, _ = strings.Cut(host, ":")
	own := strings.TrimPrefix(os.Getenv("GITLAB_HOST"), "https://")
	own, _, _ = strings.Cut(strings.TrimSuffix(own, "/"), ":")
	return host != "" && (strings.Contains(host, "gitlab") || host == own)
}

var unsafeBranch = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// openPR puts the one-line change on its own branch from base, pushes it and
// opens the pull request. It always returns to the starting branch.
func (g *gitRepo) openPR(key, title string, changes []upgrade.Change, body string) (url string, err error) {
	branch := "preamend/" + unsafeBranch.ReplaceAllString(key, "-")
	if _, err := cmdOut(g.root, "git", "ls-remote", "--exit-code", "--heads", g.remote, branch); err == nil {
		return "", fmt.Errorf("branch %s already exists on %s", branch, g.remote)
	}
	if _, err := cmdOut(g.root, "git", "switch", "-c", branch, g.base); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			// Leave nothing half-edited behind on the new branch.
			_, _ = cmdOut(g.root, "git", "checkout", "--", ".")
		}
		if _, e := cmdOut(g.root, "git", "switch", g.home); e != nil && err == nil {
			err = e
		}
	}()
	// Each change reads its file on the base branch: the scan may have run
	// on another branch.
	for _, c := range changes {
		if err := c.Run(); err != nil {
			return "", err
		}
		if _, err := cmdOut(g.root, "git", "add", c.File); err != nil {
			return "", err
		}
	}
	steps := [][]string{
		{"git", "commit", "-m", title},
		{"git", "push", "-u", g.remote, branch},
	}
	for _, s := range steps {
		if _, err := cmdOut(g.root, s[0], s[1:]...); err != nil {
			return "", err
		}
	}
	if g.cli == "glab" {
		return cmdOut(g.root, "glab", "mr", "create", "--source-branch", branch, "--target-branch", g.base, "--title", title, "--description", body, "--yes")
	}
	return cmdOutStdin(g.root, body, "gh", "pr", "create", "--base", g.base, "--head", branch, "--title", title, "--body-file", "-")
}

func cmdOut(dir, name string, args ...string) (string, error) {
	return cmdOutStdin(dir, "", name, args...)
}

func cmdOutStdin(dir, stdin, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s %s: %s", name, args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// stageAge is how long the stage-first lines have been on the base branch
// (HEAD when not opening pull requests): the youngest line's commit time,
// from git blame.
func stageAge(root string, git *gitRepo, stage []upgrade.Release) (time.Duration, error) {
	ref := "HEAD"
	if git != nil {
		ref = git.base
	}
	var youngest time.Duration = -1
	for _, r := range stage {
		src, err := os.ReadFile(r.File)
		if err != nil {
			return 0, err
		}
		line := 1 + bytes.Count(src[:r.VersionAt[0]], []byte("\n"))
		out, err := cmdOut(filepath.Dir(r.File), "git", "blame", "--porcelain", "-L", fmt.Sprintf("%d,%d", line, line), ref, "--", filepath.Base(r.File))
		if err != nil {
			return 0, fmt.Errorf("can't tell how long stage has run it (%s:%d isn't committed on %s)", r.Rel, line, ref)
		}
		var at int64
		for _, l := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(l, "committer-time "); ok {
				_, _ = fmt.Sscan(v, &at)
			}
		}
		if at == 0 {
			return 0, fmt.Errorf("can't read the commit time of %s:%d", r.Rel, line)
		}
		age := time.Since(time.Unix(at, 0))
		if youngest < 0 || age < youngest {
			youngest = age
		}
	}
	return youngest, nil
}

// short prints a duration in days and hours.
func short(d time.Duration) string {
	h := int(d.Round(time.Hour) / time.Hour)
	switch {
	case h >= 48:
		return fmt.Sprintf("%dd%dh", h/24, h%24)
	default:
		return fmt.Sprintf("%dh", h)
	}
}
