package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/provisosecurity/preamend/internal/versions"
)

// Note is one GitHub release the upgrade takes in.
type Note struct {
	Name string // "chart 4.15.1" or "app 1.14.1"
	URL  string
	Body string
}

type githubRelease struct {
	Tag   string `json:"tag_name"`
	URL   string `json:"html_url"`
	Body  string `json:"body"`
	Draft bool   `json:"draft"`
}

func (c *Client) githubAPI() string {
	if c.github != "" {
		return c.github
	}
	return "https://api.github.com"
}

const (
	maxNoteLinks = 12
	maxBreaking  = 8
	maxTagReads  = 10
	maxNotesSize = 30_000 // for the AI check
)

var githubRepo = regexp.MustCompile(`^https?://github\.com/([\w-]+/\w[\w.-]*)`)

// githubNotes finds the releases in the GitHub repositories the chart names:
// those of the chart, and those of the app inside it.
func (c *Client) githubNotes(ctx context.Context, rep *Report, to ChartVersion) {
	var repos []string
	for _, u := range append([]string{to.Home}, to.Sources...) {
		if m := githubRepo.FindStringSubmatch(u); m != nil {
			if r := strings.TrimSuffix(m[1], ".git"); !slices.Contains(repos, r) {
				repos = append(repos, r)
			}
		}
	}
	for _, repo := range repos[:min(len(repos), 3)] {
		all, err := c.releases(ctx, "/repos/"+repo+"/releases?per_page=100", false)
		notes := matchNotes(*rep, all)
		// A repository with many charts has more releases than one page.
		if len(all) == 100 && !slices.ContainsFunc(notes, func(n Note) bool { return n.Name == "chart "+rep.To }) {
			for i := len(rep.Steps) - 1; i >= max(0, len(rep.Steps)-maxTagReads) && err == nil; i-- {
				tag := rep.Release.Chart + "-" + rep.Steps[i].Version
				var one []githubRelease
				if one, err = c.releases(ctx, "/repos/"+repo+"/releases/tags/"+url.PathEscape(tag), true); len(one) == 0 {
					break // this repository doesn't tag the chart this way
				}
				notes = append(matchNotes(*rep, one), notes...)
			}
		}
		var status *statusError
		if errors.As(err, &status) && (status.code == http.StatusForbidden || status.code == http.StatusTooManyRequests) {
			rep.Skipped = append(rep.Skipped, "release notes on GitHub: its request limit is reached; set GITHUB_TOKEN to raise it")
			return
		}
		rep.Notes = append(rep.Notes, notes...)
	}
}

// releases reads a list of releases, or one. A missing one is no error.
func (c *Client) releases(ctx context.Context, path string, one bool) ([]githubRelease, error) {
	return c.notes.do(path, func() ([]githubRelease, error) {
		b, err := c.get(ctx, c.githubAPI()+path, maxIndexBytes)
		var status *statusError
		if errors.As(err, &status) && status.code == http.StatusNotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out := make([]githubRelease, 1)
		if one {
			err = json.Unmarshal(b, &out[0])
		} else {
			err = json.Unmarshal(b, &out)
		}
		return out, err
	})
}

// matchNotes picks the releases the upgrade takes in, oldest first. A tag
// such as argo-cd-9.1.0 is the chart's, and a bare v3.2.0 the app's.
func matchNotes(rep Report, all []githubRelease) []Note {
	type dated struct {
		v versions.Version
		Note
	}
	bare := func(s string) string { return strings.TrimPrefix(s, "v") }
	var found []dated
	for _, g := range all {
		kind, from, to, tag := "app ", rep.AppFrom, rep.AppTo, g.Tag
		for _, prefix := range []string{rep.Release.Chart + "-", rep.Release.Chart + "/", "helm-chart-", "chart-"} {
			if rest, ok := strings.CutPrefix(g.Tag, prefix); ok {
				kind, from, to, tag = "chart ", rep.From, rep.To, rest
				break
			}
		}
		a, err1 := versions.Parse(bare(from))
		b, err2 := versions.Parse(bare(to))
		v, err3 := versions.Parse(bare(tag))
		if g.Draft || err1 != nil || err2 != nil || err3 != nil || !versions.SameShape(v, b) ||
			versions.Compare(v, a) <= 0 || versions.Compare(v, b) > 0 {
			continue
		}
		found = append(found, dated{v, Note{Name: kind + tag, URL: g.URL, Body: g.Body}})
	}
	slices.SortStableFunc(found, func(x, y dated) int { return versions.Compare(x.v, y.v) })
	var out []Note
	for _, d := range found {
		out = append(out, d.Note)
	}
	return out
}

var (
	breakingWord = regexp.MustCompile(`(?i)\bbreaking\b|backwards?[- ]incompatib|\baction required\b|\bmigration (?:steps?|required)`)
	notBreaking  = regexp.MustCompile(`(?i)\b(?:no|non|without|any)[- ](?:\w+ )?breaking|\bbreaking changes?\W*(?:none|n/a)|\b(?:fix(?:e[sd])?|revert(?:s|ed)?)\b.*\bbreaking|\bguide\b|\baction required for\b`)
	heading      = regexp.MustCompile(`(?i)^(?:#+ |\*\*[^*]+\*\*:?$|[^a-z]*breaking changes?\W*$|[^-*+].*:$)`)
	mdLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	bullet       = regexp.MustCompile(`^(?:[-*+]|\d+\.) +`)
)

// breaking returns the lines of a release note that talk about breaking
// changes: the ones that say so, and the list under a heading that does.
func breaking(body string) []string {
	var out []string
	under := false
	for _, l := range strings.Split(body, "\n") {
		l = strings.TrimSpace(l)
		says := breakingWord.MatchString(l) && !notBreaking.MatchString(l)
		if heading.MatchString(l) {
			under = says
			continue
		}
		if item := bullet.ReplaceAllString(l, ""); item != "" && (says || under && item != l) {
			out = append(out, item)
		}
	}
	return out
}

// quiet keeps other people's text from notifying anyone or linking back to
// their issues once it's in a pull request.
var quiet = strings.NewReplacer("@", "@\u200b", "https://github.com/", "https://redirect.github.com/")

// noteLinks writes what the notes say about breaking changes, and links to
// the notes themselves.
func noteLinks(b *strings.Builder, notes []Note) {
	var lines []string
	seen := map[string]bool{} // a fix often lands in several versions
	for _, n := range slices.Backward(notes) {
		for _, l := range breaking(n.Body) {
			l = mdLink.ReplaceAllString(strings.ReplaceAll(l, "`", "'"), "$1")
			if seen[l] {
				continue
			}
			seen[l] = true
			if r := []rune(l); len(r) > 200 {
				l = string(r[:197]) + "..."
			}
			lines = append(lines, n.Name+": `"+l+"`")
		}
	}
	if more := len(lines) - maxBreaking; more > 0 {
		lines = append(lines[:maxBreaking], fmt.Sprintf("and %d more in the notes below", more))
	}
	list(b, "The release notes mention breaking changes", lines)
	if len(notes) == 0 {
		return
	}
	var links []string
	for _, n := range slices.Backward(notes) {
		links = append(links, "["+n.Name+"]("+n.URL+")")
	}
	if more := len(links) - maxNoteLinks; more > 0 {
		links = append(links[:maxNoteLinks], fmt.Sprintf("and %d older", more))
	}
	fmt.Fprintf(b, "**Release notes on GitHub:** %s\n\n", strings.Join(links, ", "))
}

// noteBodies is the notes' text for the AI check, newest first.
func noteBodies(notes []Note) string {
	var b strings.Builder
	for _, n := range slices.Backward(notes) {
		fmt.Fprintf(&b, "## %s\n%s\n\n", n.Name, n.Body)
		if b.Len() > maxNotesSize {
			return strings.ToValidUTF8(b.String()[:maxNotesSize], "") + "\n(cut off)\n"
		}
	}
	return b.String()
}
