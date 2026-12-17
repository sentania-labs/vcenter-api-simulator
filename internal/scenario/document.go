package scenario

// The scenario as one YAML document in the file format: what the console's
// "Configuration as YAML" page shows, and reads back with every problem
// tied to a line. The same document works as a -scenario file.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Problem is one thing wrong with a document: the line it is on (from 1),
// the setting as a path (clusters[dc-01/cluster-02].host.threads), and what
// is wrong, in a sentence.
type Problem struct {
	Line int    `json:"line"`
	Key  string `json:"key,omitempty"`
	Msg  string `json:"msg"`
}

// deploymentKeys are the settings a document shown in the console never
// carries: they hold passwords, password references and key files, and come
// from the deployment.
var deploymentKeys = map[string]bool{"auth": true, "tls": true}

// Document renders s in the file format, with header as comment lines at
// the top. Only what is set is written: a value left out means the same as
// its zero value, except where the format gives zero a meaning (perHost: 0,
// dedup: false and the like), and those are kept. The caller strips what
// must not be shown.
func Document(s *Scenario, header []string) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	if len(root.Content) == 0 {
		return nil, errors.New("scenario: nothing to write")
	}
	tidy(root.Content[0], "", reflect.TypeOf(Scenario{}))
	var head []string
	for _, h := range header {
		head = append(head, strings.TrimSpace("# "+h))
	}
	root.Content[0].HeadComment = strings.Join(head, "\n")
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// tidy turns the JSON form of a scenario into block YAML: no flow style or
// quotes beyond what a value needs, numeric VM numbers as numbers in
// order, times as times, and nothing empty that means nothing. t is the Go
// type the node was written from: an empty group that a pointer or a map
// entry holds is set, and setting it means something (vmsPerHost: {min: 0,
// max: 0} is no VMs, not the default), so it stays.
func tidy(n *yaml.Node, key string, t reflect.Type) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	n.Style = 0
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!str" && (key == "from" || key == "to") {
			if _, err := time.Parse(time.RFC3339Nano, n.Value); err == nil {
				n.Tag = "!!timestamp"
			}
		}
	case yaml.SequenceNode:
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for _, c := range n.Content {
			tidy(c, "", elem)
		}
		// a list of numbers or words stays on one line, as people write it
		flow := len(n.Content) > 0
		for _, c := range n.Content {
			if c.Kind != yaml.ScalarNode {
				flow = false
			}
		}
		if flow {
			n.Style = yaml.FlowStyle
		}
	case yaml.MappingNode:
		var kept []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			k.Style = 0
			vt, held := childType(t, k.Value)
			tidy(v, k.Value, vt)
			if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
				continue
			}
			if (v.Kind == yaml.MappingNode || v.Kind == yaml.SequenceNode) && len(v.Content) == 0 {
				if !held || v.Kind != yaml.MappingNode {
					continue
				}
				// set but empty: write it out so it reads back set
				v.Style = yaml.FlowStyle
				if base(vt) == reflect.TypeOf(Range{}) {
					v.Content = []*yaml.Node{
						{Kind: yaml.ScalarNode, Value: "min"}, {Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"},
						{Kind: yaml.ScalarNode, Value: "max"}, {Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"}}
				}
			}
			kept = append(kept, k, v)
		}
		n.Content = kept
		if key == "vmRoles" {
			type pair struct {
				n    int
				k, v *yaml.Node
			}
			var ps []pair
			for i := 0; i+1 < len(n.Content); i += 2 {
				num, _ := strconv.Atoi(n.Content[i].Value)
				n.Content[i].Tag = "!!int"
				ps = append(ps, pair{num, n.Content[i], n.Content[i+1]})
			}
			sort.Slice(ps, func(i, j int) bool { return ps[i].n < ps[j].n })
			n.Content = n.Content[:0]
			for _, p := range ps {
				n.Content = append(n.Content, p.k, p.v)
			}
		}
		if (key == "snapshotAgeDays" || key == "vmsPerHost" || key == "domWorlds") && len(n.Content) <= 4 {
			n.Style = yaml.FlowStyle
		}
	}
}

func base(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// childType is the Go type of the value under key in a value of type t,
// as JSON writes it, and whether an empty one there is still set: a
// pointer that is not nil, or an entry of a map.
func childType(t reflect.Type, key string) (reflect.Type, bool) {
	t = base(t)
	if t == nil {
		return nil, false
	}
	switch t.Kind() {
	case reflect.Map:
		return t.Elem(), true
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if f.Anonymous && name == "" {
				if ft, held := childType(f.Type, key); ft != nil {
					return ft, held
				}
				continue
			}
			if name == "" {
				name = f.Name
			}
			if name == key {
				return f.Type, f.Type.Kind() == reflect.Pointer
			}
		}
	}
	return nil, false
}

// Doc is a document as read, kept to say which line a problem is on.
type Doc struct {
	top *yaml.Node
	// lines indexes, once, what is on each line: every key and list item
	// with its path, in document order
	lines map[int][]spot
	// uses lists where each anchored value is used through an alias
	uses map[*yaml.Node][]spot
}

// spot is a key or a list item on a line: its path, its key, its value
// when that is one scalar, the node and the Go type the scenario reads it
// into (nil when not known).
type spot struct {
	line             int
	path, key, value string
	n                *yaml.Node
	t                reflect.Type
}

// Limits on what is read before the strict decode: the decoder compares
// the keys of a mapping pairwise and expands aliases, so a short document
// could otherwise cost far more than its size.
const (
	maxNodes    = 200_000 // nodes, counting each alias as what it expands to
	maxDepth    = 64
	maxKeyPairs = 20_000_000 // sum over mappings of keys squared
	maxProblems = 50
)

// ReadDocument decodes a document strictly, as a scenario file is read: an
// unknown or repeated setting and a value of the wrong kind are problems,
// each with its line. The scenario is not validated; Locate places what
// Validate says. doc is nil when the YAML itself cannot be read.
func ReadDocument(b []byte) (*Scenario, *Doc, []Problem) { return ReadDocumentRefusing(b, nil) }

// ReadDocumentRefusing is ReadDocument for a document that may not carry
// the top-level settings in refuse (name: what to say instead). They are
// found in the document's structure before any value is decoded, also
// when a merge key (<<) brings them in, and nothing of their values is
// quoted back.
func ReadDocumentRefusing(b []byte, refuse map[string]string) (*Scenario, *Doc, []Problem) {
	first := yaml.NewDecoder(bytes.NewReader(b))
	var root yaml.Node
	if err := first.Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, []Problem{syntaxProblem(err, b)}
	}
	if len(root.Content) == 0 || (root.Content[0].Kind == yaml.ScalarNode && root.Content[0].Tag == "!!null") {
		return nil, nil, []Problem{{Line: 1, Msg: "The document is empty. It needs at least seed: and datacenters:."}}
	}
	// one document only: a second one, readable or not, is a mistake here
	var more yaml.Node
	switch err := first.Decode(&more); {
	case err == nil:
		return nil, nil, []Problem{{Line: max(more.Line, 1), Msg: "This is a second document (after ---). Give one document only."}}
	case !errors.Is(err, io.EOF):
		p := syntaxProblem(err, b)
		p.Msg = "After ---, a second document starts, and it cannot be read. Give one document only. " + p.Msg
		return nil, nil, []Problem{p}
	}
	top := root.Content[0]
	if top.Kind != yaml.MappingNode {
		return nil, nil, []Problem{{Line: top.Line, Msg: "The document must be settings, one per line, starting with seed:."}}
	}
	if p, ok := budget(top); !ok {
		return nil, nil, []Problem{p}
	}
	d := &Doc{top: top}
	d.index()
	if probs := refused(top, refuse); len(probs) > 0 {
		return nil, d, probs
	}
	var s Scenario
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	err := dec.Decode(&s)
	if err == nil {
		if probs := numberProblems(top); len(probs) > 0 {
			for i := range probs {
				probs[i].Key = d.pathAt(probs[i].Line)
			}
			return nil, d, Capped(probs)
		}
		return &s, d, nil
	}
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return nil, d, []Problem{syntaxProblem(err, b)}
	}
	var out []Problem
	skipped := true // only unknown settings, which the decoder passes over
	seen := map[string]int{}
	for _, e := range te.Errors {
		seen[e]++
		out = append(out, d.typeProblem(e, seen[e]-1))
		if m := lineRe.FindStringSubmatch(e); m == nil || !unknownRe.MatchString(m[2]) {
			skipped = false
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	out = Capped(out)
	if skipped {
		// the rest was read as written, so it can still be checked
		return &s, d, out
	}
	return nil, d, out
}

// Capped keeps the first problems and says how many more there are.
func Capped(probs []Problem) []Problem {
	if len(probs) <= maxProblems {
		return probs
	}
	n := len(probs) - maxProblems
	last := probs[maxProblems-1].Line
	out := append(probs[:maxProblems:maxProblems], Problem{Line: last, Msg: fmt.Sprintf("And %d more %s after this one. Fix these and press Validate again.", n, map[bool]string{true: "problem", false: "problems"}[n == 1])})
	return out
}

// budget measures the document's structure and says whether it is small
// enough to decode: nodes with aliases expanded, depth and the key
// comparisons of every mapping.
func budget(top *yaml.Node) (Problem, bool) {
	size := map[*yaml.Node]int{}
	var pairs int
	tooBig := Problem{Line: 1, Msg: fmt.Sprintf("The document is too large or too deeply nested to read: it may have at most %s values, counting what each alias (*name) repeats, and %d levels.", group(maxNodes), maxDepth)}
	var walk func(n *yaml.Node, depth int) (int, bool)
	walk = func(n *yaml.Node, depth int) (int, bool) {
		if depth > maxDepth {
			return 0, false
		}
		if v, ok := size[n]; ok {
			return v, true
		}
		size[n] = maxNodes + 1 // a node met again while still inside it: a cycle
		total := 1
		if n.Kind == yaml.AliasNode && n.Alias != nil {
			v, ok := walk(n.Alias, depth+1)
			if !ok {
				return 0, false
			}
			total += v
		}
		if n.Kind == yaml.MappingNode {
			k := len(n.Content) / 2
			pairs += k * k
			if pairs > maxKeyPairs {
				return 0, false
			}
		}
		for _, c := range n.Content {
			v, ok := walk(c, depth+1)
			if !ok {
				return 0, false
			}
			total += v
			if total > maxNodes {
				return 0, false
			}
		}
		size[n] = total
		return total, total <= maxNodes
	}
	if _, ok := walk(top, 0); !ok {
		return tooBig, false
	}
	return Problem{}, true
}

// refused is a problem for each refused top-level setting, whether written
// as a key or brought in by a merge key.
func refused(top *yaml.Node, refuse map[string]string) []Problem {
	if len(refuse) == 0 {
		return nil
	}
	var out []Problem
	said := map[string]bool{}
	var keys func(m *yaml.Node, line, depth int)
	keys = func(m *yaml.Node, line, depth int) {
		for m != nil && m.Kind == yaml.AliasNode && depth < maxDepth {
			m, depth = m.Alias, depth+1
		}
		if m == nil || depth > maxDepth {
			return
		}
		switch m.Kind {
		case yaml.SequenceNode:
			for _, c := range m.Content {
				keys(c, line, depth+1)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(m.Content); i += 2 {
				k, v := m.Content[i], m.Content[i+1]
				for k.Kind == yaml.AliasNode && k.Alias != nil {
					k = k.Alias
				}
				at := line
				if at == 0 {
					at = m.Content[i].Line
				}
				if k.Value == "<<" && k.Kind == yaml.ScalarNode && (k.Tag == "" || k.Tag == "!!merge") {
					keys(v, at, depth+1)
					continue
				}
				if msg, ok := refuse[k.Value]; ok && k.Kind == yaml.ScalarNode && !said[k.Value+fmt.Sprint(at)] {
					said[k.Value+fmt.Sprint(at)] = true
					out = append(out, Problem{Line: at, Key: k.Value, Msg: msg})
				}
			}
		}
	}
	keys(top, 0, 0)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

// Key is the line a top-level setting is on, when the document has it.
func (d *Doc) Key(name string) (int, bool) {
	if k, _ := child(d.top, name); k != nil {
		return k.Line, true
	}
	return 0, false
}

var lineRe = regexp.MustCompile(`^line (\d+): (.*)$`)
var yamlLineRe = regexp.MustCompile(`^yaml: line (\d+): (.*)$`)

func syntaxProblem(err error, b []byte) Problem {
	msg := err.Error()
	line := 1
	if m := yamlLineRe.FindStringSubmatch(msg); m != nil {
		line, _ = strconv.Atoi(m[1])
		msg = m[2]
	} else {
		msg = strings.TrimPrefix(msg, "yaml: ")
	}
	lines := strings.Split(string(b), "\n")
	tabbed := func(n int) bool {
		if n < 1 || n > len(lines) {
			return false
		}
		l := lines[n-1]
		return strings.Contains(l[:len(l)-len(strings.TrimLeft(l, " \t"))], "\t")
	}
	for _, n := range []int{line, line - 1, line + 1} {
		if tabbed(n) {
			return Problem{Line: n, Msg: "Indent with spaces, not tabs."}
		}
	}
	switch {
	case strings.Contains(msg, "mapping values are not allowed"):
		msg = `A colon is out of place here. Put "name: value" on a line of its own, or quote a value that holds a colon.`
	case strings.Contains(msg, "did not find expected key"), strings.Contains(msg, "did not find expected '-' indicator"):
		msg = "This line does not line up with the lines around it. Indent two spaces per level."
	case strings.Contains(msg, "could not find expected ':'"):
		msg = `Expected "name: value" on this line.`
	case strings.Contains(msg, "found character that cannot start any token"):
		msg = "This line starts a value with a character YAML does not allow there. Quote the value."
	case strings.Contains(msg, "found unexpected end of stream"), strings.Contains(msg, "did not find expected"):
		msg = "A quote or bracket opened here is not closed."
	default:
		msg = "The YAML cannot be read here: " + msg + "."
	}
	return Problem{Line: line, Msg: msg}
}

var (
	unknownRe = regexp.MustCompile(`^field (\S+) not found in type scenario\.(\w+)$`)
	kindRe    = regexp.MustCompile("^cannot unmarshal (!!\\w+) `(.*)` into (.+)$")
	twiceRe   = regexp.MustCompile(`^mapping key "(.*)" already defined at line (\d+)$`)
)

// typeProblem says one decoder error, on the line and setting it is
// about. nth counts the same error met before: an anchored value used
// through aliases is reported by the decoder at the anchor each time, so
// the nth is put where the nth wrong use is.
func (d *Doc) typeProblem(e string, nth int) Problem {
	p := Problem{Line: 1, Msg: upper1(e) + "."}
	m := lineRe.FindStringSubmatch(e)
	if m == nil {
		return p
	}
	p.Line, _ = strconv.Atoi(m[1])
	p.Key = d.pathAt(p.Line)
	msg := m[2]
	// on a line with several settings (a flow map such as {a: 1, b: x}),
	// the one the error is about
	pick := func(match func(spot) bool) {
		for _, sp := range d.lines[p.Line] {
			if match(sp) {
				p.Key = sp.path
				return
			}
		}
	}
	switch {
	case unknownRe.MatchString(msg):
		field := unknownRe.FindStringSubmatch(msg)[1]
		pick(func(sp spot) bool { return sp.key == field })
	case kindRe.MatchString(msg):
		k := kindRe.FindStringSubmatch(msg)
		value, into := k[2], k[3]
		pick(func(sp spot) bool {
			if strings.HasSuffix(value, "...") {
				return strings.HasPrefix(sp.value, strings.TrimSuffix(value, "..."))
			}
			return sp.value == value || (k[1] == "!!seq" && sp.n != nil && sp.n.Kind == yaml.SequenceNode) || (k[1] == "!!map" && sp.n != nil && sp.n.Kind == yaml.MappingNode)
		})
		d.aliasSite(&p, into, nth)
	}
	switch {
	case unknownRe.MatchString(msg):
		u := unknownRe.FindStringSubmatch(msg)
		p.Msg = fmt.Sprintf("There is no setting %q here.", u[1])
		if allowed := settingsOf(u[2]); len(allowed) > 0 {
			p.Msg += " Allowed: " + strings.Join(allowed, ", ") + "."
		}
	case twiceRe.MatchString(msg):
		t := twiceRe.FindStringSubmatch(msg)
		p.Msg = fmt.Sprintf("%q is given twice; it is first on line %s.", t[1], t[2])
	case kindRe.MatchString(msg):
		k := kindRe.FindStringSubmatch(msg)
		p.Msg = wrongKind(k[1], k[2], k[3])
	default:
		p.Msg = upper1(msg) + "."
	}
	return p
}

func wrongKind(tag, value, into string) string {
	got := fmt.Sprintf("not %s", value)
	switch tag {
	case "!!seq":
		got = "not a list"
	case "!!map":
		got = "not settings under it"
	case "!!null":
		got = "not empty"
	}
	switch {
	case strings.HasPrefix(into, "int") || strings.HasPrefix(into, "uint"):
		return fmt.Sprintf("Must be a whole number, %s.", got)
	case into == "bool":
		return fmt.Sprintf("Must be true or false, %s.", got)
	case into == "string":
		return fmt.Sprintf("Must be one value, %s.", got)
	case into == "time.Time":
		return fmt.Sprintf("Must be a time such as 2026-01-31T09:00:00Z, %s.", got)
	case strings.HasPrefix(into, "[]"):
		return fmt.Sprintf(`Must be a list, one "- " item per line, %s.`, got)
	case strings.HasPrefix(into, "map["):
		return fmt.Sprintf(`Must be "name: value" pairs under it, %s.`, got)
	}
	return fmt.Sprintf("Must be settings under it, one per line, %s.", got)
}

// settingsOf lists the settings a type of the file takes, for "Allowed:".
func settingsOf(typeName string) []string {
	types := []any{Scenario{}, Datacenter{}, NFSDatastore{}, ISCSIStorage{}, ISCSIAdapter{}, ISCSITarget{}, ISCSILUN{}, ISCSIPath{},
		ClusterSpec{}, HostSpec{}, VMSpec{}, Rightsizing{}, Range{}, Vary{}, ClusterOverride{}, Version{}, Licensing{}, LicenseManager{},
		Fault{}, Latency{}, Delay{}, Condition{}}
	for _, v := range types {
		t := reflect.TypeOf(v)
		if t.Name() != typeName {
			continue
		}
		var out []string
		var walk func(t reflect.Type)
		walk = func(t reflect.Type) {
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				tag := f.Tag.Get("yaml")
				name, opts, _ := strings.Cut(tag, ",")
				if name == "-" || !f.IsExported() {
					continue
				}
				if strings.Contains(opts, "inline") {
					walk(f.Type)
					continue
				}
				if name == "" {
					name = strings.ToLower(f.Name)
				}
				if t == reflect.TypeOf(Scenario{}) && deploymentKeys[name] {
					continue
				}
				out = append(out, name)
			}
		}
		walk(t)
		return out
	}
	return nil
}

// ---------------------------------------------------------------------------
// finding things in the document

func child(m *yaml.Node, key string) (k, v *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

// itemName names a list item in a path: its key, name or cluster, or its
// place in the list from 1.
func itemName(n *yaml.Node, i int) string {
	for _, k := range []string{"key", "name", "cluster", "id"} {
		if _, v := child(n, k); v != nil && v.Kind == yaml.ScalarNode && v.Value != "" {
			return v.Value
		}
	}
	return strconv.Itoa(i + 1)
}

// index walks the document once, noting what is on each line and where
// each anchored value is used.
func (d *Doc) index() {
	d.lines, d.uses = map[int][]spot{}, map[*yaml.Node][]spot{}
	var walk func(n *yaml.Node, path string, t reflect.Type, depth int)
	note := func(line int, sp spot) {
		sp.line = line
		if sp.n != nil && sp.n.Kind == yaml.AliasNode && sp.n.Alias != nil {
			d.uses[sp.n.Alias] = append(d.uses[sp.n.Alias], sp)
		}
		d.lines[line] = append(d.lines[line], sp)
	}
	walk = func(n *yaml.Node, path string, t reflect.Type, depth int) {
		if depth > maxDepth {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				p := join(path, k.Value)
				vt := yamlChild(t, k.Value)
				note(k.Line, spot{path: p, key: k.Value, value: scalarOf(v), n: v, t: vt})
				walk(v, p, vt, depth+1)
			}
		case yaml.SequenceNode:
			var et reflect.Type
			if bt := base(t); bt != nil && bt.Kind() == reflect.Slice {
				et = bt.Elem()
			}
			for i, c := range n.Content {
				p := fmt.Sprintf("%s[%s]", path, itemName(c, i))
				if c.Kind == yaml.ScalarNode || c.Kind == yaml.AliasNode {
					note(c.Line, spot{path: p, value: scalarOf(c), n: c, t: et})
				}
				walk(c, p, et, depth+1)
			}
		}
	}
	walk(d.top, "", reflect.TypeOf(Scenario{}), 0)
}

func scalarOf(n *yaml.Node) string {
	if n.Kind == yaml.ScalarNode {
		return n.Value
	}
	return ""
}

// yamlChild is the Go type read under key in a value of type t, by the
// yaml names of its fields.
func yamlChild(t reflect.Type, key string) reflect.Type {
	t = base(t)
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Map:
		return t.Elem()
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if strings.Contains(opts, "inline") {
				if ft := yamlChild(f.Type, key); ft != nil {
					return ft
				}
				continue
			}
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			if name == key {
				return f.Type
			}
		}
	}
	return nil
}

// aliasSite moves a problem the decoder put on an anchored value to the
// nth place that value is read as into: the anchor itself first, when it
// is read as that too, then each alias in document order.
func (d *Doc) aliasSite(p *Problem, into string, nth int) {
	for _, sp := range d.lines[p.Line] {
		if sp.path != p.Key || sp.n == nil || sp.n.Anchor == "" || len(d.uses[sp.n]) == 0 {
			continue
		}
		var at []spot
		if typeName(sp.t) == into {
			at = append(at, sp)
		}
		for _, u := range d.uses[sp.n] {
			if typeName(u.t) == into {
				at = append(at, u)
			}
		}
		if nth < len(at) {
			p.Line, p.Key = at[nth].line, at[nth].path
		}
		return
	}
}

func typeName(t reflect.Type) string {
	if t = base(t); t == nil {
		return ""
	}
	return t.String()
}

// pathAt is the path of the setting on a line: the last one there.
func (d *Doc) pathAt(line int) string {
	if sp := d.lines[line]; len(sp) > 0 {
		return sp[len(sp)-1].path
	}
	return ""
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// at is a place in the document: a node, the line to point at and its
// path.
type at struct {
	n    *yaml.Node
	line int
	path string
}

func (a at) key(name string) (at, bool) {
	k, v := child(a.n, name)
	if k == nil {
		return a, false
	}
	return at{v, k.Line, join(a.path, name)}, true
}

func (a at) item(i int) (at, bool) {
	if a.n == nil || a.n.Kind != yaml.SequenceNode || i < 0 || i >= len(a.n.Content) {
		return a, false
	}
	c := a.n.Content[i]
	return at{c, c.Line, fmt.Sprintf("%s[%s]", a.path, itemName(c, i))}, true
}

// find is the item of a list (under any of keys, searched through the whole
// document) whose field has the value; the nth match from 0.
func (a at) find(list, field, value string, nth int) (at, bool) {
	var found []at
	var walk func(x at)
	walk = func(x at) {
		switch x.n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(x.n.Content); i += 2 {
				k := x.n.Content[i]
				y, _ := x.key(k.Value)
				if k.Value == list && y.n.Kind == yaml.SequenceNode {
					for j := range y.n.Content {
						it, _ := y.item(j)
						if _, v := child(it.n, field); v != nil && v.Value == value {
							found = append(found, it)
						}
					}
				}
				walk(y)
			}
		case yaml.SequenceNode:
			for j := range x.n.Content {
				it, _ := x.item(j)
				walk(it)
			}
		}
	}
	walk(a)
	if nth < len(found) {
		return found[nth], true
	}
	return a, false
}

// scalar is the first scalar under a with the value.
func (a at) scalar(value string) (at, bool) {
	var hit *at
	var walk func(x at)
	walk = func(x at) {
		if hit != nil {
			return
		}
		switch x.n.Kind {
		case yaml.ScalarNode:
			if x.n.Value == value {
				hit = &x
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(x.n.Content); i += 2 {
				k := x.n.Content[i]
				if k.Value == value {
					y, _ := x.key(k.Value)
					hit = &y
					return
				}
				y, _ := x.key(k.Value)
				walk(y)
			}
		case yaml.SequenceNode:
			for j := range x.n.Content {
				it, _ := x.item(j)
				walk(it)
			}
		}
	}
	walk(a)
	if hit != nil {
		return *hit, true
	}
	return a, false
}

// dotted follows a.b.c under a, as far as it goes; n is how many steps
// were taken.
func (a at) dotted(path string) (at, int) {
	n := 0
	for _, part := range strings.Split(path, ".") {
		next, ok := a.key(part)
		if !ok {
			break
		}
		a, n = next, n+1
	}
	return a, n
}

var (
	indexRe   = regexp.MustCompile(`^(clusters|datacenters|faults|conditions|auth\.users)\[(\d+)\]`)
	clusterRe = regexp.MustCompile(`clusters\[([a-z0-9-]+/[a-z0-9-]+)\]|cluster "([^"]+)"|ESX version for ([a-z0-9-]+/[a-z0-9-]+)`)
	quotedRe  = regexp.MustCompile(`"([^"]+)"`)
	tokenRe   = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9]*(?:\.[a-zA-Z][a-zA-Z0-9]*)*`)
	numberRe  = regexp.MustCompile(`\b(\d+)\b`)
	anchorRe  = regexp.MustCompile(`^(?:[a-zA-Z]+(?:\[[^\]]*\])?)(?:\.[a-zA-Z]+(?:\[[^\]]*\])?)*: `)
	storeRe   = []struct {
		re          *regexp.Regexp
		list, field string
	}{
		{regexp.MustCompile(`NFS datastore "([^"]+)"`), "nfs", "name"},
		{regexp.MustCompile(`iSCSI LUN "([^"]+)"`), "luns", "name"},
		{regexp.MustCompile(`iSCSI target "([^"]+)"`), "targets", "name"},
		{regexp.MustCompile(`iSCSI adapter "([^"]+)"`), "adapters", "name"},
		{regexp.MustCompile(`iSCSI cluster "([^"]+)"`), "iscsi", "cluster"},
		{regexp.MustCompile(`datacenter "([^"]+)"`), "datacenters", "name"},
	}
)

// Locate ties an error about the document (from Validate, or a check made
// on what it would build) to the line and setting it is about, and says it
// as a sentence.
func (d *Doc) Locate(err error) Problem {
	msg := strings.TrimPrefix(err.Error(), "scenario: ")
	a := d.anchor(msg)
	// the rest of the sentence after the place it names
	rest := msg
	if i := strings.Index(msg, ": "); i >= 0 && anchorRe.MatchString(msg) {
		rest = msg[i+2:]
	}
	best, steps := a, 0
	for _, tok := range tokenRe.FindAllString(rest, -1) {
		if b, n := a.dotted(tok); n > steps {
			best, steps = b, n
		}
	}
	if steps > 0 && (best.n.Kind == yaml.MappingNode || best.n.Kind == yaml.SequenceNode) {
		for _, num := range numberRe.FindAllString(rest, -1) {
			if b, ok := best.scalar(num); ok {
				best = b
				break
			}
		}
	}
	if steps == 0 {
		for _, q := range quotedRe.FindAllStringSubmatch(rest, -1) {
			if b, ok := a.scalar(q[1]); ok && b.n != a.n {
				best = b
				break
			}
		}
	}
	line := best.line
	if line == 0 {
		line = 1
	}
	text := msg
	if anchorRe.MatchString(text) && best.path != "" {
		text = anchorRe.ReplaceAllString(text, "")
	}
	text = upper1(strings.TrimSpace(text))
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return Problem{Line: line, Key: best.path, Msg: text}
}

// anchor is the most specific place a message names by itself: a cluster,
// a datacenter, a datastore, a list entry or a top-level setting.
func (d *Doc) anchor(msg string) at {
	top := at{n: d.top, line: 1}
	if m := indexRe.FindStringSubmatch(msg); m != nil {
		i, _ := strconv.Atoi(m[2])
		if l, n := top.dotted(m[1]); n == len(strings.Split(m[1], ".")) {
			if it, ok := l.item(i); ok {
				return it
			}
			return l
		}
	}
	if m := clusterRe.FindStringSubmatch(msg); m != nil {
		key := m[1] + m[2] + m[3]
		nth := 0
		if strings.Contains(msg, "overridden twice") {
			nth = 1
		}
		if c, ok := top.find("clusters", "key", key, nth); ok {
			if strings.HasPrefix(msg, "ESX version for") {
				if v, ok := c.key("esxVersion"); ok {
					return v
				}
			}
			return c
		}
	}
	for _, s := range storeRe {
		if m := s.re.FindStringSubmatch(msg); m != nil {
			if it, ok := top.find(s.list, s.field, m[1], 0); ok {
				// a datacenter is only the place when nothing in it is named
				if s.list != "datacenters" {
					return it
				}
				for _, inner := range storeRe[:len(storeRe)-1] {
					if m2 := inner.re.FindStringSubmatch(msg); m2 != nil {
						if it2, ok := it.find(inner.list, inner.field, m2[1], 0); ok {
							return it2
						}
					}
				}
				return it
			}
		}
	}
	switch {
	case strings.HasPrefix(msg, "Host "), strings.HasPrefix(msg, "host version override"):
		if hv, ok := top.key("hostVersions"); ok {
			for _, q := range quotedRe.FindAllStringSubmatch(msg, -1) {
				if b, ok := hv.key(q[1]); ok {
					return b
				}
			}
			if f := strings.Fields(msg); len(f) > 1 {
				if b, ok := hv.key(f[1]); ok {
					return b
				}
			}
			return hv
		}
	case strings.HasPrefix(msg, "Default ESX version"):
		if v, ok := top.key("esxVersion"); ok {
			return v
		}
		if v, ok := top.key("vcenterVersion"); ok {
			return v
		}
	case strings.Contains(msg, "version"):
		for _, k := range []string{"vcenterVersion", "esxVersion"} {
			if v, ok := top.key(k); ok {
				return v
			}
		}
	}
	if tok := tokenRe.FindString(msg); tok != "" {
		if b, n := top.dotted(tok); n > 0 {
			return b
		}
	}
	return top
}

func upper1(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
