package upgrade

import (
	"cmp"
	"context"
	"fmt"
	"slices"
)

// Moved is a release whose version differs between two scans.
type Moved struct {
	Release Release // as it is now, with only the places that changed
	From    string
	Note    string // why it can't be compared, if it can't
}

// Moves lists the releases whose version differs between before and now.
// Charts that were added or removed aren't listed.
func Moves(before, now []Release) []Moved {
	type was struct{ chart, version string }
	old := map[string]was{}
	for _, r := range before {
		for _, p := range places(r) {
			old[p.key] = was{r.Chart, r.Version}
		}
	}
	var out []Moved
	for _, r := range now {
		moved := map[was][]Instance{}
		for _, p := range places(r) {
			if o, ok := old[p.key]; ok && (o.version != r.Version || o.chart != r.Chart) {
				moved[o] = append(moved[o], p.in...)
			}
		}
		for o, ins := range moved {
			m := Moved{Release: r, From: o.version}
			m.Release.Instances = ins
			if o.chart != r.Chart {
				m.Note = fmt.Sprintf("replaces the chart %s %s, so the settings can't be compared", o.chart, o.version)
			}
			out = append(out, m)
		}
	}
	slices.SortStableFunc(out, func(a, b Moved) int {
		return cmp.Or(cmp.Compare(a.Release.Chart, b.Release.Chart), cmp.Compare(a.Release.Rel, b.Release.Rel), cmp.Compare(a.From, b.From))
	})
	return out
}

type place struct {
	key string
	in  []Instance
}

// places are where a release is created, or its own file if that's unknown.
func places(r Release) []place {
	if len(r.Instances) == 0 {
		return []place{{key: r.ResourceRel + " " + r.Address()}}
	}
	var out []place
	for _, in := range r.Instances {
		out = append(out, place{in.Stack + " " + in.Address, []Instance{in}})
	}
	return out
}

// Check reports on a version change that's already made.
func (c *Client) Check(ctx context.Context, m Moved, assessor Assessor) (Report, error) {
	r := m.Release
	idx, err := c.FetchIndex(ctx, r.Repository, r.Chart)
	if err != nil {
		return Report{}, err
	}
	to, ok := idx.Find(r.Chart, r.Version)
	if !ok {
		return Report{}, fmt.Errorf("version %s isn't in the chart repository", r.Version)
	}
	r.Version = m.From
	rep := Preflight(ctx, c, idx, r, to, assessor)
	rep.Existing = true
	return rep, nil
}
