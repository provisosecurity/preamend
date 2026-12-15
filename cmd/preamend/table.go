package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/provisosecurity/preamend/internal/upgrade"
)

// row is one line of the default output. Rows that differ only in their
// stacks are printed as one.
type row struct {
	chart, from, to string
	first, then     []string // stacks; first is empty unless it's stage-first
	check           string
}

// printTable prints one short line per upgrade.
func printTable(w io.Writer, rows []row, names map[string]string) {
	var merged []row
	staged := false
	for _, r := range rows {
		staged = staged || len(r.first) > 0
		i := slices.IndexFunc(merged, func(m row) bool {
			return m.chart == r.chart && m.from == r.from && m.to == r.to && m.check == r.check && (len(m.first) > 0) == (len(r.first) > 0) && (len(m.then) > 0) == (len(r.then) > 0)
		})
		if i < 0 {
			r.first, r.then = slices.Clone(r.first), slices.Clone(r.then)
			merged = append(merged, r)
			continue
		}
		merged[i].first = append(merged[i].first, r.first...)
		merged[i].then = append(merged[i].then, r.then...)
	}
	slices.SortStableFunc(merged, func(a, b row) int { return strings.Compare(a.chart, b.chart) })

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	if staged {
		fmt.Fprintln(tw, "CHART\tNOW\tNEW\tFIRST\tTHEN\tCHECK")
	} else {
		fmt.Fprintln(tw, "CHART\tNOW\tNEW\tWHERE\tCHECK")
	}
	for _, r := range merged {
		fmt.Fprintf(tw, "%s\t%s\t%s\t", r.chart, r.from, r.to)
		if staged {
			first := "-"
			if len(r.first) > 0 {
				first = where(r.first, names)
			}
			fmt.Fprintf(tw, "%s\t", first)
		}
		fmt.Fprintf(tw, "%s\t%s\n", where(r.then, names), r.check)
	}
	_ = tw.Flush()
}

// where names up to two stacks and counts more.
func where(stacks []string, names map[string]string) string {
	var out []string
	for _, s := range stacks {
		n := names[s]
		if n == "" {
			n = s
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	switch {
	case len(out) == 0:
		return "unknown"
	case len(out) > 2:
		return fmt.Sprintf("%d stacks", len(out))
	}
	return strings.Join(out, ", ")
}

// check is the most serious finding of a report, in a few words.
func check(r upgrade.Report) string {
	var s string
	switch {
	case len(r.OverridesGone) > 0:
		s = fmt.Sprintf("%d of your settings stop working", len(r.OverridesGone))
		if len(r.OverridesGone) == 1 {
			s = "1 of your settings stops working"
		}
	case len(r.OffGone) > 0:
		s = fmt.Sprintf("%d settings you turned off are gone", len(r.OffGone))
		if len(r.OffGone) == 1 {
			s = "1 setting you turned off is gone"
		}
	case len(r.Removed) > 0:
		s = fmt.Sprintf("%d defaults removed", len(r.Removed))
	case len(r.Changed) > 0:
		s = fmt.Sprintf("%d defaults changed", len(r.Changed))
	default:
		s = "-"
	}
	if strings.HasPrefix(s, "1 defaults") {
		s = strings.Replace(s, "defaults", "default", 1)
	}
	crds := ""
	switch n := len(r.CRDsNew) + len(r.CRDsChanged); {
	case n == 1:
		crds = "1 CRD to apply"
	case n > 1:
		crds = fmt.Sprintf("%d CRDs to apply", n)
	}
	var warn []string
	for _, w := range []string{crds, r.ZeroX(), r.AppJump()} {
		if w != "" {
			warn = append(warn, w)
		}
	}
	if len(warn) > 0 {
		if len(r.OverridesGone)+len(r.OffGone)+len(r.Removed) > 0 {
			warn = append(warn, s)
		}
		s = strings.Join(warn, ", ")
	}
	if r.AI != nil {
		s = r.AI.Risk + " risk, " + s
	}
	if len(r.Skipped) > 0 {
		s += " (partly checked)"
	}
	return s
}

// shortNames shortens stack paths for the table: it drops folders that
// every stack beside it shares, and a last folder that only repeats an
// earlier one (prod/eu/services/acme-prod is prod/eu). If two stacks would
// end up with one name, all keep their full paths.
func shortNames(stacks []string) map[string]string {
	groups := map[string][][]string{}
	full := map[string]string{}
	for _, s := range stacks {
		if _, ok := full[s]; ok {
			continue
		}
		full[s] = s
		p := strings.Split(s, "/")
		groups[p[0]] = append(groups[p[0]], p)
	}
	short, used := map[string]string{}, map[string]bool{}
	for _, g := range groups {
		for _, p := range g {
			var keep []string
			for i, part := range p {
				shared := len(g) > 1 && (i > 0 || len(groups) == 1)
				for _, q := range g {
					shared = shared && i < len(q) && q[i] == part
				}
				repeats := i == len(p)-1 && slices.ContainsFunc(keep, func(k string) bool { return strings.Contains(part, k) })
				if !shared && !repeats {
					keep = append(keep, part)
				}
			}
			n := strings.Join(keep, "/")
			if n == "" || used[n] {
				return full
			}
			used[n] = true
			short[strings.Join(p, "/")] = n
		}
	}
	return short
}

func stacksOf(r upgrade.Release) []string {
	var out []string
	for _, in := range r.Instances {
		out = append(out, in.Stack)
	}
	return out
}
