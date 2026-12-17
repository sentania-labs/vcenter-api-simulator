package scenario

import (
	"fmt"
	"math"
	"reflect"
	"strconv"

	"gopkg.in/yaml.v3"
)

// numberProblems finds what the YAML decoder reads without complaint where
// a number belongs and should not: a datacenter's clusters: with no value,
// which is what a file cut off there looks like, and a fraction for a whole
// number, which it would round down. top is the document's top mapping.
func numberProblems(top *yaml.Node) []Problem {
	var out []Problem
	var walk func(n *yaml.Node, key string, t reflect.Type)
	walk = func(n *yaml.Node, key string, t reflect.Type) {
		t = base(t)
		if t == nil {
			return
		}
		switch n.Kind {
		case yaml.ScalarNode:
			if t.Kind() < reflect.Int || t.Kind() > reflect.Uint64 {
				return
			}
			if n.ShortTag() == "!!null" && key == "clusters" {
				out = append(out, Problem{Line: n.Line, Msg: "clusters has no value. Give the number of clusters; if the file was cut off here, the rest of it is missing."})
			}
			if f, err := strconv.ParseFloat(n.Value, 64); n.ShortTag() == "!!float" && err == nil && f != math.Trunc(f) {
				out = append(out, Problem{Line: n.Line, Msg: fmt.Sprintf("%s: %s is not a whole number.", key, n.Value)})
			}
		case yaml.SequenceNode:
			if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
				for _, c := range n.Content {
					walk(c, key, t.Elem())
				}
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				vt, _ := childType(t, n.Content[i].Value)
				walk(n.Content[i+1], n.Content[i].Value, vt)
			}
		}
	}
	walk(top, "", reflect.TypeOf(Scenario{}))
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
