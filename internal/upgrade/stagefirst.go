package upgrade

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/provisosecurity/preamend/internal/versions"
)

// Stage-first upgrades run a new version in some stacks before the rest,
// without changing how the Terraform is laid out. For a module whose stacks
// all take a variable's default:
//
//  1. The stage pull request adds `chart_version = "NEW" # preamend: stage-first`
//     to the stage stacks' module calls. Only their plans change.
//  2. Once stage has run NEW for the soak time, the promote pull request
//     raises the default to NEW and removes those lines. The other stacks
//     catch up; stage's plan doesn't change.
//
// preamend removes only lines that carry the marker, never a person's own.
const StageMarker = "preamend: stage-first"

// Change is one file edit in a pull request. Apply gets the file as it is
// on the base branch and returns the new content.
type Change struct {
	File  string
	Apply func(src []byte) ([]byte, error)
}

// Run applies the change to the file on disk.
func (c Change) Run() error {
	src, err := os.ReadFile(c.File)
	if err != nil {
		return err
	}
	out, err := c.Apply(src)
	if err != nil {
		return fmt.Errorf("%s: %w", c.File, err)
	}
	return os.WriteFile(c.File, out, 0o644)
}

// VersionChange sets r's version to to, after finding the version again.
func VersionChange(r Release, to string) Change {
	return Change{File: r.File, Apply: func(src []byte) ([]byte, error) {
		fresh, ok := Relocate(r, src)
		if !ok || fresh.Version != r.Version {
			return nil, fmt.Errorf("doesn't pin %s %s any more; scan again", r.Chart, r.Version)
		}
		out, ok := SetVersion(src, fresh, to)
		if !ok {
			return nil, fmt.Errorf("the version line moved; scan again")
		}
		return out, nil
	}}
}

// StageChange adds `key = "value" # preamend: stage-first` to a module call.
func StageChange(c CallRef, key, value string) Change {
	return editModule(c, func(src []byte, b *hclsyntax.Body) (from, to int, text string, err error) {
		source := b.Attributes["source"]
		if b.Attributes[key] != nil {
			return 0, 0, "", fmt.Errorf("module.%s already sets %s", c.Module, key)
		}
		if source == nil {
			return 0, 0, "", fmt.Errorf("module.%s has no source line", c.Module)
		}
		// After the source line, with its indentation and line ending.
		line, end := lineAround(src, source.SrcRange)
		indent := src[line:source.SrcRange.Start.Byte]
		nl := "\n"
		if bytes.HasSuffix(src[:end], []byte("\r\n")) {
			nl = "\r\n"
		}
		return end, end, fmt.Sprintf("%s%s = %q # %s%s", indent, key, value, StageMarker, nl), nil
	})
}

// UnstageChange removes the stage-first line for key from a module call.
// It refuses a line without the marker: that one is a person's.
func UnstageChange(c CallRef, key string) Change {
	return editModule(c, func(src []byte, b *hclsyntax.Body) (from, to int, text string, err error) {
		a := b.Attributes[key]
		if a == nil {
			return 0, 0, "", fmt.Errorf("module.%s doesn't set %s", c.Module, key)
		}
		from, to = lineAround(src, a.SrcRange)
		if !bytes.Contains(src[from:to], []byte(StageMarker)) {
			return 0, 0, "", fmt.Errorf("module.%s sets %s without the %q marker; leaving it", c.Module, key, StageMarker)
		}
		return from, to, "", nil
	})
}

// lineAround returns the start of the line rng starts on and the end of the
// one it ends on, newline included.
func lineAround(src []byte, rng hcl.Range) (start, end int) {
	start = bytes.LastIndexByte(src[:rng.Start.Byte], '\n') + 1
	if n := bytes.IndexByte(src[rng.End.Byte:], '\n'); n >= 0 {
		return start, rng.End.Byte + n + 1
	}
	return start, len(src)
}

// editModule replaces one range of text in a module block. If the block was
// formatted the way terraform fmt formats it, the result is formatted too,
// so a fmt check still passes; otherwise it's left as edited.
func editModule(c CallRef, edit func(src []byte, b *hclsyntax.Body) (from, to int, text string, err error)) Change {
	return Change{File: c.File, Apply: func(src []byte) ([]byte, error) {
		body, _ := parseBody(c.File, src)
		b := findBlock(body, "module", c.Module)
		if b == nil {
			return nil, fmt.Errorf("no module %q", c.Module)
		}
		from, to, text, err := edit(src, b.Body)
		if err != nil {
			return nil, err
		}
		start, end := lineAround(src, hcl.RangeBetween(b.TypeRange, b.CloseBraceRange))
		block := src[start:end]
		out := slices.Concat(src[start:from], []byte(text), src[to:end])
		if !bytes.Contains(block, []byte("\r\n")) && bytes.Equal(hclwrite.Format(block), block) {
			out = hclwrite.Format(out)
		}
		return slices.Concat(src[:start], out, src[end:]), nil
	}}
}

// Promotion is a module whose stage-first lines are ready to become the
// default: Stage holds the releases pinned ahead, Default the rest.
type Promotion struct {
	Default Release
	Stage   []Release
	To      string // the version stage runs
}

// Group takes the stage-first releases out of rs. Each module with
// stage-first lines becomes a Promotion, and its default release isn't
// offered as an ordinary upgrade until then. Problems are groups preamend
// won't touch, with the reason.
func Group(rs []Release) (rest []Release, promos []Promotion, problems []string) {
	key := func(r Release) string { return r.ResourceRel + "\x00" + r.Name + "\x00" + r.VersionVar }
	staged := map[string][]Release{}
	for _, r := range rs {
		if r.StageFirst {
			staged[key(r)] = append(staged[key(r)], r)
		}
	}
	seen := map[string]bool{}
	for _, r := range rs {
		k := key(r)
		st := staged[k]
		switch {
		case len(st) == 0:
			rest = append(rest, r)
		case r.StageFirst:
			// Handled with its default.
		case r.PinModule != "":
			rest = append(rest, r) // a stack's own pin, not preamend's
		default:
			seen[k] = true
			to := st[0].Version
			same := true
			for _, s := range st {
				same = same && s.Version == to
			}
			if !same {
				problems = append(problems, fmt.Sprintf("%s: the stage-first lines disagree on the version; fix them by hand", Label(r)))
				continue
			}
			a, err1 := versions.Parse(to)
			b, err2 := versions.Parse(r.Version)
			if err1 != nil || err2 != nil || versions.Compare(a, b) < 0 {
				to = r.Version // stage is behind: only remove the lines
			}
			promos = append(promos, Promotion{Default: r, Stage: st, To: to})
		}
	}
	for k, st := range staged {
		if !seen[k] {
			problems = append(problems, fmt.Sprintf("%s: a stage-first line but no default to promote it into", Label(st[0])))
		}
	}
	return rest, promos, problems
}

// Changes are the edits of the promote pull request: the default raised,
// the stage-first lines removed.
func (p Promotion) Changes() []Change {
	var out []Change
	if p.To != p.Default.Version {
		out = append(out, VersionChange(p.Default, p.To))
	}
	for _, s := range p.Stage {
		out = append(out, UnstageChange(CallRef{File: s.File, Rel: s.Rel, Module: s.PinModule}, s.VersionVar))
	}
	return out
}

// SplitStage divides a default release's module calls into the ones in a
// stack matching first (by substring) and the rest. A stage-first upgrade
// makes sense only when both are non-empty.
func SplitStage(r Release, first []string) (stage, rest []CallRef) {
	for _, c := range r.DefaultCalls {
		match := false
		for _, s := range c.Stacks {
			for _, f := range first {
				match = match || (f != "" && strings.Contains(s, f))
			}
		}
		if match {
			stage = append(stage, c)
		} else {
			rest = append(rest, c)
		}
	}
	return stage, rest
}
