package upgrade

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"go.yaml.in/yaml/v3"
)

// valueKeys returns the dotted names of the settings in r's values = [...],
// and what it couldn't read ("var.values"). Only names are needed, so a
// setting whose value is a variable still counts. on are the keys that aren't
// plainly false.
func (c *codebase) valueKeys(r Release) (keys, on, unread []string) {
	file := filepath.Join(c.root, r.ResourceRel) // r.File may be where the version is set
	w := c.walk(filepath.Dir(file), callsOf(r))
	w.sub = r.sub
	for _, b := range w.f.files[file].Blocks {
		match := b.Type == "resource" && len(b.Labels) == 2 && b.Labels[0] == "helm_release" && b.Labels[1] == r.Name
		if r.Wrapper {
			match = b.Type == "module" && len(b.Labels) == 1 && b.Labels[0] == r.Name
		}
		if !match {
			continue
		}
		for _, in := range b.Body.Blocks {
			if in.Type == "dynamic" && len(in.Labels) == 1 && (in.Labels[0] == "set" || in.Labels[0] == "set_sensitive") && !w.dynamicSet(in) {
				w.unread = append(w.unread, "dynamic "+in.Labels[0]+" blocks")
			}
		}
		for _, k := range []string{"set", "set_sensitive"} {
			if a := b.Body.Attributes[k]; a != nil {
				if _, list := a.Expr.(*hclsyntax.TupleConsExpr); !list {
					w.unread = append(w.unread, k+" = "+describe(a.Expr))
				}
			}
		}
		if a := b.Body.Attributes["values"]; a != nil {
			w.list(a.Expr, 0)
			break
		}
	}
	slices.Sort(w.keys)
	slices.Sort(w.unread)
	return slices.Compact(w.keys), w.on, slices.Compact(w.unread)
}

func (c *codebase) walk(dir string, only func(moduleCall) bool) *valuesWalk {
	return &valuesWalk{c: c, dir: dir, f: c.folder(dir), only: only}
}

// text returns the plain string e stands for in dir, or "". Every value it
// can have must be the same, so one chart is never mistaken for another.
func (c *codebase) text(dir string, e hclsyntax.Expression) string {
	w := c.walk(dir, nil)
	found, same := "", true
	var read func(hclsyntax.Expression, int)
	read = func(e hclsyntax.Expression, depth int) {
		w.steps++
		if x, ok := e.(*hclsyntax.FunctionCallExpr); ok && x.Name == "try" && depth < maxFollow {
			for _, a := range x.Args {
				if values, ok := w.resolve(a); !ok || len(values) > 0 {
					read(a, depth+1)
					return
				}
			}
		}
		if values, ok := w.resolve(e); ok && len(values) > 0 && depth < maxFollow && w.steps < maxSteps {
			w.each(values, depth, read)
			return
		}
		v, ok := staticKey(e)
		if !ok || v == "" || found != "" && v != found {
			same = false
		}
		found = v
	}
	if read(e, 0); !same {
		return ""
	}
	return found
}

type valuesWalk struct {
	c            *codebase
	dir          string
	f            *folder
	sub          func(hclsyntax.Expression) hclsyntax.Expression // what each.value is; nil for none
	only         func(moduleCall) bool                           // the calls to follow a variable to; nil for all
	steps        int
	keys, unread []string
	on           []string // keys that aren't plainly false
}

func (w *valuesWalk) add(key string, off bool) {
	w.keys = append(w.keys, key)
	if !off {
		w.on = append(w.on, key)
	}
}

// callsOf picks the module calls an upgrade of r changes, so a setting of
// another stack never shows up in its report.
func callsOf(r Release) func(moduleCall) bool {
	switch {
	case r.PinModule != "":
		return func(c moduleCall) bool { return c.file == r.File && c.name == r.PinModule }
	case len(r.DefaultCalls) > 0:
		return func(c moduleCall) bool {
			return slices.ContainsFunc(r.DefaultCalls, func(d CallRef) bool { return d.File == c.file && d.Module == c.name })
		}
	}
	return nil
}

const (
	maxFollow = 20     // local.a = local.b, nested calls
	maxSteps  = 50_000 // for one release; more means modules that load each other
)

func (w *valuesWalk) cant(e hclsyntax.Expression) {
	s := describe(e)
	if strings.HasPrefix(s, "var.") && !w.c.stacks[w.dir] && !w.c.loaded(w.dir) {
		s += " (set by whoever uses this module)"
	}
	w.unread = append(w.unread, s)
}

// describe names an expression in a few words: "var.values", "merge(...)".
func describe(e hclsyntax.Expression) string {
	switch x := e.(type) {
	case *hclsyntax.ScopeTraversalExpr:
		var parts []string
		for _, t := range x.Traversal {
			switch t := t.(type) {
			case hcl.TraverseRoot:
				parts = append(parts, t.Name)
			case hcl.TraverseAttr:
				parts = append(parts, t.Name)
			}
		}
		return strings.Join(parts, ".")
	case *hclsyntax.FunctionCallExpr:
		return x.Name + "(...)"
	case *hclsyntax.TemplateWrapExpr:
		return describe(x.Wrapped)
	case *hclsyntax.ForExpr:
		return "a for expression"
	}
	return "an expression"
}

// scoped is an expression and the folder it's written in.
type scoped struct {
	e   hclsyntax.Expression
	dir string
	by  string // it's a list turned into a map by this attribute
}

// resolve finds what local.X or var.X stands for, with any .attributes after
// it. A variable can have several values: one per module call, or one per
// .tfvars file. ok is false when one of them can't be found.
func (w *valuesWalk) resolve(e hclsyntax.Expression) (out []scoped, ok bool) {
	if w.sub != nil {
		e = w.sub(e)
	}
	root, name := refName(e)
	switch root {
	case "local":
		if x := w.f.locals[name]; x != nil {
			out = []scoped{{e: x, dir: w.dir}}
		}
	case "var":
		out = w.variable(name)
	}
	if len(out) == 0 {
		return nil, false
	}
	keys, ok := keysAfter(e)
	if !ok {
		return nil, false
	}
	if out, ok = w.into(out, keys); !ok {
		return nil, false
	}
	if len(keys) == 0 && strings.HasPrefix(name, "for_each ") && len(out) == 1 {
		return w.open(out[0])
	}
	return out, true
}

// into follows keys inside every one of values.
func (w *valuesWalk) into(values []scoped, keys []string) ([]scoped, bool) {
	for _, key := range keys {
		var next []scoped
		for _, s := range values {
			open, ok := w.open(s)
			if !ok {
				return nil, false
			}
			for _, o := range open {
				v, ok := item(o.e, key)
				if !ok {
					return nil, false
				}
				if v != nil {
					next = append(next, scoped{e: v, dir: o.dir})
				}
			}
		}
		values = next // an attribute that's left out is null: nothing to read
	}
	return values, true
}

// open follows s while it's only a reference to the object meant.
func (w *valuesWalk) open(s scoped) ([]scoped, bool) {
	if w.steps++; w.steps > maxSteps {
		return nil, false
	}
	if e, by := simplify(s.e); by != "" {
		s.e, s.by = e, by
	} else {
		s.e = e
	}
	if x, ok := s.e.(*hclsyntax.FunctionCallExpr); ok && x.Name == "merge" && s.by == "" {
		return w.merge(x, s.dir)
	}
	if root, _ := refName(s.e); root != "var" && root != "local" {
		return []scoped{s}, true
	}
	in := *w
	if s.dir != w.dir {
		in.dir, in.f, in.only = s.dir, w.c.folder(s.dir), nil
	}
	in.sub = nil
	values, ok := in.resolve(s.e)
	w.steps = in.steps
	if !ok {
		return nil, false
	}
	var out []scoped
	for _, v := range values {
		v.by = cmp.Or(v.by, s.by)
		more, ok := in.open(v)
		if !ok {
			return nil, false
		}
		out = append(out, more...)
	}
	w.steps = in.steps
	return out, true
}

// merge opens merge(a, b, ...) into one map for each set of values its
// arguments can have. A later key replaces an earlier one, as in Terraform.
// The items must come from one folder, which their values are read in.
func (w *valuesWalk) merge(call *hclsyntax.FunctionCallExpr, dir string) ([]scoped, bool) {
	maps := []scoped{{e: &hclsyntax.ObjectConsExpr{SrcRange: call.Range()}, dir: dir}}
	for _, a := range call.Args {
		values, ok := w.open(scoped{e: a, dir: dir})
		if !ok || len(maps)*len(values) > maxMerges {
			return nil, false
		}
		var next []scoped
		for _, m := range maps {
			for _, v := range values {
				items, ok := mapItems(v)
				if !ok {
					return nil, false
				}
				merged := slices.Clone(m.e.(*hclsyntax.ObjectConsExpr).Items)
				if len(items) > 0 && len(merged) > 0 && v.dir != m.dir {
					return nil, false
				}
				for _, it := range items {
					k, _ := staticKey(it.KeyExpr)
					merged = slices.DeleteFunc(merged, func(o hclsyntax.ObjectConsItem) bool {
						old, _ := staticKey(o.KeyExpr)
						return old == k
					})
					merged = append(merged, it)
				}
				at := m.dir
				if len(m.e.(*hclsyntax.ObjectConsExpr).Items) == 0 {
					at = v.dir
				}
				next = append(next, scoped{e: &hclsyntax.ObjectConsExpr{Items: merged, SrcRange: call.Range()}, dir: at})
			}
		}
		maps = next
	}
	return maps, true
}

// maxMerges caps the maps a merge can stand for: one per combination of
// the values of its arguments.
const maxMerges = 64

// mapItems returns the items of a map, with plain keys. A map made from a
// list gets the attribute it was made by as its keys.
func mapItems(m scoped) ([]hclsyntax.ObjectConsItem, bool) {
	if m.by != "" {
		t, ok := m.e.(*hclsyntax.TupleConsExpr)
		if !ok {
			return nil, false
		}
		var out []hclsyntax.ObjectConsItem
		for _, el := range t.Exprs {
			k, ok := plainItem(el, m.by)
			if !ok {
				return nil, false
			}
			out = append(out, hclsyntax.ObjectConsItem{KeyExpr: &hclsyntax.LiteralValueExpr{Val: cty.StringVal(k), SrcRange: el.Range()}, ValueExpr: el})
		}
		return out, true
	}
	obj, ok := m.e.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil, false
	}
	for _, it := range obj.Items {
		if _, ok := staticKey(it.KeyExpr); !ok {
			return nil, false
		}
	}
	return obj.Items, true
}

// variable returns the values var.name can have here, or nil if one of them
// isn't in this codebase.
func (w *valuesWalk) variable(name string) []scoped {
	var out []scoped
	useDefault := false
	loaded := w.c.loaded(w.dir)
	for _, c := range w.c.calls {
		if c.to != w.dir || w.only != nil && !w.only(c) {
			continue
		}
		if a, set := c.args[name]; set {
			out = append(out, scoped{e: a.expr, dir: c.from})
		} else {
			useDefault = true
		}
	}
	if !loaded {
		for _, x := range w.c.inTfvars(w.dir, name) {
			out = append(out, scoped{e: x, dir: w.dir})
		}
		useDefault = len(out) == 0
	}
	if useDefault {
		d := w.f.vars[name].expr
		if d == nil || !loaded && !w.c.stacks[w.dir] && isEmpty(d) {
			return nil
		}
		out = append(out, scoped{e: d, dir: w.dir})
	}
	return out
}

func isEmpty(e hclsyntax.Expression) bool {
	v, diags := e.Value(nil)
	if diags.HasErrors() {
		return false
	}
	if v.IsNull() {
		return true
	}
	if v.Type() == cty.String {
		return strings.TrimSpace(v.AsString()) == ""
	}
	return v.CanIterateElements() && v.LengthInt() == 0
}

// same handles what means the same for a list, a document and an object:
// parentheses, local.X, var.X, both sides of a condition and each try()
// argument.
func (w *valuesWalk) same(e hclsyntax.Expression, depth int, next func(hclsyntax.Expression, int)) bool {
	if w.steps++; depth > maxFollow || w.steps > maxSteps {
		w.cant(e)
		return true
	}
	switch x := e.(type) {
	case *hclsyntax.ParenthesesExpr:
		next(x.Expression, depth+1)
		return true
	case *hclsyntax.ConditionalExpr:
		next(x.TrueResult, depth+1)
		next(x.FalseResult, depth+1)
		return true
	case *hclsyntax.LiteralValueExpr:
		return x.Val.IsNull()
	case *hclsyntax.FunctionCallExpr:
		if x.Name == "try" || x.Name == "coalesce" {
			for _, a := range x.Args {
				next(a, depth+1)
			}
			return true
		}
	}
	values, ok := w.resolve(e)
	if !ok {
		return false
	}
	w.each(values, depth, next)
	return true
}

// each calls next with every value, in the folder it's written in.
func (w *valuesWalk) each(values []scoped, depth int, next func(hclsyntax.Expression, int)) {
	dir, f, only := w.dir, w.f, w.only
	for _, x := range values {
		if x.dir != dir {
			w.dir, w.f, w.only = x.dir, w.c.folder(x.dir), nil
		}
		next(x.e, depth+1)
		w.dir, w.f, w.only = dir, f, only
	}
}

// list reads the list of documents.
func (w *valuesWalk) list(e hclsyntax.Expression, depth int) {
	if w.same(e, depth, w.list) {
		return
	}
	switch x := e.(type) {
	case *hclsyntax.TupleConsExpr:
		for _, d := range x.Exprs {
			w.doc(d, depth+1)
		}
		return
	case *hclsyntax.FunctionCallExpr:
		switch x.Name {
		case "concat", "compact", "coalescelist", "flatten", "tolist":
			for _, a := range x.Args {
				w.list(a, depth+1)
			}
			return
		}
	case *hclsyntax.TemplateExpr, *hclsyntax.TemplateWrapExpr:
		w.doc(e, depth+1) // some wrapper modules take one document
		return
	}
	w.cant(e)
}

// doc reads one YAML document.
func (w *valuesWalk) doc(e hclsyntax.Expression, depth int) {
	if w.same(e, depth, w.doc) {
		return
	}
	switch x := e.(type) {
	case *hclsyntax.TemplateWrapExpr:
		w.doc(x.Wrapped, depth+1)
		return
	case *hclsyntax.TemplateExpr:
		if one := onlyPart(x); one != nil {
			w.doc(one, depth+1)
			return
		}
		w.yaml(render(x), "values text that isn't plain YAML")
		return
	case *hclsyntax.TupleConsExpr: // a list in flatten([...])
		for _, d := range x.Exprs {
			w.doc(d, depth+1)
		}
		return
	case *hclsyntax.FunctionCallExpr:
		switch {
		case (x.Name == "yamlencode" || x.Name == "jsonencode") && len(x.Args) == 1:
			w.object("", x.Args[0], depth+1)
			return
		case (x.Name == "file" || x.Name == "templatefile") && len(x.Args) > 0:
			w.file(x)
			return
		case x.Name == "trimspace" && len(x.Args) == 1:
			w.doc(x.Args[0], depth+1)
			return
		}
	}
	w.cant(e)
}

// onlyPart returns X for "${X}" with nothing but blanks around it.
func onlyPart(t *hclsyntax.TemplateExpr) hclsyntax.Expression {
	var one hclsyntax.Expression
	for _, p := range t.Parts {
		if l, ok := p.(*hclsyntax.LiteralValueExpr); ok && l.Val.Type() == cty.String {
			if strings.TrimSpace(l.Val.AsString()) != "" {
				return nil
			}
			continue
		}
		if one != nil {
			return nil
		}
		one = p
	}
	if _, ok := one.(*hclsyntax.TemplateJoinExpr); ok {
		return nil
	}
	return one
}

// render writes a template out with a stand-in for every value, which
// leaves the names of the settings readable.
func render(e hclsyntax.Expression) string {
	switch x := e.(type) {
	case *hclsyntax.LiteralValueExpr:
		if !x.Val.IsNull() && x.Val.Type() == cty.String {
			return x.Val.AsString()
		}
	case *hclsyntax.TemplateExpr:
		var b strings.Builder
		for _, p := range x.Parts {
			b.WriteString(render(p))
		}
		return b.String()
	case *hclsyntax.ConditionalExpr:
		_, a := x.TrueResult.(*hclsyntax.TemplateExpr)
		_, b := x.FalseResult.(*hclsyntax.TemplateExpr)
		if a && b { // %{ if } ... %{ else } ... %{ endif }, or a ? "x" : "y"
			t, f := render(x.TrueResult), render(x.FalseResult)
			if strings.Contains(t+f, "\n") {
				return t + f
			}
		}
	case *hclsyntax.TemplateJoinExpr:
		if f, ok := x.Tuple.(*hclsyntax.ForExpr); ok {
			return render(f.ValExpr)
		}
	}
	return "x"
}

func (w *valuesWalk) yaml(text, problem string) {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(text), &n); err != nil {
		w.unread = append(w.unread, problem)
		return
	}
	if len(n.Content) == 0 {
		return // empty, or only comments
	}
	if n.Content[0].Kind != yaml.MappingNode {
		if n.Content[0].Tag != "!!null" {
			w.unread = append(w.unread, problem)
		}
		return
	}
	w.node("", n.Content[0], 0)
}

func (w *valuesWalk) node(prefix string, n *yaml.Node, depth int) {
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n.Kind != yaml.MappingNode || len(n.Content) == 0 || depth > maxFollow {
		if prefix != "" {
			w.add(prefix, n.ShortTag() == "!!bool" && strings.EqualFold(n.Value, "false"))
		}
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i].Value
		if k == "<<" {
			w.node(prefix, n.Content[i+1], depth+1)
			continue
		}
		w.node(join(prefix, k), n.Content[i+1], depth+1)
	}
}

func join(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

// object reads the argument of yamlencode.
func (w *valuesWalk) object(prefix string, e hclsyntax.Expression, depth int) {
	if w.same(e, depth, func(e hclsyntax.Expression, d int) { w.object(prefix, e, d) }) {
		return
	}
	switch x := e.(type) {
	case *hclsyntax.ObjectConsExpr:
		if len(x.Items) == 0 && prefix != "" {
			w.add(prefix, false)
		}
		for _, it := range x.Items {
			k, ok := staticKey(it.KeyExpr)
			if !ok {
				if prefix != "" {
					w.add(prefix, false)
				} else {
					w.unread = append(w.unread, "a setting whose name is computed")
				}
				continue
			}
			w.object(join(prefix, k), it.ValueExpr, depth+1)
		}
		return
	case *hclsyntax.FunctionCallExpr:
		if x.Name == "merge" {
			for _, a := range x.Args {
				w.object(prefix, a, depth+1)
			}
			return
		}
		if (x.Name == "yamldecode" || x.Name == "jsondecode") && len(x.Args) == 1 && prefix == "" {
			w.doc(x.Args[0], depth+1)
			return
		}
	}
	if prefix != "" {
		val, diags := e.Value(nil)
		w.add(prefix, !diags.HasErrors() && val.IsKnown() && !val.IsNull() && val.Type() == cty.Bool && val.False())
		return
	}
	w.cant(e)
}

// file reads file(PATH) and templatefile(PATH, ...).
func (w *valuesWalk) file(call *hclsyntax.FunctionCallExpr) {
	p, ok := w.path(call.Args[0])
	if !ok {
		w.unread = append(w.unread, call.Name+"(...) with a path that depends on a variable")
		return
	}
	rel := p
	if r, err := filepath.Rel(w.c.root, p); err == nil {
		rel = filepath.ToSlash(r)
	}
	src, err := readInside(w.c.root, p)
	if err != nil {
		w.unread = append(w.unread, rel+" ("+err.Error()+")")
		return
	}
	text := string(src)
	if call.Name == "templatefile" {
		t, diags := hclsyntax.ParseTemplate(src, p, hcl.InitialPos)
		if diags.HasErrors() {
			w.unread = append(w.unread, rel+" (not a template it can read)")
			return
		}
		text = render(t)
	}
	w.yaml(text, rel+" (not plain YAML)")
}

// path works out "${path.module}/values.yaml". Terraform reads path.root and
// relative paths from the stack's folder, so those count only when this
// folder is the stack.
func (w *valuesWalk) path(e hclsyntax.Expression) (string, bool) {
	isStack := w.c.stacks[w.dir] || !w.c.loaded(w.dir)
	parts := []hclsyntax.Expression{e}
	if t, ok := e.(*hclsyntax.TemplateExpr); ok {
		parts = t.Parts
	}
	var b strings.Builder
	for _, p := range parts {
		if root, _ := refName(p); root == "each" && w.sub != nil {
			s := w.c.text(w.dir, w.sub(p))
			if s == "" {
				return "", false
			}
			b.WriteString(s)
			continue
		}
		switch x := p.(type) {
		case *hclsyntax.LiteralValueExpr:
			if x.Val.IsNull() || x.Val.Type() != cty.String {
				return "", false
			}
			b.WriteString(x.Val.AsString())
		case *hclsyntax.ScopeTraversalExpr:
			switch d := describe(x); {
			case d == "path.module", d == "path.root" && isStack:
				b.WriteString(w.dir)
			default:
				return "", false
			}
		default:
			return "", false
		}
	}
	p := b.String()
	if !filepath.IsAbs(p) {
		if !isStack {
			return "", false
		}
		p = filepath.Join(w.dir, p)
	}
	return filepath.Clean(p), true
}

type plainError string

func (e plainError) Error() string { return string(e) }

// readInside reads a regular file inside root, links followed.
func readInside(root, p string) ([]byte, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return nil, plainError("not found")
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if rel, err := filepath.Rel(root, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, plainError("outside the scanned folder")
	}
	st, err := os.Stat(real)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 {
		return nil, plainError("not a readable file")
	}
	return os.ReadFile(real)
}
