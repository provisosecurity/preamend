package upgrade

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// A release with for_each = local.charts is one release per item. Each gets
// its own copy, in which each.value.version reads local.charts["x"].version,
// so everything that follows references works on it as it is.

// expand returns one release per item of r's for_each, or r itself if its
// chart doesn't depend on the item or the map can't be read.
func (c *codebase) expand(r Release) []Release {
	uses := func(e hclsyntax.Expression) bool {
		root, _ := refName(e)
		return root == "each" || triesEach(e)
	}
	if r.forEach == nil || !uses(r.chartRef) && !uses(r.repoRef) && !uses(r.versionRef) {
		return []Release{r}
	}
	dir := filepath.Dir(r.File)
	block, labels := "resource", []string{"helm_release", r.Name}
	if r.Wrapper {
		block, labels = "module", []string{r.Name}
	}
	// A space keeps it apart from real locals.
	name := "for_each " + strings.Join(append(labels, filepath.Base(r.File)), ".")
	f := c.folder(dir)
	f.locals[name] = r.forEach
	f.pins[name] = Pin{Block: block, Name: strings.Join(labels, "."), Attr: "for_each"}
	r.each = name
	keys := c.keysOf(dir, r.sub(eachValue(r.forEach.Range())))
	if len(keys) == 0 {
		return []Release{r}
	}
	var out []Release
	for _, k := range keys {
		x := r
		x.EachKey, x.item = k, k
		if _, value, ok := fromList(k); ok {
			x.EachKey = value
		}
		x.chartRef, x.repoRef, x.versionRef = x.sub(r.chartRef), x.sub(r.repoRef), x.sub(r.versionRef)
		out = append(out, x)
	}
	return out
}

// eachValue is the expression each.value.
func eachValue(at hcl.Range) hclsyntax.Expression {
	return &hclsyntax.ScopeTraversalExpr{SrcRange: at, Traversal: hcl.Traversal{
		hcl.TraverseRoot{Name: "each", SrcRange: at}, hcl.TraverseAttr{Name: "value", SrcRange: at}}}
}

// sub replaces each.key and each.value in e by what they are for this item.
// Without an EachKey, each.value is the whole map.
func (r Release) sub(e hclsyntax.Expression) hclsyntax.Expression {
	switch x := e.(type) {
	case *hclsyntax.FunctionCallExpr:
		if !triesEach(x) {
			return e
		}
		call := *x
		call.Args = slices.Clone(x.Args)
		for i, a := range call.Args {
			call.Args[i] = r.sub(a)
		}
		return &call
	case *hclsyntax.ScopeTraversalExpr:
		root, name := refName(e)
		if root != "each" || r.each == "" {
			return e
		}
		at := x.SrcRange
		if name == "key" {
			return &hclsyntax.LiteralValueExpr{Val: cty.StringVal(r.EachKey), SrcRange: at}
		}
		t := hcl.Traversal{hcl.TraverseRoot{Name: "local", SrcRange: at}, hcl.TraverseAttr{Name: r.each, SrcRange: at}}
		if r.EachKey != "" {
			t = append(t, hcl.TraverseIndex{Key: cty.StringVal(r.item), SrcRange: at})
		}
		return &hclsyntax.ScopeTraversalExpr{Traversal: append(t, x.Traversal[2:]...), SrcRange: at}
	}
	return e
}

// triesEach reports whether e is try(each..., something).
func triesEach(e hclsyntax.Expression) bool {
	x, ok := e.(*hclsyntax.FunctionCallExpr)
	if !ok || x.Name != "try" || len(x.Args) == 0 {
		return false
	}
	root, _ := refName(x.Args[0])
	return root == "each"
}

// keysOf lists the keys of the map e stands for, in every module call. It
// returns nothing if one of them isn't plain.
func (c *codebase) keysOf(dir string, e hclsyntax.Expression) []string {
	values, ok := c.walk(dir, nil).resolve(e)
	if !ok {
		return nil
	}
	var keys []string
	for _, v := range values {
		if v.by != "" {
			for _, el := range elements(v.e) {
				k, ok := plainItem(el, v.by)
				if !ok {
					return nil
				}
				if k = inList(v.by, k); !slices.Contains(keys, k) {
					keys = append(keys, k)
				}
			}
			continue
		}
		obj, ok := v.e.(*hclsyntax.ObjectConsExpr)
		if !ok {
			return nil
		}
		for _, it := range obj.Items {
			k, static := staticKey(it.KeyExpr)
			if !static {
				return nil
			}
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// simplify removes what doesn't change the items of a map: parentheses,
// on ? map : {}, and { for k, v in map : k => v if ... }, which only leaves
// items out. { for c in list : c.name => c } becomes the list, and by is name.
func simplify(e hclsyntax.Expression) (_ hclsyntax.Expression, by string) {
	empty := func(e hclsyntax.Expression) bool {
		o, ok := e.(*hclsyntax.ObjectConsExpr)
		return ok && len(o.Items) == 0
	}
	is := func(e hclsyntax.Expression, name string) bool {
		t, ok := e.(*hclsyntax.ScopeTraversalExpr)
		return ok && name != "" && len(t.Traversal) == 1 && t.Traversal.RootName() == name
	}
	for {
		switch x := e.(type) {
		case *hclsyntax.ParenthesesExpr:
			e = x.Expression
			continue
		case *hclsyntax.ConditionalExpr:
			if empty(x.FalseResult) {
				e = x.TrueResult
				continue
			}
			if empty(x.TrueResult) {
				e = x.FalseResult
				continue
			}
		case *hclsyntax.ForExpr:
			if is(x.KeyExpr, x.KeyVar) && is(x.ValExpr, x.ValVar) && !x.Group {
				e = x.CollExpr
				continue
			}
			if root, name := refName(x.KeyExpr); by == "" && root == x.ValVar && is(x.ValExpr, x.ValVar) && !x.Group &&
				len(x.KeyExpr.(*hclsyntax.ScopeTraversalExpr).Traversal) == 2 {
				e, by = x.CollExpr, name
				continue
			}
		}
		return e, by
	}
}

// inList is the key of a map made from a list: the item whose attribute by
// is value. Nobody can type the zero bytes, so it's no real key.
func inList(by, value string) string { return "\x00" + by + "\x00" + value }

func fromList(key string) (by, value string, ok bool) {
	if rest, found := strings.CutPrefix(key, "\x00"); found {
		return strings.Cut(rest, "\x00")
	}
	return "", "", false
}

// elements returns the items of a list, or the values of an object.
func elements(e hclsyntax.Expression) []hclsyntax.Expression {
	switch x := e.(type) {
	case *hclsyntax.TupleConsExpr:
		return x.Exprs
	case *hclsyntax.ObjectConsExpr:
		var out []hclsyntax.Expression
		for _, it := range x.Items {
			out = append(out, it.ValueExpr)
		}
		return out
	}
	return nil
}

// plainItem returns the attribute name of object e if it's a plain string.
func plainItem(e hclsyntax.Expression, name string) (string, bool) {
	v, ok := item(e, name)
	if !ok || v == nil {
		return "", false
	}
	if _, quoted := v.(*hclsyntax.TemplateExpr); !quoted {
		return "", false
	}
	return staticKey(v)
}
