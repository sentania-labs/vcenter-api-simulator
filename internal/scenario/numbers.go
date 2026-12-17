package scenario

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"
)

// numberProblems finds what the YAML decoder reads without complaint where
// a number belongs and should not: a datacenter's clusters: with no value,
// which is what a file cut off there looks like, and a fraction for a whole
// number, which it would round down. A value an alias (*name) or a merge
// key (<<) brings in is checked as the kind of value it is used as, and
// the problem is at the line where it is used. top is the document's top
// mapping.
func numberProblems(top *yaml.Node) []Problem {
	var out []Problem
	type use struct {
		n    *yaml.Node
		t    reflect.Type
		line int
		key  string
	}
	// what an alias repeats is read once for each place and kind of use,
	// however many aliases lead there
	seen := map[use]bool{}
	said := map[string]bool{}
	say := func(line int, msg string) {
		if k := strconv.Itoa(line) + msg; !said[k] {
			said[k] = true
			out = append(out, Problem{Line: line, Msg: msg})
		}
	}
	var walk func(n *yaml.Node, key string, t reflect.Type, line, depth int)
	// fields reads a mapping's settings as the decoder does: one written
	// in the mapping wins over a merged one, and an earlier merge over a
	// later. taken holds the settings already given.
	var fields func(n *yaml.Node, t reflect.Type, line, depth int, taken map[string]bool)
	fields = func(n *yaml.Node, t reflect.Type, line, depth int, taken map[string]bool) {
		for n != nil && n.Kind == yaml.AliasNode && depth <= maxDepth {
			if line == 0 {
				line = n.Line
			}
			n, depth = n.Alias, depth+1
		}
		if n == nil || depth > maxDepth {
			return
		}
		switch n.Kind {
		case yaml.SequenceNode: // a list of mappings to merge
			for _, c := range n.Content {
				fields(c, t, line, depth+1, taken)
			}
		case yaml.MappingNode:
			var merges [][2]*yaml.Node // the << key and what it merges
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				for d := 0; k.Kind == yaml.AliasNode && k.Alias != nil && d < maxDepth; d++ {
					k = k.Alias
				}
				if k.Kind != yaml.ScalarNode {
					continue
				}
				if k.Value == "<<" && (k.Tag == "" || k.Tag == "!!merge") {
					merges = append(merges, [2]*yaml.Node{n.Content[i], v})
					continue
				}
				if taken[k.Value] {
					continue
				}
				taken[k.Value] = true
				vt, _ := childType(t, k.Value)
				walk(v, k.Value, vt, line, depth+1)
			}
			for _, m := range merges {
				at := line
				if at == 0 {
					at = m[0].Line
				}
				fields(m[1], t, at, depth+1, taken)
			}
		}
	}
	walk = func(n *yaml.Node, key string, t reflect.Type, line, depth int) {
		t = base(t)
		for n != nil && n.Kind == yaml.AliasNode && depth <= maxDepth {
			if line == 0 {
				line = n.Line
			}
			n, depth = n.Alias, depth+1
		}
		if t == nil || n == nil || depth > maxDepth {
			return
		}
		at := line
		if at == 0 {
			at = n.Line
		}
		if line != 0 {
			u := use{n, t, line, key}
			if seen[u] {
				return
			}
			seen[u] = true
		}
		switch n.Kind {
		case yaml.ScalarNode:
			if t.Kind() < reflect.Int || t.Kind() > reflect.Uint64 {
				return
			}
			if n.ShortTag() == "!!null" && key == "clusters" {
				say(at, "clusters has no value. Give the number of clusters; if the file was cut off here, the rest of it is missing.")
			}
			if f, err := strconv.ParseFloat(n.Value, 64); n.ShortTag() == "!!float" && err == nil && f != math.Trunc(f) {
				say(at, fmt.Sprintf("%s: %s is not a whole number.", key, n.Value))
			}
		case yaml.SequenceNode:
			if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
				for _, c := range n.Content {
					walk(c, key, t.Elem(), line, depth+1)
				}
			}
		case yaml.MappingNode:
			fields(n, t, line, depth, map[string]bool{})
		}
	}
	walk(top, "", reflect.TypeOf(Scenario{}), 0, 0)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

// checkNumbers is numberProblems for a scenario file, as an error.
func checkNumbers(b []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(b, &root); err != nil || len(root.Content) == 0 {
		return nil // the strict decode has already said what is wrong
	}
	if probs := numberProblems(root.Content[0]); len(probs) > 0 {
		return fmt.Errorf("scenario: line %d: %s", probs[0].Line, probs[0].Msg)
	}
	return nil
}
