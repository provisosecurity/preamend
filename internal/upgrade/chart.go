package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// chart is the part of a packaged chart that says which settings work: its
// default values, its templates and its subcharts.
type chart struct {
	flat map[string]any
	text string            // templates and other files that may use a value
	deps map[string]string // the key a subchart's values sit under -> its name
	subs map[string]*chart // by name; absent when packed in a way we don't read
	crds map[string]string // in the chart's own crds folder: name -> spec, without descriptions
	off  map[string]string // subchart key -> the setting that turns it on, when it's off by default
}

const maxUnpackedBytes = 128 << 20

func readChart(tgz []byte) (*chart, error) {
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, fmt.Errorf("chart is not gzip: %w", err)
	}
	files := map[string][]byte{}
	tr := tar.NewReader(io.LimitReader(zr, maxUnpackedBytes))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		// The top folder is usually the chart name, but not always.
		_, name, ok := strings.Cut(path.Clean(h.Name), "/")
		if !ok || h.Typeflag != tar.TypeReg || !wanted(name) {
			continue
		}
		if files[name], err = io.ReadAll(io.LimitReader(tr, 4<<20)); err != nil {
			return nil, err
		}
	}
	if files["values.yaml"] == nil {
		return nil, errors.New("chart has no values.yaml")
	}
	return buildChart(files, 0)
}

var subchartDirs = regexp.MustCompile(`^(charts/[^/]+/)+`)

func wanted(name string) bool {
	switch path.Base(name) {
	case "README.md", "CHANGELOG.md", "values.schema.json", "Chart.lock":
		return false
	}
	name = subchartDirs.ReplaceAllString(name, "")
	return strings.HasPrefix(name, "crds/") || !strings.Contains(name, "/crds/")
}

func buildChart(files map[string][]byte, depth int) (*chart, error) {
	c := &chart{flat: map[string]any{}, deps: map[string]string{}, subs: map[string]*chart{}, crds: map[string]string{}, off: map[string]string{}}
	var vals map[string]any
	if err := yaml.Unmarshal(files["values.yaml"], &vals); err != nil {
		return nil, err
	}
	flatten("", vals, c.flat)
	below := map[string]map[string][]byte{}
	var text strings.Builder
	for name, b := range files {
		if rest, ok := strings.CutPrefix(name, "charts/"); ok {
			if sub, file, ok := strings.Cut(rest, "/"); ok {
				if below[sub] == nil {
					below[sub] = map[string][]byte{}
				}
				below[sub][file] = b
			}
			continue
		}
		if strings.HasPrefix(name, "crds/") {
			readCRDs(b, c.crds)
			continue
		}
		if name == "Chart.yaml" || name == "requirements.yaml" {
			var meta struct {
				Dependencies []struct{ Name, Alias, Condition string }
			}
			_ = yaml.Unmarshal(b, &meta)
			for _, d := range meta.Dependencies {
				key := d.Alias
				if key == "" {
					key = d.Name
				}
				c.deps[key] = d.Name
				if on, _, _ := strings.Cut(d.Condition, ","); c.flat[on] == false {
					c.off[key] = on
				}
			}
			continue
		}
		// values.yaml counts too: some charts run its strings as templates.
		text.Write(b)
		text.WriteByte('\n')
	}
	c.text = indexCall.ReplaceAllStringFunc(text.String(), func(s string) string {
		m := indexCall.FindStringSubmatch(s)
		return ".Values" + m[1] + "." + strings.Join(strings.Fields(strings.ReplaceAll(m[2], `"`, "")), ".")
	})
	for name, fs := range below {
		if _, listed := c.deps[name]; !listed && !slices.Contains(slices.Collect(maps.Values(c.deps)), name) {
			c.deps[name] = name
		}
		if depth < 3 {
			if sub, err := buildChart(fs, depth+1); err == nil {
				c.subs[name] = sub
			}
		}
	}
	return c, nil
}

var (
	// index .Values "a" "b" is .Values.a.b.
	indexCall = regexp.MustCompile(`index\s+\$?\.Values((?:\.\w+)*)((?:\s+"[^"\s]+")+)`)
	action    = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	// An action with one of these may hand a whole map on, so every
	// setting in it still counts.
	passesOn = regexp.MustCompile(`\b(toYaml|toYamlPretty|toJson|toPrettyJson|toRawJson|toToml|tpl|include|template|merge|mergeOverwrite|dict|range|with|set|deepCopy|omit|pick)\b|:=|\s=\s`)
)

// readCRDs adds the CustomResourceDefinitions in a file to out.
func readCRDs(b []byte, out map[string]string) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     any
		}
		if err := dec.Decode(&d); err != nil {
			return // the end, or nothing more that can be read
		}
		if d.Kind == "CustomResourceDefinition" {
			dropDescriptions(d.Spec)
			spec, _ := yaml.Marshal(d.Spec)
			out[d.Metadata.Name] = string(spec)
		}
	}
}

// dropDescriptions removes help texts, which change often and break nothing.
func dropDescriptions(v any) {
	switch v := v.(type) {
	case map[string]any:
		if _, text := v["description"].(string); text {
			delete(v, "description")
		}
		for _, x := range v {
			dropDescriptions(x)
		}
	case []any:
		for _, x := range v {
			dropDescriptions(x)
		}
	}
}

// allCRDs are the CRDs Helm would install with the chart: its own and those
// of its subcharts, except ones that are off and that the release, by
// touches, doesn't turn on.
func (c *chart) allCRDs(touches func(key string) bool) map[string]string {
	out := maps.Clone(c.crds)
	for key, name := range c.deps {
		on, off := c.off[key]
		if sub := c.subs[name]; sub != nil && (!off || touches(on)) {
			maps.Copy(out, sub.allCRDs(func(k string) bool { return touches(key + "." + k) }))
		}
	}
	return out
}

// works reports whether the chart does something with the setting: it's in
// the default values, in a map that takes any key, or used by a template.
// When it can't tell, it says yes: a false alarm costs more than a miss.
func (c *chart) works(key string) bool {
	if under(c.flat, key) {
		return true
	}
	first, rest, nested := strings.Cut(key, ".")
	if first == "global" {
		return true
	}
	if name, dep := c.deps[first]; dep {
		sub := c.subs[name]
		if !nested || sub == nil || rest == "enabled" || sub.works(rest) {
			return true
		}
	}
	return c.inOpenMap(key) || c.uses(key)
}

// clearlyWorks is works without the guesses: it's what the old chart must
// show before a setting the new one ignores is reported.
func (c *chart) clearlyWorks(key string) bool {
	first, rest, nested := strings.Cut(key, ".")
	if name, dep := c.deps[first]; dep && nested && c.subs[name] != nil && c.subs[name].clearlyWorks(rest) {
		return true
	}
	return first != "global" && (under(c.flat, key) || c.inOpenMap(key) || mentions(c.text, ".Values."+key))
}

// inOpenMap reports whether key is inside a map that's empty by default,
// such as podAnnotations: {}, which takes any key.
func (c *chart) inOpenMap(key string) bool {
	for p := parent(key); p != ""; p = parent(p) {
		if v, leaf := c.flat[p]; leaf {
			m, isMap := v.(map[string]any)
			return v == nil || isMap && len(m) == 0
		}
	}
	return false
}

func parent(key string) string {
	i := strings.LastIndex(key, ".")
	if i < 0 {
		return ""
	}
	return key[:i]
}

// uses looks for the setting in the templates.
func (c *chart) uses(key string) bool {
	if mentions(c.text, ".Values."+key) {
		return true
	}
	for p := parent(key); p != ""; p = parent(p) {
		if !strings.Contains(c.text, ".Values."+p) {
			continue
		}
		whole := regexp.MustCompile(`\.Values\.` + regexp.QuoteMeta(p) + `(?:[^.\w-]|$)`)
		for _, a := range action.FindAllString(c.text, -1) {
			if whole.MatchString(a) && passesOn.MatchString(a) {
				return true
			}
		}
	}
	return false
}

// mentions reports whether ref is in text as a whole name, or as the start
// of a longer one.
func mentions(text, ref string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], ref)
		if j < 0 {
			return false
		}
		i += j + len(ref)
		if i == len(text) || !isWord(text[i]) {
			return true
		}
	}
}

func isWord(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
