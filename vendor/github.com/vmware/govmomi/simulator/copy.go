// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package simulator

import (
	"reflect"
	"sync"
	"time"
)

// copyDirect copies src to dst like deepCopy, in memory instead of through
// an XML encode and decode. dst is a pointer; src is a value of the type dst
// points to, or a pointer to one. Nothing the copy can change is shared
// with src: every pointer, slice, map and interface value in it is new.
// Strings and time.Time values are immutable and are copied as they are.
//
// The result is what deepCopy gives for the vSphere types: in particular a
// slice with no elements comes out nil, as it does from a decoder that never
// saw an element for it.
func copyDirect(src, dst any) {
	s, d := reflect.ValueOf(src), reflect.ValueOf(dst).Elem()
	if s.Kind() == reflect.Pointer && s.Type() == reflect.TypeOf(dst) {
		s = s.Elem()
	}
	d.Set(s)
	unshare(d)
}

var timeType = reflect.TypeOf(time.Time{})

// plainTypes caches, by type, whether a value of it holds nothing a copy by
// assignment would share.
var plainTypes sync.Map

func plain(t reflect.Type) bool {
	if v, ok := plainTypes.Load(t); ok {
		return v.(bool)
	}
	p := true
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		p = false
	case reflect.Array:
		p = plain(t.Elem())
	case reflect.Struct:
		if t != timeType {
			for i := 0; i < t.NumField() && p; i++ {
				p = plain(t.Field(i).Type)
			}
		}
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		panic("simulator: cannot copy a " + t.String())
	}
	plainTypes.Store(t, p)
	return p
}

// unshare replaces, in place, everything v shares with the value it was
// assigned from.
func unshare(v reflect.Value) {
	t := v.Type()
	if plain(t) {
		return
	}
	switch t.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		n := reflect.New(t.Elem())
		n.Elem().Set(v.Elem())
		unshare(n.Elem())
		v.Set(n)
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		e := v.Elem()
		if plain(e.Type()) {
			return
		}
		n := reflect.New(e.Type()).Elem()
		n.Set(e)
		unshare(n)
		v.Set(n)
	case reflect.Slice:
		if v.Len() == 0 {
			v.SetZero()
			return
		}
		n := reflect.MakeSlice(t, v.Len(), v.Len())
		reflect.Copy(n, v)
		if !plain(t.Elem()) {
			for i := 0; i < n.Len(); i++ {
				unshare(n.Index(i))
			}
		}
		v.Set(n)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			unshare(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		n := reflect.MakeMapWithSize(t, v.Len())
		for it := v.MapRange(); it.Next(); {
			e := reflect.New(t.Elem()).Elem()
			e.Set(it.Value())
			unshare(e)
			n.SetMapIndex(it.Key(), e)
		}
		v.Set(n)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if plain(f.Type()) {
				continue
			}
			if !f.CanSet() {
				panic("simulator: cannot copy unexported field " + t.String() + "." + t.Field(i).Name)
			}
			unshare(f)
		}
	}
}
