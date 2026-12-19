package sim

import (
	"reflect"
	"strings"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// announce tells waiting tools that obj may have changed anywhere: each of
// its properties, and every field within them a client can ask for by
// path, as the values they have now. A wait matches a change to the path
// it asked for, or to one within it, but not to one that contains it, so
// a change to "summary" alone would not reach a tool that watches
// "summary.quickStats". Nothing is assigned: the object already holds what
// is announced. Call it holding no lock; it takes obj's.
func announce(ctx *simulator.Context, obj mo.Reference) {
	ctx.WithLock(obj, func() {
		var changes []types.PropertyChange
		v := reflect.ValueOf(obj)
		for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
			if v.IsNil() {
				return
			}
			v = v.Elem()
		}
		// the managed object vcsim embeds (simulator.HostSystem embeds
		// mo.HostSystem): its fields are the properties
		paths(v, "", 0, &changes)
		if len(changes) > 0 {
			ctx.Map.Notify(ctx, obj, changes)
		}
	})
}

// paths adds a change for each property path within the struct v, named
// as govmomi names them (the json tag, else the xml tag), going into
// embedded structs, structs and what pointers and interfaces hold, but not
// into lists or references, which a path cannot index.
func paths(v reflect.Value, prefix string, depth int, out *[]types.PropertyChange) {
	if depth > 8 {
		return
	}
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		fv := v.Field(i)
		if f.Anonymous {
			for fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					break
				}
				fv = fv.Elem()
			}
			if fv.Kind() == reflect.Struct {
				paths(fv, prefix, depth, out)
			}
			continue
		}
		if f.Name == "Self" && f.Type == reflect.TypeOf(types.ManagedObjectReference{}) {
			continue
		}
		name := tagName(f)
		if name == "" {
			continue
		}
		if prefix != "" {
			name = prefix + "." + name
		}
		*out = append(*out, types.PropertyChange{Name: name, Val: valueOf(fv)})
		inner := fv
		for inner.Kind() == reflect.Pointer || inner.Kind() == reflect.Interface {
			if inner.IsNil() {
				break
			}
			inner = inner.Elem()
		}
		if inner.Kind() == reflect.Struct && inner.Type() != reflect.TypeOf(types.ManagedObjectReference{}) {
			paths(inner, name, depth+1, out)
		}
	}
}

func tagName(f reflect.StructField) string {
	for _, tag := range []string{"json", "xml"} {
		if name, _, _ := strings.Cut(f.Tag.Get(tag), ","); name != "" && name != "-" {
			return name
		}
	}
	return ""
}

// valueOf is a field's value as a change carries it: nothing for an unset
// pointer or interface; a list, even an empty one, as the list it is.
func valueOf(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map:
		if v.IsNil() {
			return nil
		}
	}
	return v.Interface()
}
