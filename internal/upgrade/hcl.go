// Package upgrade finds the Helm charts a Terraform codebase pins, the newer
// versions their repositories offer, and writes the one-line change that
// upgrades each. Anything it can't work out it lists rather than guesses.
package upgrade

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// Release is one helm_release resource in a .tf file.
type Release struct {
	File       string // path to read and write
	Rel        string // path relative to the scanned directory, for people
	Name       string // the resource name: helm_release.<Name>
	Chart      string
	Repository string
	Version    string
	// VersionAt is the byte range of the version inside its quotes, so the
	// upgrade edits exactly that and nothing else in the file.
	VersionAt [2]int
	// SetNames are the chart values this release overrides with set
	// blocks, e.g. "image.tag". A key the new chart drops is a warning sign.
	SetNames []string
	// ValueKeys are the settings in values = [...], by dotted name, and
	// ValuesUnread says which parts of it preamend couldn't read.
	ValueKeys    []string
	ValuesUnread []string
	// Off are the settings above that are plainly false wherever they're set.
	Off []string
	// When the release reads its version from a variable, VersionVar is
	// the variable's name, and File, Rel and VersionAt point at the line
	// that sets it: a module call's argument (PinModule is the call's name)
	// or the variable's default. ResourceRel is the helm_release's own file.
	VersionVar  string
	PinModule   string
	ResourceRel string
	// Pin is set when the version is inside an object or a local, such as
	// var.argocd.version, and says where. File, Rel and VersionAt point there.
	Pin *Pin
	// Shared are other releases whose version the same line sets.
	Shared []string
	// StageFirst marks a module argument preamend added to run a version in
	// some stacks ahead of the default (see StageMarker).
	StageFirst bool
	// DefaultCalls are the module calls that take the variable's default,
	// for a release whose version is that default.
	DefaultCalls []CallRef
	// Instances are where Terraform creates the release: one per module
	// call that loads its folder, in every stack. Empty when no local
	// module call loads the folder and it isn't a stack itself (a module
	// loaded from another repository, say), or the calls form a cycle.
	Instances []Instance

	// Wrapper is set when a module from elsewhere installs the chart, such
	// as aws-ia/eks-blueprints-addon: Name is the module call's name and
	// VersionKey the argument that holds the chart version.
	Wrapper    bool
	VersionKey string

	// EachKey is the item of for_each this is, "" without one.
	EachKey string
	each    string // the local that stands for the for_each map
	item    string // the key to look it up with, see inList
	forEach hclsyntax.Expression

	// fallbackVars are the variables that would replace a value read from
	// try(var.X..., "fallback"), if a module call sets them.
	fallbackVars []string
	setOn        []string // SetNames that aren't plainly false

	// Scan looks these up when they aren't plain strings. why is the skip
	// reason if it can't.
	chartRef, repoRef, versionRef hclsyntax.Expression
	line                          int
	why                           string
}

// CallRef is one module call: its file, name and the stacks it runs in.
type CallRef struct {
	File, Rel string
	Module    string
	Stacks    []string
}

// Instance is one place a release is created: its full address, as the
// plan names it, in one stack (root module).
type Instance struct {
	Stack   string // the root module's folder, relative to the scan; "." for the scan folder
	Address string
}

// Skip is a helm_release preamend can't read, and why.
type Skip struct {
	Rel    string
	Line   int
	Name   string // "" for a whole file
	Reason string
	Module bool   // a module call, not a helm_release
	Kind   string // NoVersion, LocalChart or Unreadable
}

// Kinds of Skip.
const (
	NoVersion  = "no version set" // installs whatever is newest
	LocalChart = "local chart"    // a folder in the codebase, no repository to check
	Unreadable = "unreadable"     // a value preamend can't work out
)

// Label names a release for one line of output: its address and the
// stacks that create it, then its file.
func Label(r Release) string {
	if len(r.Instances) == 0 {
		return fmt.Sprintf("%s (%s, address unknown: no local module call loads this folder)", r.Address(), r.where())
	}
	byAddr := map[string][]string{}
	var order []string
	for _, in := range r.Instances {
		if byAddr[in.Address] == nil {
			order = append(order, in.Address)
		}
		byAddr[in.Address] = append(byAddr[in.Address], in.Stack)
	}
	var parts []string
	for _, a := range order {
		parts = append(parts, a+" in "+strings.Join(byAddr[a], ", "))
	}
	return fmt.Sprintf("%s (%s)", strings.Join(parts, "; "), r.where())
}

// where names the files: the release's, and the one that sets its version
// when that's another.
func (r Release) where() string {
	switch {
	case r.VersionVar == "":
		return r.Rel
	case r.PinModule != "":
		return fmt.Sprintf("%s, version set by module.%s in %s", r.ResourceRel, r.PinModule, r.Rel)
	default:
		return fmt.Sprintf("%s, version from the default of var.%s in %s", r.ResourceRel, r.VersionVar, r.Rel)
	}
}

// Address is the resource's address within its own module.
func (r Release) Address() string {
	a := "helm_release." + r.Name
	if r.Wrapper {
		a = "module." + r.Name // the release's name inside isn't known
	}
	if r.EachKey != "" {
		a += `["` + r.EachKey + `"]`
	}
	return a
}

// codebase is every Terraform file under the scanned folder, parsed.
type codebase struct {
	root    string // files outside it aren't read
	folders map[string]*folder
	src     map[string][]byte // of each .tf file
	calls   []moduleCall      // of modules in the codebase itself
	stacks  map[string]bool   // folders with a backend, cloud or provider block
	tfvars  []tfvarsFile
}

type folder struct {
	files  map[string]*hclsyntax.Body
	locals map[string]hclsyntax.Expression
	vars   map[string]varDefault // variables with a default
	pins   map[string]Pin        // where locals that preamend made up are written
}

type varDefault struct {
	file string
	attr
}

type tfvarsFile struct {
	file string
	body *hclsyntax.Body
}

// moduleCall is a module block with a local source: the folder holding
// the block loads the folder in source under the name.
type moduleCall struct {
	name, from, to string // to and from are cleaned folder paths
	file           string
	args           map[string]attr
}

// attr is an attribute's value: its text, and, for a plain string, what it
// says and where that sits.
type attr struct {
	expr  hclsyntax.Expression
	raw   string
	plain string
	ok    bool   // the value is a plain string
	at    [2]int // byte range of the plain value, inside its quotes
	note  string // the rest of the line

	// For try(var.X..., fallback): X, and the fallback as a value.
	tryVar   string
	fallback *attr
}

// IsTerraform reports whether Scan reads a file of this name.
func IsTerraform(name string) bool {
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tfvars") || strings.HasSuffix(name, ".tfvars.json")
}

// parseBody reads what it can: part of a broken file is still useful.
func parseBody(file string, src []byte) (*hclsyntax.Body, hcl.Diagnostics) {
	if strings.HasSuffix(file, ".json") {
		// JSON is also a Terraform object, so it's read as one.
		body := &hclsyntax.Body{Attributes: hclsyntax.Attributes{}}
		e, diags := hclsyntax.ParseExpression(src, file, hcl.InitialPos)
		if obj, ok := e.(*hclsyntax.ObjectConsExpr); ok && !diags.HasErrors() {
			for _, it := range obj.Items {
				if k, ok := staticKey(it.KeyExpr); ok {
					body.Attributes[k] = &hclsyntax.Attribute{Name: k, Expr: it.ValueExpr, SrcRange: it.ValueExpr.Range()}
				}
			}
		}
		return body, diags
	}
	f, diags := hclsyntax.ParseConfig(src, file, hcl.InitialPos)
	if f != nil {
		if b, ok := f.Body.(*hclsyntax.Body); ok {
			return b, diags
		}
	}
	return &hclsyntax.Body{}, diags
}

func readAttr(src []byte, e hclsyntax.Expression) attr {
	rng := e.Range()
	raw, _, _ := strings.Cut(string(rng.SliceBytes(src)), "\n")
	note, _, _ := strings.Cut(string(src[rng.End.Byte:]), "\n")
	a := attr{expr: e, raw: strings.TrimSpace(raw), note: note}
	switch x := e.(type) {
	case *hclsyntax.TemplateExpr:
		if x.IsStringLiteral() && strings.HasPrefix(raw, `"`) {
			at := x.Parts[0].Range()
			v, _ := x.Value(nil)
			// Not the same text means an escape: no place to edit.
			if a.plain = v.AsString(); a.plain == string(at.SliceBytes(src)) {
				a.ok, a.at = true, [2]int{at.Start.Byte, at.End.Byte}
			} else {
				a.plain = ""
			}
		}
	case *hclsyntax.FunctionCallExpr:
		if x.Name != "try" || len(x.Args) != 2 {
			break
		}
		if root, name := refName(x.Args[0]); root == "var" {
			fb := readAttr(src, x.Args[1])
			a.tryVar, a.fallback = name, &fb
		}
	}
	return a
}

func readAttrs(src []byte, b *hclsyntax.Body) map[string]attr {
	out := map[string]attr{}
	for k, a := range b.Attributes {
		out[k] = readAttr(src, a.Expr)
	}
	return out
}

// refName splits var.X or local.X, with or without more after it.
func refName(e hclsyntax.Expression) (root, name string) {
	if t, ok := e.(*hclsyntax.ScopeTraversalExpr); ok && len(t.Traversal) > 1 {
		if a, ok := t.Traversal[1].(hcl.TraverseAttr); ok {
			return t.Traversal.RootName(), a.Name
		}
	}
	return "", ""
}

// isRef reports whether e is something Scan may be able to look up.
func isRef(e hclsyntax.Expression) bool {
	root, _ := refName(e)
	return root == "var" || root == "local" || root == "each"
}

func isLocalSource(s string) bool { return strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") }

func (c *codebase) folder(dir string) *folder {
	f := c.folders[dir]
	if f == nil {
		f = &folder{files: map[string]*hclsyntax.Body{}, locals: map[string]hclsyntax.Expression{}, vars: map[string]varDefault{}, pins: map[string]Pin{}}
		c.folders[dir] = f
	}
	return f
}

// add records what src, a .tf file, says about the codebase.
func (c *codebase) add(file string, src []byte, body *hclsyntax.Body) {
	dir := filepath.Dir(file)
	f := c.folder(dir)
	f.files[file], c.src[file] = body, src
	for _, b := range body.Blocks {
		switch {
		case b.Type == "provider":
			c.stacks[dir] = true
		case b.Type == "terraform":
			for _, in := range b.Body.Blocks {
				if in.Type == "backend" || in.Type == "cloud" {
					c.stacks[dir] = true
				}
			}
		case b.Type == "locals":
			for k, a := range b.Body.Attributes {
				f.locals[k] = a.Expr
			}
		case b.Type == "variable" && len(b.Labels) == 1:
			if a := b.Body.Attributes["default"]; a != nil {
				f.vars[b.Labels[0]] = varDefault{file, readAttr(src, a.Expr)}
			}
		case b.Type == "module" && len(b.Labels) == 1:
			args := readAttrs(src, b.Body)
			if to := args["source"].plain; isLocalSource(to) {
				c.calls = append(c.calls, moduleCall{name: b.Labels[0], from: dir, to: filepath.Join(dir, to), file: file, args: args})
			}
		}
	}
}

func (c *codebase) rel(p string) string {
	if r, err := filepath.Rel(c.root, p); err == nil {
		return r
	}
	return p
}

// loaded reports whether a local module call loads dir.
func (c *codebase) loaded(dir string) bool {
	return slices.ContainsFunc(c.calls, func(m moduleCall) bool { return m.to == dir })
}

// owner is the folder a .tfvars file is for: its own, or the nearest one
// above it that has Terraform code, as in infra/env/prod.tfvars.
func (c *codebase) owner(file string) string {
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if f := c.folders[dir]; f != nil && len(f.files) > 0 {
			return dir
		}
		if dir == c.root || dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// inTfvars returns what the .tfvars files for dir set a variable to.
func (c *codebase) inTfvars(dir, name string) []hclsyntax.Expression {
	var out []hclsyntax.Expression
	for _, f := range c.tfvars {
		if a := f.body.Attributes[name]; a != nil && c.owner(f.file) == dir {
			out = append(out, a.Expr)
		}
	}
	return out
}

// body returns a file that was read.
func (c *codebase) body(file string) *hclsyntax.Body {
	for _, f := range c.tfvars {
		if f.file == file {
			return f.body
		}
	}
	return c.folder(filepath.Dir(file)).files[file]
}

// replaced reports whether a module call or a .tfvars file sets a variable
// of dir.
func (c *codebase) replaced(dir, name string) bool {
	return len(c.inTfvars(dir, name)) > 0 || slices.ContainsFunc(c.calls, func(m moduleCall) bool {
		_, set := m.args[name]
		return set && m.to == dir
	})
}

// stackPrefix is one way a folder is loaded: from which stack, under which
// address prefix ("module.a.module.b.", or "" in the stack itself).
type stackPrefix struct{ stack, prefix string }

// prefixes lists every way the folder dir is loaded. A folder nothing
// loads is a stack if it is one level up a module call or has a backend,
// cloud or provider block; otherwise its address is unknown.
func (c *codebase) prefixes(dir string, depth int) []stackPrefix {
	if depth > 16 {
		return nil // a cycle; Terraform would refuse it too
	}
	var out []stackPrefix
	called := false
	for _, call := range c.calls {
		if call.to != dir {
			continue
		}
		called = true
		for _, p := range c.prefixes(call.from, depth+1) {
			out = append(out, stackPrefix{p.stack, p.prefix + "module." + call.name + "."})
		}
	}
	if !called && (depth > 0 || c.stacks[dir]) {
		return []stackPrefix{{dir, ""}}
	}
	return out
}

// Scan reads every .tf file under dir, skipping .terraform and hidden
// folders. It returns the releases that pin a chart version, and the ones it
// can't read, with the reason.
func Scan(dir string) ([]Release, []Skip, error) {
	c := &codebase{root: dir, folders: map[string]*folder{}, src: map[string][]byte{}, stacks: map[string]bool{}}
	var out, parsed []Release
	var skips []Skip
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != dir {
				return filepath.SkipDir
			}
			return nil
		}
		// Not a link or the like: its target is scanned where it is.
		isVars := !strings.HasSuffix(path, ".tf")
		if !IsTerraform(path) || !d.Type().IsRegular() {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		body, diags := parseBody(path, src)
		if isVars {
			c.tfvars = append(c.tfvars, tfvarsFile{path, body})
			c.src[path] = src
			return nil
		}
		c.add(path, src, body)
		rs, sk := readReleases(path, src, body)
		if diags.HasErrors() && strings.Contains(string(src), `"helm_release"`) {
			sk = append(sk, Skip{Line: diags[0].Subject.Start.Line, Kind: Unreadable, Reason: "not valid Terraform, so some of it may be missed: " + diags[0].Summary})
		}
		for i := range rs {
			rs[i].Rel, rs[i].ResourceRel = c.rel(path), c.rel(path)
		}
		for i := range sk {
			sk[i].Rel = c.rel(path)
		}
		parsed, skips = append(parsed, rs...), append(skips, sk...)
		return nil
	})
	for _, f := range c.tfvars {
		if dir := c.owner(f.file); dir != "" && !c.loaded(dir) {
			c.stacks[dir] = true // only a stack takes them
		}
	}
	var each []Release
	for _, r := range parsed {
		each = append(each, c.expand(r)...)
	}
	for _, r := range each {
		folder := filepath.Dir(r.File)
		skip := func(reason string) {
			skips = append(skips, Skip{Rel: r.Rel, Line: r.line, Name: r.Name, Module: r.Wrapper, Kind: Unreadable, Reason: reason})
		}
		if r.chartRef != nil {
			r.Chart = c.text(folder, r.chartRef)
		}
		if r.repoRef != nil {
			r.Repository = c.text(folder, r.repoRef)
		}
		splitOCIChart(&r)
		switch {
		case r.Chart == "" || r.Repository == "":
			skip(r.why)
		case slices.ContainsFunc(r.fallbackVars, func(v string) bool { return c.replaced(folder, v) }):
			skip("a fallback value that var." + strings.Join(r.fallbackVars, ", var.") + " replaces here")
		case r.VersionVar != "":
			var rs []Release
			var sk []Skip
			if len(c.inTfvars(folder, r.VersionVar)) == 0 || c.loaded(folder) {
				rs, sk = c.resolveVersionVar(r)
			}
			if len(rs) == 0 || len(sk) > 0 { // it's set somewhere less simple
				x := r
				x.VersionVar = ""
				switch found, why := c.resolveVersionRef(x); {
				case why == "":
					rs, sk = found, nil
				case len(sk) == 0:
					skip("version = var." + r.VersionVar + ": " + why)
				}
			}
			out, skips = append(out, rs...), append(skips, sk...)
		case r.versionRef != nil:
			rs, why := c.resolveVersionRef(r)
			if why == notSet {
				skips = append(skips, Skip{Rel: r.Rel, Line: r.line, Name: r.Name, Module: r.Wrapper, Kind: NoVersion, Reason: "no version for " + r.Address()})
			} else if why != "" {
				skip("version = " + describe(r.versionRef) + ": " + why)
			}
			out = append(out, rs...)
		default:
			for _, in := range c.instances(folder, r.Address()) {
				if !slices.Contains(r.Instances, in) {
					r.Instances = append(r.Instances, in)
				}
			}
			sortInstances(r.Instances)
			out = append(out, r)
		}
	}
	lines := map[string][]int{}
	for i, r := range out {
		at := fmt.Sprint(r.File, r.VersionAt)
		lines[at] = append(lines[at], i)
	}
	for i := range out {
		for _, j := range lines[fmt.Sprint(out[i].File, out[i].VersionAt)] {
			if i != j {
				out[i].Shared = append(out[i].Shared, "`"+out[j].Address()+"` in `"+out[j].ResourceRel+"`")
			}
		}
		var on []string
		out[i].ValueKeys, on, out[i].ValuesUnread = c.valueKeys(out[i])
		for _, k := range slices.Concat(out[i].SetNames, out[i].ValueKeys) {
			if !slices.Contains(on, k) && !slices.Contains(out[i].setOn, k) {
				out[i].Off = append(out[i].Off, k)
			}
		}
	}
	slices.SortStableFunc(skips, func(a, b Skip) int { return cmp.Or(cmp.Compare(a.Rel, b.Rel), a.Line-b.Line) })
	slices.SortStableFunc(out, func(a, b Release) int {
		return cmp.Or(cmp.Compare(a.File, b.File), a.VersionAt[0]-b.VersionAt[0])
	})
	return out, skips, err
}

// readReleases finds the charts one file installs: each helm_release, and
// each module from elsewhere that takes a chart and a chart_version. (Such a
// module's version argument is its own version, never the chart's. Modules
// from this codebase are left out; their helm_release is read itself.)
func readReleases(file string, src []byte, body *hclsyntax.Body) (out []Release, skips []Skip) {
	for _, b := range body.Blocks {
		args := readAttrs(src, b.Body)
		r := Release{File: file, line: b.TypeRange.Start.Line}
		key := "version"
		switch {
		case b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0] == "helm_release":
			r.Name = b.Labels[1]
		case b.Type == "module" && len(b.Labels) == 1 && args["source"].plain != "" && !isLocalSource(args["source"].plain):
			key = "chart_version"
			if args[key].raw == "" {
				key = "helm_chart_version"
			}
			r.Name, r.Wrapper, r.VersionKey = b.Labels[0], true, key
			if args[key].raw == "" || args["chart"].raw == "" {
				if setsChartVersion(b.Body) {
					skips = append(skips, Skip{Line: r.line, Name: r.Name, Module: true, Kind: Unreadable,
						Reason: "sets a chart version, but " + args["source"].plain + " decides which chart"})
				}
				continue
			}
		default:
			continue
		}
		chart, repo, version := args["chart"], args["repository"], args[key]
		r.SetNames, r.setOn = setNames(src, b.Body)
		r.Chart, r.chartRef = r.follow(chart)
		r.Repository, r.repoRef = r.follow(repo)
		if v := r.orFallback(version); v.ok {
			r.Version, r.VersionAt = v.plain, v.at
		} else if root, name := refName(version.expr); root == "var" && version.raw == "var."+name {
			r.VersionVar, r.versionRef = name, v.expr
		} else if isRef(v.expr) || triesEach(v.expr) {
			r.versionRef = v.expr
		}
		if a, ok := args["for_each"]; ok {
			r.forEach = a.expr
		}
		slices.Sort(r.fallbackVars)
		r.fallbackVars = slices.Compact(r.fallbackVars)
		splitOCIChart(&r)

		var why []string
		for _, x := range []struct {
			key, plain string
			attr
		}{{"chart", r.Chart, chart}, {"repository", r.Repository, repo}, {key, r.Version, version}} {
			switch {
			case x.plain != "":
			case x.raw == "":
				why = append(why, "no "+x.key)
			default:
				why = append(why, x.key+" = "+x.raw)
			}
		}
		r.why = strings.Join(why, ", ")
		if (r.Chart != "" || r.chartRef != nil) && (r.Repository != "" || r.repoRef != nil) && (r.Version != "" || r.VersionVar != "" || r.versionRef != nil) {
			out = append(out, r)
			continue
		}
		kind := Unreadable
		switch {
		case isLocalPath(chart.raw) || isLocalPath(repo.raw):
			kind = LocalChart
		case version.raw == "":
			kind = NoVersion
		}
		skips = append(skips, Skip{Line: r.line, Name: r.Name, Module: r.Wrapper, Reason: r.why, Kind: kind})
	}
	return out, skips
}

// orFallback returns a, or the fallback of try(var.X..., fallback), and
// then remembers X: whatever sets it wins.
func (r *Release) orFallback(a attr) attr {
	if a.fallback == nil || !a.fallback.ok && !isRef(a.fallback.expr) {
		return a
	}
	r.fallbackVars = append(r.fallbackVars, a.tryVar)
	return *a.fallback
}

// follow returns a's plain string, or the reference Scan must look up.
func (r *Release) follow(a attr) (string, hclsyntax.Expression) {
	if a = r.orFallback(a); !a.ok && (isRef(a.expr) || triesEach(a.expr)) {
		return "", a.expr
	}
	return a.plain, nil
}

// setNames are the names in set { name = ... } blocks and, as Helm
// provider 3 writes them, set = [{ name = ... }] lists. on are the ones whose
// value isn't plainly false.
func setNames(src []byte, b *hclsyntax.Body) (names, on []string) {
	add := func(name, value hclsyntax.Expression) {
		n := readAttr(src, name).plain
		if n == "" {
			return
		}
		names = append(names, n)
		if !isFalse(value) {
			on = append(on, n)
		}
	}
	for _, in := range b.Blocks {
		if a := in.Body.Attributes["name"]; a != nil && (in.Type == "set" || in.Type == "set_sensitive") {
			var value hclsyntax.Expression
			if v := in.Body.Attributes["value"]; v != nil {
				value = v.Expr
			}
			add(a.Expr, value)
		}
	}
	for _, k := range []string{"set", "set_sensitive"} {
		if a := b.Attributes[k]; a != nil {
			_ = hclsyntax.VisitAll(a.Expr, func(n hclsyntax.Node) hcl.Diagnostics {
				if o, ok := n.(*hclsyntax.ObjectConsExpr); ok {
					if name, _ := item(o, "name"); name != nil {
						value, _ := item(o, "value")
						add(name, value)
					}
				}
				return nil
			})
		}
	}
	return names, on
}

// isFalse reports whether e is false or "false", which set treats alike.
func isFalse(e hclsyntax.Expression) bool {
	if e == nil {
		return false
	}
	v, diags := e.Value(nil)
	if diags.HasErrors() || v.IsNull() || !v.IsKnown() {
		return false
	}
	return v.Type() == cty.Bool && v.False() || v.Type() == cty.String && v.AsString() == "false"
}

// setsChartVersion reports whether a chart version is set anywhere in b.
func setsChartVersion(b *hclsyntax.Body) bool {
	isKey := func(k string) bool { return k == "chart_version" || k == "helm_chart_version" }
	found := false
	for k, a := range b.Attributes {
		found = found || isKey(k)
		eachItem(a.Expr, func(k string, _ hclsyntax.Expression) { found = found || isKey(k) })
	}
	return found
}

// eachItem calls f for every key = value of every object inside e.
func eachItem(e hclsyntax.Expression, f func(key string, v hclsyntax.Expression)) {
	_ = hclsyntax.VisitAll(e, func(n hclsyntax.Node) hcl.Diagnostics {
		if o, ok := n.(*hclsyntax.ObjectConsExpr); ok {
			for _, it := range o.Items {
				if k, ok := staticKey(it.KeyExpr); ok {
					f(k, it.ValueExpr)
				}
			}
		}
		return nil
	})
}

func staticKey(e hclsyntax.Expression) (string, bool) {
	if k := hcl.ExprAsKeyword(e); k != "" {
		return k, true
	}
	v, diags := e.Value(nil)
	if diags.HasErrors() || v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
		return "", false
	}
	return v.AsString(), true
}

// SetVersion returns src with r's version replaced by to. It refuses if the
// file changed since the scan.
func SetVersion(src []byte, r Release, to string) ([]byte, bool) {
	a, b := r.VersionAt[0], r.VersionAt[1]
	if b > len(src) || string(src[a:b]) != r.Version {
		return nil, false
	}
	return slices.Concat(src[:a], []byte(to), src[b:]), true
}

func sortInstances(ins []Instance) {
	slices.SortFunc(ins, func(a, b Instance) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.Stack, b.Stack))
	})
}

// resolveVersionVar turns a release whose version is var.X into one
// release per place that sets X: each module call that passes X as a plain
// string, and the variable's default for the calls that don't pass it.
// Each stack that sets its own version gets its own upgrade.
func (cb *codebase) resolveVersionVar(r Release) ([]Release, []Skip) {
	folder := filepath.Dir(r.File)
	skip := func(reason string) Skip {
		return Skip{Rel: r.ResourceRel, Line: r.line, Name: r.Name, Module: r.Wrapper, Reason: "version = var." + r.VersionVar + ", " + reason, Kind: Unreadable}
	}
	var out []Release
	var skips []Skip
	var useDefault []Instance
	var defaultCalls []CallRef
	called := false
	for _, c := range cb.calls {
		if c.to != folder {
			continue
		}
		called = true
		var ins []Instance
		for _, p := range cb.prefixes(c.from, 1) {
			ins = append(ins, Instance{Stack: cb.rel(p.stack), Address: p.prefix + "module." + c.name + "." + r.Address()})
		}
		a, set := c.args[r.VersionVar]
		switch {
		case !set:
			useDefault = append(useDefault, ins...)
			ref := CallRef{File: c.file, Rel: cb.rel(c.file), Module: c.name}
			for _, in := range ins {
				ref.Stacks = append(ref.Stacks, in.Stack)
			}
			defaultCalls = append(defaultCalls, ref)
		case !a.ok:
			skips = append(skips, skip(fmt.Sprintf("and module.%s in %s sets it to %s", c.name, cb.rel(c.file), a.raw)))
		default:
			x := r
			x.File, x.Rel, x.Version, x.VersionAt, x.PinModule = c.file, cb.rel(c.file), a.plain, a.at, c.name
			x.StageFirst = strings.Contains(a.note, StageMarker)
			x.Instances = ins
			sortInstances(x.Instances)
			out = append(out, x)
		}
	}
	if !called {
		for _, p := range cb.prefixes(folder, 0) {
			useDefault = append(useDefault, Instance{Stack: cb.rel(p.stack), Address: p.prefix + r.Address()})
		}
	}
	if len(useDefault) > 0 || !called {
		v, ok := cb.folders[folder].vars[r.VersionVar]
		d := v.attr
		switch {
		case !ok:
			if len(useDefault) > 0 {
				skips = append(skips, skip("and it has no default"))
			} else {
				skips = append(skips, skip("and no local module call sets it"))
			}
		case !d.ok:
			skips = append(skips, skip("and its default is "+d.raw))
		default:
			x := r
			x.File, x.Rel, x.Version, x.VersionAt = v.file, cb.rel(v.file), d.plain, d.at
			x.Instances = useDefault
			x.DefaultCalls = defaultCalls
			sortInstances(x.Instances)
			out = append(out, x)
		}
	}
	return out, skips
}

// Relocate finds r's version again in src, a fresh copy of r.File (on
// another branch, say), and returns r with the new position and value.
func Relocate(r Release, src []byte) (Release, bool) {
	body, _ := parseBody(r.File, src)
	pin := r.Pin
	switch {
	case pin != nil:
	case r.PinModule != "":
		pin = &Pin{Block: "module", Name: r.PinModule, Attr: r.VersionVar}
	case r.VersionVar != "":
		pin = &Pin{Block: "variable", Name: r.VersionVar, Attr: "default"}
	default:
		rs, _ := readReleases(r.File, src, body)
		for _, x := range rs {
			if x.Name == r.Name && x.Wrapper == r.Wrapper && x.Version != "" {
				r.Version, r.VersionAt = x.Version, x.VersionAt
				return r, true
			}
		}
		return r, false
	}
	a := pin.find(src, body)
	if a.ok {
		r.Version, r.VersionAt = a.plain, a.at
	}
	return r, a.ok
}

func findBlock(body *hclsyntax.Body, kind, name string) *hclsyntax.Block {
	for _, b := range body.Blocks {
		if b.Type == kind && len(b.Labels) == 1 && b.Labels[0] == name {
			return b
		}
	}
	return nil
}

// Key names the upgrade uniquely, for a branch name: the release and the
// folder it's in, or, when a module call sets the version, that call.
// Releases in different folders often share a name.
func (r Release) Key() string {
	k := r.Name
	if r.Wrapper {
		k = "module-" + k
	}
	if r.EachKey != "" {
		k += "-" + r.EachKey
	}
	if p := r.Place(); p != "" {
		k += "-" + p
	}
	if m := r.caller(); m != "" && m != r.Name {
		k += "-" + m
	}
	if r.Pin != nil && r.Pin.Block == "locals" && r.Rel != r.ResourceRel {
		k += "-" + r.Pin.String() // a file can set it for several calls
	}
	return k
}

// caller is the module call that holds the version, if one does.
func (r Release) caller() string {
	if r.Pin != nil && r.Pin.Block == "module" {
		return r.Pin.Name
	}
	return r.PinModule
}

// Place is the folder whose file sets the version, "" for the scan folder.
func (r Release) Place() string {
	rel := r.ResourceRel
	if r.PinModule != "" || r.Pin != nil {
		rel = r.Rel
	}
	if r.Pin != nil && r.Pin.Block == tfvarsPin {
		return filepath.ToSlash(rel) // a folder can hold one for each environment
	}
	if d := filepath.Dir(rel); d != "." {
		return filepath.ToSlash(d)
	}
	return ""
}

// splitOCIChart reads chart = "oci://host/path/name" without a repository
// as repository oci://host/path and chart name.
func splitOCIChart(r *Release) {
	i := strings.LastIndexByte(r.Chart, '/')
	if r.Repository == "" && r.repoRef == nil && strings.HasPrefix(r.Chart, "oci://") && i > len("oci://") {
		r.Repository, r.Chart = r.Chart[:i], r.Chart[i+1:]
	}
}

// isLocalPath reports whether a chart or repository value is a folder.
func isLocalPath(raw string) bool {
	v := strings.TrimPrefix(raw, `"`)
	return strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") || strings.HasPrefix(v, "/") ||
		strings.Contains(v, "path.module") || strings.Contains(v, "path.root") || strings.Contains(v, "path.cwd")
}
