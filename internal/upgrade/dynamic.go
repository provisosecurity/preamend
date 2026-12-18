package upgrade

import (
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// A dynamic "set" block writes one set block per item of its for_each. Its
// names are read like a for_each release's: the map is found the same way,
// and set.key and set.value stand for each item in turn.

// iteration is one item of a dynamic block: its iterator's name, key and
// value.
type iteration struct {
	name, key string
	value     scoped
}

// dynamicSet adds the names a dynamic "set" block writes. It adds nothing
// and returns false if one of them can't be read, so none is guessed.
func (w *valuesWalk) dynamicSet(b *hclsyntax.Block) bool {
	iter := b.Labels[0]
	if a := b.Body.Attributes["iterator"]; a != nil {
		iter = hcl.ExprAsKeyword(a.Expr)
	}
	var content *hclsyntax.Body
	for _, in := range b.Body.Blocks {
		if in.Type == "content" {
			content = in.Body
		}
	}
	each := b.Body.Attributes["for_each"]
	if each == nil || iter == "" || content == nil || content.Attributes["name"] == nil {
		return false
	}
	e := each.Expr
	if w.sub != nil {
		e = w.sub(e)
	}
	maps, ok := w.open(scoped{e: e, dir: w.dir})
	if !ok {
		return false
	}
	var names []string
	var off []bool
	for _, m := range maps {
		items, ok := entries(m)
		if !ok {
			return false
		}
		for _, it := range items {
			it.name = iter
			name, ok := w.textOf(content.Attributes["name"].Expr, it)
			if !ok {
				return false
			}
			names, off = append(names, name), append(off, w.falseIn(content.Attributes["value"], it))
		}
	}
	for i, n := range names {
		w.add(n, off[i])
	}
	return true
}

// entries lists the items of a for_each: a map's keys, a list's indexes,
// or for a map made from a list, the attribute it was made by.
func entries(m scoped) ([]iteration, bool) {
	var out []iteration
	switch x := m.e.(type) {
	case *hclsyntax.ObjectConsExpr:
		if m.by != "" {
			return nil, false
		}
		for _, it := range x.Items {
			k, ok := staticKey(it.KeyExpr)
			if !ok {
				return nil, false
			}
			out = append(out, iteration{key: k, value: scoped{e: it.ValueExpr, dir: m.dir}})
		}
	case *hclsyntax.TupleConsExpr:
		for i, el := range x.Exprs {
			k := strconv.Itoa(i)
			if m.by != "" {
				var ok bool
				if k, ok = plainItem(el, m.by); !ok {
					return nil, false
				}
			}
			out = append(out, iteration{key: k, value: scoped{e: el, dir: m.dir}})
		}
	default:
		return nil, false
	}
	return out, true
}

// textOf returns the plain string e stands for in this item, such as
// "a.${set.key}". Every value it can have must be the same.
func (w *valuesWalk) textOf(e hclsyntax.Expression, it iteration) (string, bool) {
	switch x := e.(type) {
	case *hclsyntax.TemplateWrapExpr:
		return w.textOf(x.Wrapped, it)
	case *hclsyntax.TemplateExpr:
		var b strings.Builder
		for _, p := range x.Parts {
			if l, ok := p.(*hclsyntax.LiteralValueExpr); ok && !l.Val.IsNull() && l.Val.Type() == cty.String {
				b.WriteString(l.Val.AsString())
				continue
			}
			s, ok := w.textOf(p, it)
			if !ok {
				return "", false
			}
			b.WriteString(s)
		}
		return b.String(), b.Len() > 0
	}
	values, ok := w.bind(e, it)
	found := ""
	for _, v := range values {
		s := w.c.text(v.dir, v.e)
		if s == "" || found != "" && s != found {
			return "", false
		}
		found = s
	}
	return found, ok && found != ""
}

// falseIn reports whether a, the set's value, is plainly false in this
// item, as isFalse does for a set block.
func (w *valuesWalk) falseIn(a *hclsyntax.Attribute, it iteration) bool {
	if a == nil {
		return false
	}
	values, ok := w.bind(a.Expr, it)
	for _, v := range values {
		if !isFalse(v.e) {
			return false
		}
	}
	return ok && len(values) > 0
}

// bind returns what e is in this item: set.key is the key, set.value.x
// is followed into the item. Anything else is left as it is.
func (w *valuesWalk) bind(e hclsyntax.Expression, it iteration) ([]scoped, bool) {
	t, ok := e.(*hclsyntax.ScopeTraversalExpr)
	if !ok || t.Traversal.RootName() != it.name {
		if w.sub != nil {
			e = w.sub(e)
		}
		return []scoped{{e: e, dir: w.dir}}, true
	}
	root, name := refName(e)
	switch {
	case root == "":
		return nil, false
	case name == "key" && len(t.Traversal) == 2:
		return []scoped{{e: &hclsyntax.LiteralValueExpr{Val: cty.StringVal(it.key), SrcRange: t.SrcRange}, dir: w.dir}}, true
	case name == "value":
		keys, ok := keysAfter(e)
		if !ok {
			return nil, false
		}
		return w.into([]scoped{it.value}, keys)
	}
	return nil, false
}
