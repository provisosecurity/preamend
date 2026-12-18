package upgrade

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// Pin says where in a file a version sits: an attribute of a block, and the
// keys to follow inside it.
type Pin struct {
	Block string // "variable", "module", "locals", tfvarsPin, or the block a for_each is in
	Name  string // the block's label
	Attr  string
	Path  []string
}

// tfvarsPin is the Block of a Pin in a .tfvars file, which has no blocks.
const tfvarsPin = "tfvars"

// String is what a person calls it: argocd.version.
func (p *Pin) String() string {
	first := p.Attr
	if p.Block == "variable" {
		first = p.Name
	}
	parts := []string{first}
	for _, key := range p.Path {
		if _, value, ok := fromList(key); ok {
			key = value
		}
		parts = append(parts, key)
	}
	return strings.Join(parts, ".")
}

// find returns the value p points at in body.
func (p *Pin) find(src []byte, body *hclsyntax.Body) attr {
	blocks := body.Blocks
	if p.Block == tfvarsPin {
		blocks = hclsyntax.Blocks{{Type: tfvarsPin, Body: body}}
	}
	for _, b := range blocks {
		a := b.Body.Attributes[p.Attr]
		if b.Type != p.Block || a == nil || p.Name != strings.Join(b.Labels, ".") {
			continue
		}
		e, ok := a.Expr, true
		for _, key := range p.Path {
			if e, ok = item(e, key); !ok || e == nil {
				return attr{}
			}
		}
		return readAttr(src, e)
	}
	return attr{}
}

// item returns the value of key in an object, nil if it has no such key. ok
// is false if e isn't an object whose keys are all plain.
func item(e hclsyntax.Expression, key string) (v hclsyntax.Expression, ok bool) {
	e, _ = simplify(e)
	if x, isCall := e.(*hclsyntax.FunctionCallExpr); isCall && x.Name == "merge" {
		// The last map with the key wins; one that isn't plain before it
		// leaves the answer unknown.
		for i := len(x.Args) - 1; i >= 0; i-- {
			if v, ok := item(x.Args[i], key); !ok || v != nil {
				return v, ok
			}
		}
		return nil, true
	}
	if by, value, ok := fromList(key); ok {
		for _, el := range elements(e) {
			if k, ok := plainItem(el, by); !ok {
				return nil, false
			} else if k == value {
				v = el
			}
		}
		return v, elements(e) != nil
	}
	obj, ok := e.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil, false
	}
	for _, it := range obj.Items {
		k, static := staticKey(it.KeyExpr)
		if !static {
			return nil, false
		}
		if k == key {
			v = it.ValueExpr
		}
	}
	return v, true
}

// keysAfter returns the keys after var.X or local.X: .a["b"] is a, b.
func keysAfter(e hclsyntax.Expression) (keys []string, ok bool) {
	for _, step := range e.(*hclsyntax.ScopeTraversalExpr).Traversal[2:] {
		switch st := step.(type) {
		case hcl.TraverseAttr:
			keys = append(keys, st.Name)
		case hcl.TraverseIndex:
			if st.Key.Type() != cty.String {
				return nil, false
			}
			keys = append(keys, st.Key.AsString())
		default:
			return nil, false
		}
	}
	return keys, true
}

// spot is where a trace has got to: an expression, the keys still to follow
// in it, and what is affected by changing it.
type spot struct {
	e      hclsyntax.Expression
	keys   []string
	dir    string
	pin    Pin
	suffix string     // the release's address, from dir down
	ins    []Instance // the places it's created with this value
	via    []CallRef  // the calls of the release's own folder that lead here
	some   bool       // it's an item of a map, which some calls may leave out
}

const (
	notSet = "not set" // there's no value here, so a try() moves on
	tooFar = "preamend can't follow it"
)

// resolveVersionRef turns a release whose version is inside an object or a
// local into one release per place in the code that holds the version. why
// is the reason if any of them can't be found.
func (cb *codebase) resolveVersionRef(r Release) (out []Release, why string) {
	dir := filepath.Dir(r.File)
	steps := 0
	var follow func(s spot) string
	follow = func(s spot) string {
		if steps++; steps > maxSteps || len(s.pin.Path) > maxFollow {
			return tooFar
		}
		s.e, _ = simplify(s.e)
		switch x := s.e.(type) {
		case *hclsyntax.FunctionCallExpr:
			args := slices.Clone(x.Args)
			switch {
			case x.Name == "merge" && len(s.keys) > 0:
				slices.Reverse(args) // the last map with the key wins
			case x.Name != "try":
				return tooFar
			}
			for _, a := range args {
				s.e = a
				if why := follow(s); why != notSet {
					return why
				}
			}
			return notSet
		case *hclsyntax.ObjectConsExpr, *hclsyntax.TupleConsExpr:
			if len(s.keys) == 0 {
				return tooFar
			}
			v, ok := item(s.e, s.keys[0])
			if !ok {
				return tooFar
			}
			if v == nil {
				return notSet
			}
			s.e, s.pin.Path, s.keys = v, append(slices.Clone(s.pin.Path), s.keys[0]), s.keys[1:]
			return follow(s)
		case *hclsyntax.ScopeTraversalExpr:
			return cb.hop(s, follow)
		}
		if v, diags := s.e.Value(nil); !diags.HasErrors() && v.IsNull() {
			return notSet
		}
		file := s.e.Range().Filename
		a := readAttr(cb.src[file], s.e)
		// A value inside try() can't be found again by its keys.
		if len(s.keys) > 0 || !a.ok || s.pin.Block == "" || s.pin.find(cb.src[file], cb.body(file)).at != a.at {
			return tooFar
		}
		i := slices.IndexFunc(out, func(o Release) bool { return o.File == file && o.VersionAt == a.at })
		if i < 0 {
			n := r
			n.File, n.Rel, n.Version, n.VersionAt, n.Pin = file, cb.rel(file), a.plain, a.at, &s.pin
			i, out = len(out), append(out, n)
		}
		o := &out[i]
		for _, in := range s.ins {
			if !slices.Contains(o.Instances, in) {
				o.Instances = append(o.Instances, in)
			}
		}
		sortInstances(o.Instances)
		o.DefaultCalls = append(o.DefaultCalls, s.via...)
		return ""
	}
	why = follow(spot{e: r.versionRef, dir: dir, some: r.EachKey != "", suffix: r.Address(), ins: cb.instances(dir, r.Address())})
	if why != "" {
		return nil, why
	}
	return out, ""
}

// instances lists where something in dir is created.
func (cb *codebase) instances(dir, suffix string) (out []Instance) {
	for _, p := range cb.prefixes(dir, 0) {
		out = append(out, Instance{Stack: cb.rel(p.stack), Address: p.prefix + suffix})
	}
	return out
}

// hop follows local.X or var.X to every place that sets it.
func (cb *codebase) hop(s spot, follow func(spot) string) string {
	root, name := refName(s.e)
	if root != "var" && root != "local" {
		return tooFar
	}
	keys, ok := keysAfter(s.e)
	if !ok {
		return tooFar
	}
	s.keys = append(keys, s.keys...)
	if root == "local" {
		if s.e = cb.folder(s.dir).locals[name]; s.e == nil {
			return tooFar
		}
		s.pin = Pin{Block: "locals", Attr: name}
		if p, ok := cb.folder(s.dir).pins[name]; ok {
			s.pin = p
		}
		return follow(s)
	}
	byDefault := s
	loaded := cb.loaded(s.dir)
	var next []spot
	if !loaded {
		for _, e := range cb.inTfvars(s.dir, name) {
			n := s
			n.e, n.pin = e, Pin{Block: tfvarsPin, Attr: name}
			n.ins = cb.withVars(s.ins, e.Range().Filename)
			next = append(next, n)
		}
	}
	if loaded {
		byDefault.ins = nil
	}
	useDefault := !loaded && len(next) == 0
	for _, c := range cb.calls {
		if c.to != s.dir {
			continue
		}
		suffix := "module." + c.name + "." + s.suffix
		ins := cb.instances(c.from, suffix)
		via := []CallRef{{File: c.file, Rel: cb.rel(c.file), Module: c.name}}
		a, set := c.args[name]
		if !set {
			useDefault = true
			byDefault.ins = append(byDefault.ins, ins...)
			if s.via == nil {
				byDefault.via = append(byDefault.via, via...)
			}
			continue
		}
		if s.via != nil {
			via = s.via
		}
		next = append(next, spot{e: a.expr, some: s.some, keys: s.keys, dir: c.from, suffix: suffix, ins: ins, via: via, pin: Pin{Block: "module", Name: c.name, Attr: name}})
	}
	if useDefault {
		d, ok := cb.folder(s.dir).vars[name]
		if !ok {
			return "nothing in this codebase sets it"
		}
		byDefault.e, byDefault.pin = d.expr, Pin{Block: "variable", Name: name, Attr: "default"}
		next = append(next, byDefault)
	}
	missing := 0
	for _, n := range next {
		switch why := follow(n); why {
		case "":
		case notSet:
			missing++
		default:
			return why
		}
	}
	switch missing {
	case 0:
		return ""
	case len(next):
		return notSet
	}
	if s.some {
		return ""
	}
	return "only some module calls set it"
}

// withVars names the .tfvars file along with the stack, as in
// infra/prod.tfvars, unless Terraform always loads it.
func (cb *codebase) withVars(ins []Instance, file string) []Instance {
	base := strings.TrimSuffix(filepath.Base(file), ".json")
	if filepath.Dir(file) == cb.owner(file) && (base == "terraform.tfvars" || strings.HasSuffix(base, ".auto.tfvars")) {
		return ins
	}
	out := slices.Clone(ins)
	for i := range out {
		out[i].Stack = filepath.ToSlash(cb.rel(file))
	}
	return out
}
