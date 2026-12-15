package upgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/provisosecurity/preamend/internal/versions"
)

// Report is what the pre-flight found about one chart upgrade, before any
// pull request is opened. The deterministic findings come first; the AI
// assessment, when asked for, reads them and the release notes.
type Report struct {
	Release        Release
	From, To       string
	AppFrom, AppTo string
	Steps          []ChartVersion // every release the upgrade takes in, oldest first

	// From comparing the two charts' default values.yaml.
	Removed []string // keys the new chart no longer has
	Added   []string
	Changed []ValueChange
	// OverridesGone are set names this release overrides that the new chart
	// no longer has: the override silently stops doing anything.
	OverridesGone []string
	// OffGone are the ones the release only turned off. Often that changes
	// nothing, but what they turned off may now always be on.
	OffGone []string

	// Existing marks a change someone else made, such as Renovate's pull
	// request: Markdown then describes it instead of proposing it.
	Existing bool

	// Helm installs the CRDs in a chart's crds folder once and never again,
	// so an upgrade leaves these for a person to apply.
	CRDsNew, CRDsChanged []string

	Notes []Note // from the project's GitHub releases, oldest first

	AI      *Assessment // nil when the AI check didn't run
	Skipped []string    // what couldn't be checked, and why

	// StageCalls is set for a stage-first upgrade: the module calls that
	// get To ahead of the default. Promoted is set for a promotion: the
	// stage-first lines folded into the default; StageAge says how long
	// stage has run To.
	StageCalls []CallRef
	Promoted   []Release
	StageAge   string

	// fromDesc is the current version's description. Many charts repeat
	// one description in every release; that is not news.
	fromDesc string
}

// ValueChange is one default value that changed between the two charts.
type ValueChange struct {
	Key      string
	From, To string
}

// Assessment is the AI's reading of the upgrade.
type Assessment struct {
	Risk            string   `json:"risk"` // low | medium | high
	Summary         string   `json:"summary"`
	BreakingChanges []string `json:"breaking_changes"`
	ChecksBefore    []string `json:"checks_before_merge"`
}

// Assessor asks a model about a report. The real one calls Claude.
type Assessor interface {
	Assess(ctx context.Context, r Report, notes string) (Assessment, error)
}

// Preflight builds the report for upgrading r from its version to to.
// assessor may be nil, which skips the AI check.
func Preflight(ctx context.Context, c *Client, idx Index, r Release, to ChartVersion, assessor Assessor) Report {
	rep := Report{Release: r, From: r.Version, To: to.Version,
		Steps: idx.Between(r.Chart, r.Version, to.Version)}
	from, ok := idx.Find(r.Chart, r.Version)
	if idx.oci != nil {
		// Tags carry only versions; the rest is in each version's metadata.
		describe := func(cv *ChartVersion) {
			if err := idx.oci.describe(ctx, cv); err != nil {
				rep.Skipped = append(rep.Skipped, "chart metadata of "+cv.Version+": "+err.Error())
			}
		}
		describe(&to)
		if ok {
			describe(&from)
		}
		const maxSteps = 30
		for i := range rep.Steps {
			if i == maxSteps {
				rep.Skipped = append(rep.Skipped, fmt.Sprintf("release notes past the first %d releases", maxSteps))
				break
			}
			if rep.Steps[i].Version == to.Version {
				rep.Steps[i] = to
				continue
			}
			describe(&rep.Steps[i])
		}
	}
	rep.AppTo = to.AppVersion
	if ok {
		rep.AppFrom, rep.fromDesc = from.AppVersion, from.Description
	} else {
		rep.Skipped = append(rep.Skipped, "the current version "+r.Version+" is not in the repository's index")
	}

	if ok {
		oldChart, err1 := c.fetchChart(ctx, idx, r.Chart, from)
		newChart, err2 := c.fetchChart(ctx, idx, r.Chart, to)
		switch {
		case err1 != nil:
			rep.Skipped = append(rep.Skipped, "default values of "+r.Version+": "+err1.Error())
		case err2 != nil:
			rep.Skipped = append(rep.Skipped, "default values of "+to.Version+": "+err2.Error())
		default:
			diffValues(&rep, oldChart, newChart)
		}
	}
	c.githubNotes(ctx, &rep, to)
	for _, u := range r.ValuesUnread {
		rep.Skipped = append(rep.Skipped, "your settings from "+u)
	}

	if assessor != nil {
		a, err := assessor.Assess(ctx, rep, ReleaseNotes(rep)+noteBodies(rep.Notes))
		if err != nil {
			rep.Skipped = append(rep.Skipped, "AI check: "+err.Error())
		} else {
			rep.AI = &a
		}
	}
	return rep
}

// diffValues fills the values comparison and the overrides that are gone.
func diffValues(rep *Report, from, to *chart) {
	fa, fb := from.flat, to.flat
	for k, va := range fa {
		vb, ok := fb[k]
		switch {
		case !ok:
			rep.Removed = append(rep.Removed, k)
		case !reflect.DeepEqual(va, vb):
			rep.Changed = append(rep.Changed, ValueChange{Key: k, From: short(va), To: short(vb)})
		}
	}
	for k := range fb {
		if _, ok := fa[k]; !ok {
			rep.Added = append(rep.Added, k)
		}
	}
	slices.Sort(rep.Removed)
	slices.Sort(rep.Added)
	slices.SortFunc(rep.Changed, func(a, b ValueChange) int { return strings.Compare(a.Key, b.Key) })

	settings := append(slices.Clone(rep.Release.SetNames), rep.Release.ValueKeys...)
	touches := func(key string) bool { return slices.Contains(settings, key) }
	had := from.allCRDs(touches)
	for name, spec := range to.allCRDs(touches) {
		if old, ok := had[name]; !ok {
			rep.CRDsNew = append(rep.CRDsNew, name)
		} else if old != spec {
			rep.CRDsChanged = append(rep.CRDsChanged, name)
		}
	}
	slices.Sort(rep.CRDsNew)
	slices.Sort(rep.CRDsChanged)

	// An override is gone when the old chart did something with it and the
	// new one doesn't.
	seen := map[string]bool{}
	for _, name := range settings {
		off := slices.Contains(rep.Release.Off, name)
		name, _, _ = strings.Cut(name, "[") // items of a list have no name
		if name = strings.TrimSuffix(name, "."); name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if from.clearlyWorks(name) && !to.works(name) {
			if off {
				rep.OffGone = append(rep.OffGone, name)
			} else {
				rep.OverridesGone = append(rep.OverridesGone, name)
			}
		}
	}
}

// flatten turns nested maps into dotted keys. Lists stay whole: a list's
// items have no stable names to compare by.
func flatten(prefix string, v any, out map[string]any) {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		if prefix != "" {
			out[prefix] = v
		}
		return
	}
	for k, child := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		flatten(key, child, out)
	}
}

// under reports whether key or something nested under it is in flat.
func under(flat map[string]any, key string) bool {
	if _, ok := flat[key]; ok {
		return true
	}
	for k := range flat {
		if strings.HasPrefix(k, key+".") {
			return true
		}
	}
	return false
}

func short(v any) string {
	s := fmt.Sprint(v)
	if v == nil {
		s = "null"
	}
	if len(s) > 60 {
		s = s[:57] + "..."
	}
	return s
}

// ReleaseNotes is what the charts themselves say about each release the
// upgrade takes in: description, app version and Artifact Hub change notes.
// Releases that say nothing new are left out; empty means none said anything.
func ReleaseNotes(r Report) string {
	var b strings.Builder
	lastDesc := r.fromDesc
	for _, s := range r.Steps {
		var body strings.Builder
		if s.Description != "" && s.Description != lastDesc {
			fmt.Fprintf(&body, "%s\n", s.Description)
			lastDesc = s.Description
		}
		if ch := s.Annotations["artifacthub.io/changes"]; ch != "" {
			fmt.Fprintf(&body, "Changes:\n%s\n", strings.TrimSpace(ch))
		}
		if s.Annotations["artifacthub.io/containsSecurityUpdates"] == "true" {
			body.WriteString("Contains security updates.\n")
		}
		if body.Len() == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s %s", r.Release.Chart, s.Version)
		if s.AppVersion != "" {
			fmt.Fprintf(&b, " (app %s)", s.AppVersion)
		}
		b.WriteString("\n" + body.String() + "\n")
	}
	return b.String()
}

// Where says, one line per stack, which releases this upgrades: "`addr`
// in `stack`". Empty when the address is unknown.
func (rel Release) Where() []string {
	var out []string
	for _, in := range rel.Instances {
		out = append(out, "`"+in.Address+"` in `"+in.Stack+"`")
	}
	return out
}

var appVersion = regexp.MustCompile(`^v?(\d+\.\d+)(\.|-|\+|$)`)

// AppJump warns when the app inside the chart moves further than the chart
// version suggests: a patch release of a chart can bring eight minor
// versions of the app. It returns a few words ("app jumps 2.41 → 2.49"), or
// "" when the app moves no further than the chart, or either version isn't
// a plain number.
func (r Report) AppJump() string {
	a, b := appVersion.FindStringSubmatch(r.AppFrom), appVersion.FindStringSubmatch(r.AppTo)
	if a == nil || b == nil {
		return ""
	}
	app, chart := jumpOf(r.AppFrom, r.AppTo), jumpOf(r.From, r.To)
	if !versions.Larger(app, chart) || app == versions.Patch {
		return ""
	}
	x, _ := versions.Parse(a[1])
	y, _ := versions.Parse(b[1])
	if versions.Compare(x, y) > 0 {
		return "app goes back " + a[1] + " → " + b[1]
	}
	return "app jumps " + a[1] + " → " + b[1]
}

// ZeroX warns when a chart still on 0.x gets a new minor version. Before
// 1.0 a minor version may break things, as a major one does later. It
// returns a few words ("0.9 → 0.20 can break (0.x chart)"), or "".
func (r Report) ZeroX() string {
	a, b := appVersion.FindStringSubmatch(r.From), appVersion.FindStringSubmatch(r.To)
	if a == nil || b == nil || a[1] == b[1] || !strings.HasPrefix(a[1], "0.") {
		return ""
	}
	return a[1] + " → " + b[1] + " can break (0.x chart)"
}

func jumpOf(from, to string) string {
	a, err1 := versions.Parse(from)
	b, err2 := versions.Parse(to)
	if err1 != nil || err2 != nil {
		return ""
	}
	return versions.JumpOf(a, b)
}

// Markdown renders the report as a pull request body.
func (r Report) Markdown() string {
	var b strings.Builder
	if r.Existing {
		r.existingHeader(&b)
	} else {
		r.header(&b)
		b.WriteString("## Pre-flight\n\n")
	}
	if r.ZeroX() != "" {
		fmt.Fprintf(&b, "**This chart is still on 0.x, where a new minor version can break things: %s to %s.** Read its release notes for the versions in between before merging.\n\n", r.From, r.To)
	}
	if r.AppJump() != "" {
		fmt.Fprintf(&b, "**The app moves further than the chart version suggests: %s to %s.** Read the app's own release notes for the versions in between, and check whether it changes its database, before merging. If this release pins its own image tag, the app stays on that tag.\n\n", r.AppFrom, r.AppTo)
	}
	if r.AI != nil {
		fmt.Fprintf(&b, "**Risk: %s.** %s\n\n", r.AI.Risk, r.AI.Summary)
		list(&b, "Breaking changes", r.AI.BreakingChanges)
		list(&b, "Check before merging", r.AI.ChecksBefore)
		b.WriteString("_The AI assessment reads the findings below and the charts' release notes. It can be wrong; the findings below are not guesses._\n\n")
	}
	if len(r.OverridesGone) > 0 {
		b.WriteString("**These overrides would stop working**, because the new chart has no such value:\n\n")
		for _, k := range r.OverridesGone {
			fmt.Fprintf(&b, "- `%s`\n", k)
		}
		b.WriteString("\n")
	}
	if len(r.OffGone) > 0 {
		b.WriteString("**Settings you turned off are gone.** Usually that's fine, but check that the new chart doesn't always do what they turned off:\n\n")
		for _, k := range r.OffGone {
			fmt.Fprintf(&b, "- `%s`\n", k)
		}
		b.WriteString("\n")
	}
	r.crdSection(&b)
	fmt.Fprintf(&b, "Default values: %d removed, %d added, %d changed.\n\n", len(r.Removed), len(r.Added), len(r.Changed))
	if len(r.Removed)+len(r.Changed) > 0 {
		b.WriteString("<details><summary>Removed and changed defaults</summary>\n\n")
		for _, k := range r.Removed {
			fmt.Fprintf(&b, "- removed `%s`\n", k)
		}
		for _, c := range r.Changed {
			fmt.Fprintf(&b, "- `%s`: `%s` → `%s`\n", c.Key, c.From, c.To)
		}
		b.WriteString("\n</details>\n\n")
	}
	notes := ReleaseNotes(r)
	noteLinks(&b, r.Notes)
	if notes != "" {
		b.WriteString("<details><summary>Release notes from the chart repository</summary>\n\n" + quiet.Replace(notes) + "</details>\n\n")
	} else if len(r.Steps) > 0 && len(r.Notes) == 0 {
		fmt.Fprintf(&b, "No release notes found for the %d release(s) this takes in. Read the project's changelog before merging.\n\n", len(r.Steps))
	}
	list(&b, "Not checked", r.Skipped)

	return b.String()
}

// header says what the pull request changes and where that takes effect.
func (r Report) header(b *strings.Builder) {
	rel := r.Release
	file := rel.Rel
	if file == "" {
		file = rel.File
	}
	fmt.Fprintf(b, "Upgrades the **%s** chart from **%s** to **%s**", rel.Chart, r.From, r.To)
	if r.AppFrom != "" && r.AppTo != "" && r.AppFrom != r.AppTo {
		fmt.Fprintf(b, ", app %s to %s", r.AppFrom, r.AppTo)
	}
	switch {
	case len(r.StageCalls) > 0:
		r.stageHeader(b)
	case r.Promoted != nil:
		r.promoteHeader(b, file)
	case rel.Pin != nil:
		fmt.Fprintf(b, ". Only `%s` in `%s` changes; the release is in `%s`.\n\n", rel.Pin, file, rel.ResourceRel)
	case rel.VersionVar == "":
		key := "version"
		if rel.Wrapper {
			key = rel.VersionKey
		}
		fmt.Fprintf(b, ". Only the `%s` line in `%s` changes.\n\n", key, file)
	case rel.PinModule != "":
		fmt.Fprintf(b, ". Only `%s` in `module.%s` (`%s`) changes; the release is in `%s`.\n\n", rel.VersionVar, rel.PinModule, file, rel.ResourceRel)
	default:
		fmt.Fprintf(b, ". Only the default of `var.%s` in `%s` changes; the release is in `%s`.\n\n", rel.VersionVar, file, rel.ResourceRel)
	}
	switch where := rel.Where(); {
	case len(r.StageCalls) > 0 || r.Promoted != nil:
		// The headers above say where.
	case len(where) == 0:
		res := rel.ResourceRel
		if res == "" {
			res = file
		}
		fmt.Fprintf(b, "No local module call loads `%s`, so the full address of `%s` is unknown. Check which stacks use this module before merging.\n\n", filepath.Dir(res)+"/", rel.Address())
	case len(where) == 1:
		fmt.Fprintf(b, "Upgrades %s.\n\n", where[0])
	default:
		fmt.Fprintf(b, "This one line upgrades **%d releases**:\n\n", len(where))
		for _, w := range where {
			fmt.Fprintf(b, "- %s\n", w)
		}
		b.WriteString("\n")
	}

	if len(rel.Shared) > 0 {
		fmt.Fprintf(b, "**The same line also sets the version of %s.** Check that %s exists there too.\n\n", strings.Join(rel.Shared, ", "), r.To)
	}
}

// existingHeader names a change that's already in someone's pull request.
func (r Report) existingHeader(b *strings.Builder) {
	fmt.Fprintf(b, "### %s %s → %s\n\n", r.Release.Chart, r.From, r.To)
	if r.AppFrom != "" && r.AppTo != "" && r.AppFrom != r.AppTo {
		fmt.Fprintf(b, "The app goes from %s to %s.\n\n", r.AppFrom, r.AppTo)
	}
	where := r.Release.Where()
	if len(where) == 0 {
		where = []string{"`" + r.Release.Address() + "` in `" + r.Release.ResourceRel + "`"}
	}
	list(b, "Changes", where)
}

// crdSection lists the CRDs to apply by hand, and how.
func (r Report) crdSection(b *strings.Builder) {
	if len(r.CRDsNew)+len(r.CRDsChanged) == 0 {
		return
	}
	b.WriteString("**CRDs to apply yourself.** Helm installs the CRDs in a chart's `crds/` folder once and never updates them, so this upgrade leaves them as they are:\n\n")
	for _, n := range r.CRDsNew {
		fmt.Fprintf(b, "- new `%s`\n", n)
	}
	for _, n := range r.CRDsChanged {
		fmt.Fprintf(b, "- changed `%s`\n", n)
	}
	chart := r.Release.Chart + " --repo " + r.Release.Repository
	if strings.HasPrefix(r.Release.Repository, "oci://") {
		chart = strings.TrimSuffix(r.Release.Repository, "/") + "/" + r.Release.Chart
	}
	fmt.Fprintf(b, "\nBefore this upgrade runs, in each cluster:\n\n```bash\nhelm show crds %s --version %s | kubectl apply --server-side --force-conflicts -f -\n```\n\nSkip this if something else manages these CRDs.\n\n", chart, r.To)
}

func list(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "**%s:**\n\n", title)
	for _, it := range items {
		fmt.Fprintf(b, "- %s\n", it)
	}
	b.WriteString("\n")
}

// stageHeader explains a stage-first pull request: which stacks go first,
// which wait, and what happens next.
func (r Report) stageHeader(b *strings.Builder) {
	rel := r.Release
	fmt.Fprintf(b, ", **in some stacks first**.\n\n")
	first := map[string]bool{}
	b.WriteString("**Going first** (`" + rel.VersionVar + " = \"" + r.To + "\"` added to the module call, marked `# " + StageMarker + "`):\n\n")
	for _, c := range r.StageCalls {
		for _, st := range c.Stacks {
			first[st] = true
			fmt.Fprintf(b, "- `module.%s` in `%s` (`%s`)\n", c.Module, st, c.Rel)
		}
	}
	b.WriteString("\n**Staying on " + r.From + "** until promotion:\n\n")
	for _, in := range rel.Instances {
		if !first[in.Stack] {
			fmt.Fprintf(b, "- `%s` in `%s`\n", in.Address, in.Stack)
		}
	}
	fmt.Fprintf(b, "\nOnce this has run for the soak time, preamend opens the promote pull request: it raises the default of `var.%s` in `%s` to %s and removes the lines added here. To back out, revert this pull request.\n\n", rel.VersionVar, rel.Rel, r.To)
}

// promoteHeader explains a promotion: stage ran the version, the rest
// catch up.
func (r Report) promoteHeader(b *strings.Builder, file string) {
	rel := r.Release
	b.WriteString(", **promoting what stage runs**")
	if r.StageAge != "" {
		b.WriteString(" (for " + r.StageAge + ")")
	}
	b.WriteString(".\n\n")
	if r.From != r.To {
		fmt.Fprintf(b, "Raises the default of `var.%s` in `%s` to %s, so these catch up:\n\n", rel.VersionVar, file, r.To)
		for _, in := range rel.Instances {
			fmt.Fprintf(b, "- `%s` in `%s`\n", in.Address, in.Stack)
		}
		b.WriteString("\n")
	}
	b.WriteString("Removes the stage-first lines, which the default now matches, so these plans don't change:\n\n")
	for _, p := range r.Promoted {
		for _, in := range p.Instances {
			fmt.Fprintf(b, "- `module.%s` in `%s` (`%s`)\n", p.PinModule, in.Stack, p.Rel)
		}
	}
	b.WriteString("\n")
}
