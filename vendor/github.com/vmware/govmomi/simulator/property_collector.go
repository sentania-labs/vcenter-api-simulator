// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package simulator

import (
	"context"
	"errors"
	"log"
	"path"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator/internal"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type PropertyCollector struct {
	mo.PropertyCollector

	nopLocker
	pending *types.UpdateSet
	updates []types.ObjectUpdate
	mu      sync.Mutex
	// Local change: mu also guards Filter's writers and cancels, which holds
	// the cancel of every wait in flight (it was one func, overwritten by
	// each wait). round serializes the waits' work on pending and on the
	// filters' sent objects; it is never held while a wait sleeps.
	cancels map[uint64]func()
	waits   uint64
	round   sync.Mutex
	// Local change: the continuation pages of this collector's
	// retrievals, by token; mu guards it.
	pages map[string]retrievePropertiesExPage
	// sweeping is set while the timer that expires pages runs.
	sweeping bool
}

func NewPropertyCollector(ref types.ManagedObjectReference) object.Reference {
	s := &PropertyCollector{}
	s.Self = ref
	return s
}

// collectorListener is a collector as the registry's update listener.
// Local change: every session has its own instance of the default collector
// under one reference, and the registry keys listeners by reference, so the
// last of them to listen replaced the others. The default collector's
// listener is keyed by its session as well.
type collectorListener struct {
	*PropertyCollector
	key types.ManagedObjectReference
}

func (l collectorListener) Reference() types.ManagedObjectReference { return l.key }

// collectorListenerKey is the listener key of the collector self in the
// session with the given key.
func collectorListenerKey(m *Registry, session string, self types.ManagedObjectReference) types.ManagedObjectReference {
	if session != "" && self == m.content().PropertyCollector {
		self.Value += "@" + session
	}
	return self
}

func (pc *PropertyCollector) listener(ctx *Context) collectorListener {
	session := ""
	if ctx.Session != nil {
		session = ctx.Session.Key
	}
	return collectorListener{pc, collectorListenerKey(ctx.Map, session, pc.Self)}
}

// Listen registers pc for the inventory's creates, changes and removals,
// and reports whether it did: not for a session that has ended.
func (pc *PropertyCollector) Listen(ctx *Context) bool {
	return ctx.AddSessionHandler(pc.listener(ctx))
}

// Unlisten removes the listener of pc's reference and session.
func (pc *PropertyCollector) Unlisten(ctx *Context) { ctx.Map.RemoveHandler(pc.listener(ctx)) }

var errMissingField = errors.New("missing field")
var errEmptyField = errors.New("empty field")
var errInvalidField = errors.New("invalid field")

func getObject(ctx *Context, ref types.ManagedObjectReference) (reflect.Value, bool) {
	var obj mo.Reference
	if ctx.Session == nil {
		// Even without permissions to access an object or specific fields, RetrieveProperties
		// returns an ObjectContent response as long as the object exists.  See retrieveResult.add()
		obj = ctx.Map.Get(ref)
	} else {
		obj = ctx.Session.Get(ref)
	}

	if obj == nil {
		return reflect.Value{}, false
	}

	if ctx.Session == nil && ref.Type == "SessionManager" {
		// RetrieveProperties on SessionManager without a session always returns empty,
		// rather than MissingSet + Fault.NotAuthenticated for each field.
		obj = &mo.SessionManager{Self: ref}
	}

	// For objects that use internal types that differ from that of the vim25/mo field types.
	// See EventHistoryCollector for example.
	type get interface {
		Get() mo.Reference
	}
	if o, ok := obj.(get); ok {
		obj = o.Get()
	}

	return getManagedObject(obj), true
}

func getManagedObject(obj mo.Reference) reflect.Value {
	rval := reflect.ValueOf(obj).Elem()
	rtype := rval.Type()

	// PropertyCollector is for Managed Object types only (package mo).
	// If the registry object is not in the mo package, assume it is a wrapper
	// type where the first field is an embedded mo type.
	// We need to dig out the mo type for PropSet.All to work properly and
	// for the case where the type has a field of the same name, for example:
	// mo.ResourcePool.ResourcePool
	for {
		if path.Base(rtype.PkgPath()) == "mo" {
			break
		}
		if rtype.Kind() != reflect.Struct || rtype.NumField() == 0 {
			log.Panicf("%#v does not have an embedded mo type", obj.Reference())
		}
		rval = rval.Field(0)
		rtype = rval.Type()
		if rtype.Kind() == reflect.Pointer {
			rval = rval.Elem()
			rtype = rval.Type()
		}
	}

	return rval
}

// wrapValue converts slice types to the appropriate ArrayOf type used in property collector responses.
func wrapValue(rval reflect.Value, rtype reflect.Type) any {
	pval := rval.Interface()

	if rval.Kind() == reflect.Slice {
		// Convert slice to types.ArrayOf*
		switch v := pval.(type) {
		case []string:
			pval = &types.ArrayOfString{
				String: v,
			}
		case []uint8:
			pval = &types.ArrayOfByte{
				Byte: v,
			}
		case types.ByteSlice:
			pval = &types.ArrayOfByte{
				Byte: v,
			}
		case []int16:
			pval = &types.ArrayOfShort{
				Short: v,
			}
		case []int32:
			pval = &types.ArrayOfInt{
				Int: v,
			}
		case []int64:
			pval = &types.ArrayOfLong{
				Long: v,
			}
		default:
			kind := rtype.Elem().Name()
			// Remove govmomi interface prefix name
			kind = strings.TrimPrefix(kind, "Base")
			akind, _ := defaultMapType("ArrayOf" + kind)
			a := reflect.New(akind)
			a.Elem().FieldByName(kind).Set(rval)
			pval = a.Interface()
		}
	}

	return pval
}

func fieldValueInterface(f reflect.StructField, rval reflect.Value, keyed ...bool) any {
	if rval.Kind() == reflect.Pointer {
		rval = rval.Elem()
	}

	if len(keyed) == 1 && keyed[0] {
		return rval.Interface() // don't wrap keyed fields in ArrayOf* type
	}

	return wrapValue(rval, f.Type)
}

func fieldValue(rval reflect.Value, p string, keyed ...bool) (any, error) {
	var value any
	fields := strings.Split(p, ".")

	for i, name := range fields {
		kind := rval.Type().Kind()

		if kind == reflect.Interface {
			if rval.IsNil() {
				continue
			}
			rval = rval.Elem()
			kind = rval.Type().Kind()
		}

		if kind == reflect.Pointer {
			if rval.IsNil() {
				continue
			}
			rval = rval.Elem()
		}

		if kind == reflect.Slice {
			// field of array field cannot be specified
			return nil, errInvalidField
		}

		x := ucFirst(name)
		val := rval.FieldByName(x)
		if !val.IsValid() {
			return nil, errMissingField
		}

		if isEmpty(val) {
			return nil, errEmptyField
		}

		if i == len(fields)-1 {
			ftype, _ := rval.Type().FieldByName(x)
			value = fieldValueInterface(ftype, val, keyed...)
			break
		}

		rval = val
	}

	return value, nil
}

func fieldValueKey(rval reflect.Value, p mo.Field) (any, error) {
	if rval.Kind() != reflect.Slice {
		return nil, errInvalidField
	}

	zero := reflect.Value{}

	for i := 0; i < rval.Len(); i++ {
		item := rval.Index(i)
		if item.Kind() == reflect.Interface {
			item = item.Elem()
		}
		if item.Kind() == reflect.Pointer {
			item = item.Elem()
		}
		if item.Kind() != reflect.Struct {
			return reflect.Value{}, errInvalidField
		}

		field := item.FieldByName("Key")
		if field == zero {
			return nil, errInvalidField
		}

		switch key := field.Interface().(type) {
		case string:
			s, ok := p.Key.(string)
			if !ok {
				return nil, errInvalidField
			}
			if s == key {
				return item.Interface(), nil
			}
		case int32:
			s, ok := p.Key.(int32)
			if !ok {
				return nil, errInvalidField
			}
			if s == key {
				return item.Interface(), nil
			}
		default:
			return nil, errInvalidField
		}
	}

	return nil, nil
}

func fieldValueIndex(rval reflect.Value, p mo.Field) (any, error) {
	val, err := fieldValueKey(rval, p)
	if err != nil || val == nil || p.Item == "" {
		return val, err
	}

	return fieldValue(reflect.ValueOf(val), p.Item)
}

func fieldRefs(f any) []types.ManagedObjectReference {
	switch fv := f.(type) {
	case types.ManagedObjectReference:
		return []types.ManagedObjectReference{fv}
	case *types.ArrayOfManagedObjectReference:
		return fv.ManagedObjectReference
	case nil:
		// empty field
	}

	return nil
}

func isEmpty(rval reflect.Value) bool {
	switch rval.Kind() {
	case reflect.Pointer:
		return rval.IsNil()
	case reflect.String:
		return rval.Len() == 0
	}

	return false
}

func isTrue(v *bool) bool {
	return v != nil && *v
}

func isFalse(v *bool) bool {
	return v == nil || !*v
}

func toString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func lcFirst(s string) string {
	if len(s) < 1 {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func ucFirst(s string) string {
	if len(s) < 1 {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

type retrieveResult struct {
	*types.RetrieveResult
	req       *types.RetrievePropertiesEx
	collected map[types.ManagedObjectReference]bool
	specs     map[string]*types.TraversalSpec
}

func (rr *retrieveResult) add(ctx *Context, name string, val types.AnyType, content *types.ObjectContent) {
	if ctx.Session != nil {
		content.PropSet = append(content.PropSet, types.DynamicProperty{
			Name: name,
			Val:  val,
		})
		return
	}

	content.MissingSet = append(content.MissingSet, types.MissingProperty{
		Path: name,
		Fault: types.LocalizedMethodFault{Fault: &types.NotAuthenticated{
			NoPermission: types.NoPermission{
				Object:      &content.Obj,
				PrivilegeId: "System.Read",
			}},
		},
	})
}

func (rr *retrieveResult) collectAll(ctx *Context, rval reflect.Value, rtype reflect.Type, content *types.ObjectContent) {
	for i := 0; i < rval.NumField(); i++ {
		val := rval.Field(i)

		f := rtype.Field(i)

		if isEmpty(val) || f.Name == "Self" {
			continue
		}

		if f.Anonymous {
			// recurse into embedded field
			rr.collectAll(ctx, val, f.Type, content)
			continue
		}

		rr.add(ctx, lcFirst(f.Name), fieldValueInterface(f, val), content)
	}
}

func (rr *retrieveResult) collectFields(ctx *Context, rval reflect.Value, fields []string, content *types.ObjectContent) {
	seen := make(map[string]bool)

	for i := range content.PropSet {
		seen[content.PropSet[i].Name] = true // mark any already collected via embedded field
	}

	for _, name := range fields {
		if seen[name] {
			// rvc 'ls' includes the "name" property twice, then fails with no error message or stack trace
			// in RbVmomi::VIM::ObjectContent.to_hash_uncached when it sees the 2nd "name" property.
			continue
		}
		seen[name] = true

		var val any
		var err error
		var field mo.Field
		if field.FromString(name) {
			keyed := field.Key != nil

			val, err = fieldValue(rval, field.Path, keyed)
			if err == nil && keyed {
				val, err = fieldValueIndex(reflect.ValueOf(val), field)
			}
		} else {
			err = errInvalidField
		}

		switch err {
		case nil, errEmptyField:
			rr.add(ctx, name, val, content)
		case errMissingField:
			content.MissingSet = append(content.MissingSet, types.MissingProperty{
				Path: name,
				Fault: types.LocalizedMethodFault{Fault: &types.InvalidProperty{
					Name: name,
				}},
			})
		case errInvalidField:
			content.MissingSet = append(content.MissingSet, types.MissingProperty{
				Path: name,
				Fault: types.LocalizedMethodFault{Fault: &types.InvalidProperty{
					Name: name,
				}},
			})
		}
	}
}

func (rr *retrieveResult) collect(ctx *Context, ref types.ManagedObjectReference) {
	if rr.collected[ref] {
		return
	}

	content := types.ObjectContent{
		Obj: ref,
	}

	rval, ok := getObject(ctx, ref)
	if !ok {
		// Possible if a test uses ctx.Map.Remove instead of Destroy_Task
		tracef("object %s no longer exists", ref)
		return
	}

	rtype := rval.Type()
	match := false

	for _, spec := range rr.req.SpecSet {
		for _, p := range spec.PropSet {
			if p.Type != ref.Type && p.Type != rtype.Name() {
				// e.g. ManagedEntity, ComputeResource
				field, ok := rtype.FieldByName(p.Type)

				if !(ok && field.Anonymous) {
					continue
				}
			}
			match = true
			if isTrue(p.All) {
				rr.collectAll(ctx, rval, rtype, &content)
				continue
			}

			rr.collectFields(ctx, rval, p.PathSet, &content)
		}
	}

	if match {
		// Copy while content.Obj is locked, as it won't be when final results are encoded.
		var dst types.ObjectContent
		deepCopy(&content, &dst)
		rr.Objects = append(rr.Objects, dst)
	}

	rr.collected[ref] = true
}

func (rr *retrieveResult) selectSet(ctx *Context, obj reflect.Value, s []types.BaseSelectionSpec, refs *[]types.ManagedObjectReference) types.BaseMethodFault {
	for _, ss := range s {
		ts, ok := ss.(*types.TraversalSpec)
		if ok {
			if ts.Name != "" {
				rr.specs[ts.Name] = ts
			}
		}
	}

	for _, ss := range s {
		ts, ok := ss.(*types.TraversalSpec)
		if !ok {
			ts = rr.specs[ss.GetSelectionSpec().Name]
			if ts == nil {
				return &types.InvalidArgument{InvalidProperty: "undefined TraversalSpec name"}
			}
		}

		// A property name may exist on unrelated managed objects (for example,
		// ComputeResource.resourcePool and VirtualMachine.resourcePool).
		// Match embedded managed-object bases as well as the concrete type.
		if obj.Type().Name() != ts.Type {
			field, ok := obj.Type().FieldByName(ts.Type)
			if !ok || !field.Anonymous {
				continue
			}
		}

		f, _ := fieldValue(obj, ts.Path)

		for _, ref := range fieldRefs(f) {
			if isFalse(ts.Skip) {
				*refs = append(*refs, ref)
			}

			rval, ok := getObject(ctx, ref)
			if ok {
				if err := rr.selectSet(ctx, rval, ts.SelectSet, refs); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func collect(ctx *Context, r *types.RetrievePropertiesEx) (*types.RetrieveResult, types.BaseMethodFault) {
	var refs []types.ManagedObjectReference

	rr := &retrieveResult{
		RetrieveResult: &types.RetrieveResult{},
		req:            r,
		collected:      make(map[types.ManagedObjectReference]bool),
		specs:          make(map[string]*types.TraversalSpec),
	}

	// Select object references
	for _, spec := range r.SpecSet {
		for _, o := range spec.ObjectSet {
			unlock := ctx.Map.AcquireLock(ctx, o.Obj)
			rval, ok := getObject(ctx, o.Obj)
			if !ok {
				unlock()
				if isFalse(spec.ReportMissingObjectsInResults) {
					return nil, &types.ManagedObjectNotFound{Obj: o.Obj}
				}
				continue
			}

			if o.SelectSet == nil || isFalse(o.Skip) {
				rr.collect(ctx, o.Obj)
			}

			err := rr.selectSet(ctx, rval, o.SelectSet, &refs)
			unlock()
			if err != nil {
				return nil, err
			}
		}
	}

	for _, ref := range refs {
		ctx.WithLock(ref, func() { rr.collect(ctx, ref) })
	}

	return rr.RetrieveResult, nil
}

func (pc *PropertyCollector) CreateFilter(ctx *Context, c *types.CreateFilter) soap.HasFault {
	body := &methods.CreateFilterBody{}

	// Local change: an object the filter names that does not exist is a
	// fault of the filter's creation, unless the spec asks for missing
	// objects to be reported; its later collections skip an object that
	// is removed (see PropertyFilter.collect).
	if isFalse(c.Spec.ReportMissingObjectsInResults) {
		for _, o := range c.Spec.ObjectSet {
			if _, ok := getObject(ctx, o.Obj); !ok {
				body.Fault_ = Fault("", &types.ManagedObjectNotFound{Obj: o.Obj})
				return body
			}
		}
	}

	filter := &PropertyFilter{
		pc:   pc,
		refs: make(map[types.ManagedObjectReference]struct{}),
	}
	filter.PartialUpdates = c.PartialUpdates
	filter.Spec = c.Spec
	filter.uncollected.Store(true)

	ref := ctx.Session.Put(filter).Reference()
	pc.mu.Lock()
	pc.Filter = append(pc.Filter, ref)
	pc.mu.Unlock()

	body.Res = &types.CreateFilterResponse{
		Returnval: filter.Self,
	}

	ctx.AddSessionHandler(filter)

	return body
}

func (pc *PropertyCollector) CreatePropertyCollector(ctx *Context, c *types.CreatePropertyCollector) soap.HasFault {
	body := &methods.CreatePropertyCollectorBody{}

	cpc := &PropertyCollector{}

	body.Res = &types.CreatePropertyCollectorResponse{
		Returnval: ctx.Session.Put(cpc).Reference(),
	}

	return body
}

func (pc *PropertyCollector) DestroyPropertyCollector(ctx *Context, c *types.DestroyPropertyCollector) soap.HasFault {
	pc.CancelWaitForUpdates(&types.CancelWaitForUpdates{This: c.This})

	body := &methods.DestroyPropertyCollectorBody{}

	for _, ref := range pc.Filters() {
		// Same as DestroyPropertyFilter
		if filter, ok := ctx.Session.Get(ref).(*PropertyFilter); ok {
			ctx.Map.RemoveHandler(filter)
		}
		ctx.Session.Remove(ctx, ref)
	}

	pc.Unlisten(ctx)
	ctx.Session.Remove(ctx, c.This)

	body.Res = &types.DestroyPropertyCollectorResponse{}

	return body
}

// Local change: the pages a retrieval left behind were kept in one book
// for the whole process, by token alone and until someone continued them, so
// any session could continue another's retrieval and an abandoned one was
// never released. Each collector now keeps its own (a session has its own
// collectors, so they go with it), CancelRetrievePropertiesEx releases one,
// and a collector keeps at most RetrieveTokenLimit tokens, each for the
// token lifetime after its last use.

// RetrieveTokenLimit is the number of continuation tokens a collector keeps.
// One more retrieval ends the oldest.
const RetrieveTokenLimit = 32

var retrieveTokenLifetime atomic.Int64

func init() { retrieveTokenLifetime.Store(int64(10 * time.Minute)) }

// SetRetrieveTokenLifetime changes how long an unused continuation token
// lasts and returns a func that restores the earlier value.
func SetRetrieveTokenLifetime(d time.Duration) func() {
	old := retrieveTokenLifetime.Swap(int64(d))
	return func() { retrieveTokenLifetime.Store(old) }
}

type retrievePropertiesExPage struct {
	MaxObjects int32
	Objects    []types.ObjectContent
	stored     time.Time
}

// storePage keeps page and returns its token.
func (pc *PropertyCollector) storePage(page retrievePropertiesExPage) string {
	token := uuid.NewString()
	page.stored = time.Now()

	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.expirePages(page.stored)
	for len(pc.pages) >= RetrieveTokenLimit {
		oldest := ""
		for t, p := range pc.pages {
			if oldest == "" || p.stored.Before(pc.pages[oldest].stored) {
				oldest = t
			}
		}
		delete(pc.pages, oldest)
	}
	if pc.pages == nil {
		pc.pages = make(map[string]retrievePropertiesExPage)
	}
	pc.pages[token] = page
	pc.sweepLater()
	return token
}

// sweepLater starts the timer that forgets the pages nobody used for the
// token lifetime, unless it runs or there are none. Call it holding mu.
// Local change: pages only expired on the collector's next retrieval call, so
// an idle collector kept an abandoned result.
func (pc *PropertyCollector) sweepLater() {
	if pc.sweeping || len(pc.pages) == 0 {
		return
	}
	lifetime := time.Duration(retrieveTokenLifetime.Load())
	next := time.Now().Add(lifetime)
	for _, page := range pc.pages {
		if due := page.stored.Add(lifetime); due.Before(next) {
			next = due
		}
	}
	pc.sweeping = true
	time.AfterFunc(time.Until(next)+time.Millisecond, func() {
		pc.mu.Lock()
		defer pc.mu.Unlock()
		pc.sweeping = false
		pc.expirePages(time.Now())
		pc.sweepLater()
	})
}

// takePage returns and forgets the page of token.
func (pc *PropertyCollector) takePage(token string) (retrievePropertiesExPage, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.expirePages(time.Now())
	page, ok := pc.pages[token]
	delete(pc.pages, token)
	return page, ok
}

// RetrieveTokens is the number of continuation tokens pc holds. It does not
// expire any.
func (pc *PropertyCollector) RetrieveTokens() int {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return len(pc.pages)
}

// expirePages forgets the pages older than the token lifetime. Call it
// holding mu.
func (pc *PropertyCollector) expirePages(now time.Time) {
	lifetime := time.Duration(retrieveTokenLifetime.Load())
	for token, page := range pc.pages {
		if now.Sub(page.stored) > lifetime {
			delete(pc.pages, token)
		}
	}
}

func (pc *PropertyCollector) CancelRetrievePropertiesEx(ctx *Context, r *types.CancelRetrievePropertiesEx) soap.HasFault {
	body := &methods.CancelRetrievePropertiesExBody{}

	if _, ok := pc.takePage(r.Token); !ok {
		body.Fault_ = Fault("", &types.InvalidPropertyFault{Name: "token"})
		return body
	}

	body.Res = &types.CancelRetrievePropertiesExResponse{}
	return body
}

func (pc *PropertyCollector) ContinueRetrievePropertiesEx(ctx *Context, r *types.ContinueRetrievePropertiesEx) soap.HasFault {
	body := &methods.ContinueRetrievePropertiesExBody{}

	if r.Token == "" {
		body.Fault_ = Fault("", &types.InvalidPropertyFault{Name: "token"})
		return body
	}

	page, ok := pc.takePage(r.Token)
	if !ok {
		body.Fault_ = Fault("", &types.InvalidPropertyFault{Name: "token"})
		return body
	}

	var (
		objsToStore  []types.ObjectContent
		objsToReturn []types.ObjectContent
	)
	for i := range page.Objects {
		if page.MaxObjects <= 0 || i < int(page.MaxObjects) {
			objsToReturn = append(objsToReturn, page.Objects[i])
		} else {
			objsToStore = append(objsToStore, page.Objects[i])
		}
	}

	if len(objsToStore) > 0 {
		body.Res = &types.ContinueRetrievePropertiesExResponse{}
		body.Res.Returnval.Token = pc.storePage(retrievePropertiesExPage{
			MaxObjects: page.MaxObjects,
			Objects:    objsToStore,
		})
	}

	if len(objsToReturn) > 0 {
		if body.Res == nil {
			body.Res = &types.ContinueRetrievePropertiesExResponse{}
		}
		body.Res.Returnval.Objects = objsToReturn
	}

	return body
}

func (pc *PropertyCollector) RetrievePropertiesEx(ctx *Context, r *types.RetrievePropertiesEx) soap.HasFault {
	body := &methods.RetrievePropertiesExBody{}

	res, fault := collect(ctx, r)

	if fault != nil {
		switch fault.(type) {
		case *types.ManagedObjectNotFound:
			body.Fault_ = Fault("The object has already been deleted or has not been completely created", fault)
		default:
			body.Fault_ = Fault("", fault)
		}
	} else {
		objects := res.Objects[:0]

		var (
			objsToStore  []types.ObjectContent
			objsToReturn []types.ObjectContent
		)
		for i := range res.Objects {
			if r.Options.MaxObjects <= 0 || i < int(r.Options.MaxObjects) {
				objsToReturn = append(objsToReturn, res.Objects[i])
			} else {
				objsToStore = append(objsToStore, res.Objects[i])
			}
		}

		if len(objsToStore) > 0 {
			res.Token = pc.storePage(retrievePropertiesExPage{
				MaxObjects: r.Options.MaxObjects,
				Objects:    objsToStore,
			})
		}

		for _, o := range objsToReturn {
			propSet := o.PropSet[:0]
			for _, p := range o.PropSet {
				if p.Val != nil {
					propSet = append(propSet, p)
				}
			}
			o.PropSet = propSet

			objects = append(objects, o)
		}
		res.Objects = objects
		body.Res = &types.RetrievePropertiesExResponse{
			Returnval: res,
		}
	}

	return body
}

// RetrieveProperties is deprecated, but govmomi is still using it at the moment.
func (pc *PropertyCollector) RetrieveProperties(ctx *Context, r *types.RetrieveProperties) soap.HasFault {
	body := &methods.RetrievePropertiesBody{}

	res := pc.RetrievePropertiesEx(ctx, &types.RetrievePropertiesEx{
		This:    r.This,
		SpecSet: r.SpecSet,
	})

	if res.Fault() != nil {
		body.Fault_ = res.Fault()
	} else {
		body.Res = &types.RetrievePropertiesResponse{
			Returnval: res.(*methods.RetrievePropertiesExBody).Res.Returnval.Objects,
		}
	}

	return body
}

func (pc *PropertyCollector) CancelWaitForUpdates(r *types.CancelWaitForUpdates) soap.HasFault {
	pc.mu.Lock()
	for _, cancel := range pc.cancels {
		cancel()
	}
	pc.mu.Unlock()

	return &methods.CancelWaitForUpdatesBody{Res: new(types.CancelWaitForUpdatesResponse)}
}

// addCancel makes cancel one of the funcs CancelWaitForUpdates calls, until
// the returned func is called. Local change.
func (pc *PropertyCollector) addCancel(cancel func()) (remove func()) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.cancels == nil {
		pc.cancels = make(map[uint64]func())
	}
	pc.waits++
	id := pc.waits
	pc.cancels[id] = cancel
	return func() {
		pc.mu.Lock()
		delete(pc.cancels, id)
		pc.mu.Unlock()
	}
}

// Filters returns a copy of the collector's filter list. Local change.
func (pc *PropertyCollector) Filters() []types.ManagedObjectReference {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return append([]types.ManagedObjectReference(nil), pc.Filter...)
}

// Get returns the collector's properties with a filter list of their own,
// for a property read. Local change: the read took the collector itself and
// read its filter list while CreateFilter and DestroyPropertyFilter wrote it.
func (pc *PropertyCollector) Get() mo.Reference {
	return &mo.PropertyCollector{Self: pc.Self, Filter: pc.Filters()}
}

// RenameFilter replaces old with ref in the collector's filter list.
// Local change.
func (pc *PropertyCollector) RenameFilter(old, ref types.ManagedObjectReference) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for i := range pc.Filter {
		if pc.Filter[i] == old {
			pc.Filter[i] = ref
		}
	}
}

// ownFilters returns the collector's filters that still exist. Local
// change: a listed filter can have been destroyed, or replaced under its
// reference by a filter of another collector, since the list was read.
func (pc *PropertyCollector) ownFilters(ctx *Context) []*PropertyFilter {
	var filters []*PropertyFilter
	for _, ref := range pc.Filters() {
		if filter, ok := ctx.Session.Get(ref).(*PropertyFilter); ok && filter.pc == pc {
			filters = append(filters, filter)
		}
	}
	return filters
}

func (pc *PropertyCollector) update(u types.ObjectUpdate) {
	pc.mu.Lock()
	pc.updates = append(pc.updates, u)
	pc.mu.Unlock()
}

func (pc *PropertyCollector) PutObject(_ *Context, o mo.Reference) {
	pc.update(types.ObjectUpdate{
		Obj:       o.Reference(),
		Kind:      types.ObjectUpdateKindEnter,
		ChangeSet: nil,
	})
}

func (pc *PropertyCollector) UpdateObject(_ *Context, o mo.Reference, changes []types.PropertyChange) {
	pc.update(types.ObjectUpdate{
		Obj:       o.Reference(),
		Kind:      types.ObjectUpdateKindModify,
		ChangeSet: changes,
	})
}

func (pc *PropertyCollector) RemoveObject(_ *Context, ref types.ManagedObjectReference) {
	pc.update(types.ObjectUpdate{
		Obj:       ref,
		Kind:      types.ObjectUpdateKindLeave,
		ChangeSet: nil,
	})
}

func (pc *PropertyCollector) apply(ctx *Context, update *types.UpdateSet) types.BaseMethodFault {
	var undo roundUndo
	for _, filter := range pc.ownFilters(ctx) {
		if fault := pc.applyFilter(ctx, update, filter.Self, filter, &undo); fault != nil {
			undo.run()
			return fault
		}
	}
	return nil
}

// roundUndo takes back what a round recorded in its filters as sent. Local
// change: a filter's fault discards the round's whole answer, but the filters
// before it had already marked their objects sent, so the client never got
// them.
type roundUndo []func()

func (u *roundUndo) add(f func()) { *u = append(*u, f) }

func (u *roundUndo) run() {
	for i := len(*u) - 1; i >= 0; i-- {
		(*u)[i]()
	}
	*u = nil
}

// hasUncollected reports whether one of filters has never been collected.
// Local change.
func hasUncollected(filters []*PropertyFilter) bool {
	for _, filter := range filters {
		if filter.uncollected.Load() {
			return true
		}
	}
	return false
}

// applyFilter adds to update the objects filter matches and has not sent.
// Local change: apply's loop body, so that a wait can re-collect one filter.
func (pc *PropertyCollector) applyFilter(ctx *Context, update *types.UpdateSet, ref types.ManagedObjectReference, filter *PropertyFilter, undo *roundUndo) types.BaseMethodFault {
	res, fault := filter.collect(ctx)
	if fault != nil {
		return fault
	}
	if filter.uncollected.CompareAndSwap(true, false) {
		undo.add(func() { filter.uncollected.Store(true) })
	}

	fu := types.PropertyFilterUpdate{
		Filter: ref,
	}

	for _, o := range res.Objects {
		if _, ok := filter.refs[o.Obj]; ok {
			continue
		}
		filter.refs[o.Obj] = struct{}{}
		ou := types.ObjectUpdate{
			Obj:  o.Obj,
			Kind: types.ObjectUpdateKindEnter,
		}

		for _, p := range o.PropSet {
			ou.ChangeSet = append(ou.ChangeSet, types.PropertyChange{
				Op:   types.PropertyChangeOpAssign,
				Name: p.Name,
				Val:  p.Val,
			})
		}

		fu.ObjectSet = append(fu.ObjectSet, ou)
	}

	if len(fu.ObjectSet) != 0 {
		update.FilterSet = append(update.FilterSet, fu)
		undo.add(func() {
			for _, ou := range fu.ObjectSet {
				delete(filter.refs, ou.Obj)
			}
		})
	}
	return nil
}

// pageUpdateSet limits the given UpdateSet to max number of object updates.
// nil is returned when not truncated, otherwise the remaining UpdateSet.
// Local change: the set is split only when updates remain (a set that filled
// its page exactly was called truncated and left an empty remainder), and a
// page that is full at a filter boundary does not carry the next filter
// with no objects.
func pageUpdateSet(update *types.UpdateSet, max int) *types.UpdateSet {
	for i := range update.FilterSet {
		set := update.FilterSet[i].ObjectSet
		if len(set) <= max {
			max -= len(set)
			continue
		}
		update.Truncated = types.NewBool(true)
		pending := &types.UpdateSet{Version: "P"}
		keep := i
		if max > 0 {
			pending.FilterSet = append(pending.FilterSet, types.PropertyFilterUpdate{
				Filter:    update.FilterSet[i].Filter,
				ObjectSet: set[max:],
			})
			update.FilterSet[i].ObjectSet = set[:max]
			keep = i + 1
		} else {
			pending.FilterSet = append(pending.FilterSet, update.FilterSet[i])
		}
		pending.FilterSet = append(pending.FilterSet, update.FilterSet[i+1:]...)
		update.FilterSet = update.FilterSet[:keep]

		return pending
	}
	return nil
}

// WaitOptions.maxObjectUpdates says:
// > PropertyCollector policy may still limit the total count
// > to something less than maxObjectUpdates.
// Seems to be "may" == "will" and the default max is 100.
const defaultMaxObjectUpdates = 100 // vCenter's default

// waitRoundHook, set only by tests, runs in a wait that is about to queue
// for the collector's round, with the wait's context; first is the round a
// wait starts with.
var waitRoundHook atomic.Pointer[func(wait context.Context, first bool)]

// SetWaitRoundHook sets the hook and returns a func that removes it.
func SetWaitRoundHook(f func(wait context.Context, first bool)) func() {
	waitRoundHook.Store(&f)
	return func() { waitRoundHook.Store(nil) }
}

func beforeRound(wait context.Context, first bool) {
	if hook := waitRoundHook.Load(); hook != nil {
		(*hook)(wait, first)
	}
}

// holdRoundGate takes the registry's RoundGate, if it has one, and returns
// what releases it. Local change: see Registry.RoundGate.
func holdRoundGate(ctx *Context) func() {
	if ctx.Map == nil || ctx.Map.RoundGate == nil {
		return func() {}
	}
	ctx.Map.RoundGate.Lock()
	return ctx.Map.RoundGate.Unlock
}

// waitEnded reports whether the wait's context, or the request it answers,
// has ended. The request's end reaches the wait's context a moment later.
func waitEnded(ctx *Context, wait context.Context) bool {
	return wait.Err() != nil || ctx.req != nil && ctx.req.Context().Err() != nil
}

// errWaitCanceled is the cause of a wait ended by CancelWaitForUpdates.
var errWaitCanceled = errors.New("wait canceled")

func (pc *PropertyCollector) WaitForUpdatesEx(ctx *Context, r *types.WaitForUpdatesEx) soap.HasFault {
	// Local change: every wait has its own cancel, registered with the
	// collector while the wait runs. The wait also ends with the caller's
	// context and with its HTTP request (it ran on the background context,
	// so a wait went on after its client had gone), and with its session
	// (see the loop).
	parent := ctx.Context
	if parent == nil {
		parent = context.Background()
	}
	wait, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	if ctx.req != nil {
		defer context.AfterFunc(ctx.req.Context(), func() { cancel(nil) })()
	}
	oneUpdate := false
	maxObject := defaultMaxObjectUpdates
	if r.Options != nil {
		if max := r.Options.MaxWaitSeconds; max != nil {
			// A value of 0 causes WaitForUpdatesEx to do one update calculation and return any results.
			oneUpdate = (*max == 0)
			if *max > 0 {
				var stop context.CancelFunc
				wait, stop = context.WithTimeout(wait, time.Second*time.Duration(*max))
				defer stop()
			}
		}
		if max := r.Options.MaxObjectUpdates; max > 0 && max < defaultMaxObjectUpdates {
			maxObject = int(max)
		}
	}
	defer pc.addCancel(func() { cancel(errWaitCanceled) })()

	body := &methods.WaitForUpdatesExBody{}

	set := &types.UpdateSet{
		Version: r.Version,
	}

	body.Res = &types.WaitForUpdatesExResponse{
		Returnval: set,
	}

	if pc.firstRound(ctx, wait, r, body, set, maxObject) {
		return body
	}

	ticker := time.NewTicker(20 * time.Millisecond) // allow for updates to accumulate
	defer ticker.Stop()
	// Start the wait loop, returning on one of:
	// - Client calls CancelWaitForUpdates
	// - MaxWaitSeconds was specified and has been exceeded
	// - We have updates to send to the client
	for {
		select {
		case <-wait.Done():
			body.Res.Returnval = nil
			switch context.Cause(wait) {
			case errWaitCanceled:
				tracef("%s: WaitForUpdates canceled", pc.Self)
				body.Fault_ = Fault("", new(types.RequestCanceled)) // CancelWaitForUpdates was called
				body.Res = nil
			case context.DeadlineExceeded:
				tracef("%s: WaitForUpdates MaxWaitSeconds exceeded", pc.Self)
			}

			return body
		case <-ticker.C:
			// Local change: a deadline or cancel that came during the last
			// round ends the wait before another round starts.
			if wait.Err() != nil {
				continue
			}
			// Local change: a wait whose session logged out, or was
			// terminated, ends with RequestCanceled, the fault the API
			// documents for a session closed after the call was received.
			if !ctx.sessionAlive() {
				body.Fault_ = Fault("", new(types.RequestCanceled))
				body.Res = nil
				return body
			}
			if pc.waitRound(ctx, wait, body, set, maxObject) {
				return body
			}
			if oneUpdate {
				body.Res.Returnval = nil
				return body
			}
		}
	}
}

// firstRound answers body with a pending page or, for an empty version,
// with the current state, and reports whether it did. Local change: it was
// inline in WaitForUpdatesEx; it runs under round, so that concurrent waits
// do not share a page or a first collection.
func (pc *PropertyCollector) firstRound(ctx *Context, wait context.Context, r *types.WaitForUpdatesEx, body *methods.WaitForUpdatesExBody, set *types.UpdateSet, maxObject int) bool {
	beforeRound(wait, true)
	pc.round.Lock()
	defer pc.round.Unlock()
	defer holdRoundGate(ctx)()

	// Local change: a wait that ended while it queued for the round (its
	// client gone, its deadline passed, cancelled) takes nothing; the
	// loop answers it. It took the next page from the waits still alive.
	if waitEnded(ctx, wait) {
		return false
	}
	if pc.takePending(body, maxObject) {
		return true
	}
	if r.Version != "" {
		return false
	}

	// Listen for create, update, delete of managed objects. Local change:
	// not for a session that ended since the request was dispatched.
	if !pc.Listen(ctx) {
		body.Fault_ = Fault("", new(types.RequestCanceled))
		body.Res = nil
		return true
	}
	// Collect current state
	if fault := pc.apply(ctx, set); fault != nil {
		body.Fault_ = Fault("", fault)
		body.Res = nil
	}
	set.Version = "-" // Next request with Version set will wait via loop below
	if body.Res != nil {
		pc.pending = pageUpdateSet(body.Res.Returnval, maxObject)
	}
	return true
}

// takePending answers body with the next pending page, if there is one.
// Call it holding round. Local change: it was inline in WaitForUpdatesEx.
func (pc *PropertyCollector) takePending(body *methods.WaitForUpdatesExBody, maxObject int) bool {
	if pc.pending == nil {
		return false
	}
	body.Res.Returnval = pc.pending
	pc.pending = pageUpdateSet(body.Res.Returnval, maxObject)
	return true
}

// waitRound applies the updates the listeners collected to the filters and
// reports whether body holds the wait's answer: updates, a pending page or
// a fault. Local change: it was the body of WaitForUpdatesEx's loop; it
// runs under round, and a wait that finds a page another wait left pending
// answers that page.
func (pc *PropertyCollector) waitRound(ctx *Context, wait context.Context, body *methods.WaitForUpdatesExBody, set *types.UpdateSet, maxObject int) bool {
	beforeRound(wait, false)
	pc.round.Lock()
	defer pc.round.Unlock()
	defer holdRoundGate(ctx)()

	// Local change: as in firstRound, a wait that ended while it queued
	// takes no page and no updates.
	if waitEnded(ctx, wait) {
		return false
	}
	if pc.takePending(body, maxObject) {
		return true
	}

	filters := pc.ownFilters(ctx)

	pc.mu.Lock()
	updates := pc.updates
	pc.updates = nil // clear updates collected by the managed object CRUD listeners
	pc.mu.Unlock()
	// Local change: a filter created since the last collection is
	// collected now, whether or not anything else changed.
	if len(updates) == 0 && !hasUncollected(filters) {
		return false
	}

	tracef("%s: applying %d updates to %d filters", pc.Self, len(updates), len(filters))

	// Local change: what the round marks sent is taken back, and its
	// updates kept for the next round, if a filter's fault discards the
	// answer.
	var undo roundUndo
	// Local change: a reference can leave and come back in one round (an
	// object removed and made again with the same reference). Its leave
	// goes out before the enter that brings it back, and the changes queued
	// before its last leave, which were the old object's, are dropped.
	// Other leaves go out as before, after the object's changes.
	lastLeave := map[types.ManagedObjectReference]int{}
	for i, update := range updates {
		if update.Kind == types.ObjectUpdateKindLeave && ctx.Map.Get(update.Obj) != nil {
			lastLeave[update.Obj] = i
		}
	}
	for _, filter := range filters {
		f := filter.Self
		resynced, sent := filter.update(ctx, &undo)
		fu := types.PropertyFilterUpdate{Filter: f}

		// what the filter had sent: a resync has just forgotten it
		had := filter.refs
		if resynced {
			had = sent
		}
		gone := types.PropertyFilterUpdate{Filter: f}
		left := make(map[types.ManagedObjectReference]bool)
		for _, update := range updates {
			if _, back := lastLeave[update.Obj]; update.Kind != types.ObjectUpdateKindLeave || !back || left[update.Obj] {
				continue
			}
			if _, ok := had[update.Obj]; !ok {
				continue
			}
			left[update.Obj] = true
			if !resynced {
				delete(filter.refs, update.Obj)
				undo.add(func() { filter.refs[update.Obj] = struct{}{} })
			}
			gone.ObjectSet = append(gone.ObjectSet, update)
		}
		if len(gone.ObjectSet) != 0 {
			set.FilterSet = append(set.FilterSet, gone)
		}

		// Local change: collect this filter once for the round, and
		// only if the updates can have added objects to it, instead
		// of collecting every filter for every update.
		if filter.uncollected.Load() || resynced || filter.mayGain(ctx, updates) {
			if fault := pc.applyFilter(ctx, set, f, filter, &undo); fault != nil {
				undo.run()
				pc.mu.Lock()
				pc.updates = append(updates, pc.updates...)
				pc.mu.Unlock()
				body.Fault_ = Fault("", fault)
				body.Res = nil
				return true
			}
		}

		// Local change: a resync enters what the filter reaches now; what
		// it had sent and no longer reaches leaves. Upstream forgot those
		// objects, so a client kept them, removed or not.
		if resynced {
			for ref := range sent {
				if _, ok := filter.refs[ref]; !ok {
					fu.ObjectSet = append(fu.ObjectSet, types.ObjectUpdate{Obj: ref, Kind: types.ObjectUpdateKindLeave})
				}
			}
		}

		for i, update := range updates {
			switch update.Kind {
			case types.ObjectUpdateKindEnter: // Create
				// entered above if the filter matches it
			case types.ObjectUpdateKindModify: // Update
				tracef("%s has %d changes", update.Obj, len(update.ChangeSet))
				if last, ok := lastLeave[update.Obj]; ok && i < last {
					continue
				}
				if _, ok := filter.refs[update.Obj]; ok {
					// This object has already been applied by the filter,
					// now check if the property spec applies for this update.
					update = filter.apply(ctx, update)
					if len(update.ChangeSet) != 0 {
						fu.ObjectSet = append(fu.ObjectSet, update)
					}
				}
			case types.ObjectUpdateKindLeave: // Delete
				if _, back := lastLeave[update.Obj]; back {
					continue // sent above, before the enter
				}
				if _, ok := filter.refs[update.Obj]; !ok {
					continue
				}
				delete(filter.refs, update.Obj)
				undo.add(func() { filter.refs[update.Obj] = struct{}{} })
				fu.ObjectSet = append(fu.ObjectSet, update)
			}
		}

		if len(fu.ObjectSet) != 0 {
			set.FilterSet = append(set.FilterSet, fu)
		}
	}
	if len(set.FilterSet) != 0 {
		pc.pending = pageUpdateSet(body.Res.Returnval, maxObject)
		return true
	}
	return false
}

// WaitForUpdates is deprecated, but pyvmomi is still using it at the moment.
func (pc *PropertyCollector) WaitForUpdates(ctx *Context, r *types.WaitForUpdates) soap.HasFault {
	body := &methods.WaitForUpdatesBody{}

	res := pc.WaitForUpdatesEx(ctx, &types.WaitForUpdatesEx{
		This:    r.This,
		Version: r.Version,
	})

	if res.Fault() != nil {
		body.Fault_ = res.Fault()
	} else if set := res.(*methods.WaitForUpdatesExBody).Res.Returnval; set != nil {
		body.Res = &types.WaitForUpdatesResponse{
			Returnval: *set,
		}
	} else {
		// Local change: a wait ended by its context has no update.
		body.Res = &types.WaitForUpdatesResponse{
			Returnval: types.UpdateSet{Version: r.Version},
		}
	}

	return body
}

// Fetch is not documented in the vSphere SDK, but ovftool depends on it.
// A Fetch request is converted to a RetrievePropertiesEx method call by vcsim.
func (pc *PropertyCollector) Fetch(ctx *Context, req *internal.Fetch) soap.HasFault {
	body := new(internal.FetchBody)

	if req.This == vim25.ServiceInstance && req.Prop == "content" {
		content := ctx.Map.content()
		// ovftool uses API version for 6.0 and fails when these fields are non-nil; TODO
		content.VStorageObjectManager = nil
		content.HostProfileManager = nil
		content.HostSpecManager = nil
		content.CryptoManager = nil
		content.HostProfileManager = nil
		content.HealthUpdateManager = nil
		content.FailoverClusterConfigurator = nil
		content.FailoverClusterManager = nil
		body.Res = &internal.FetchResponse{
			Returnval: content,
		}
		return body
	}

	if ctx.Map.Get(req.This) == nil {
		// The Fetch method supports use of super class types, this is a quick hack to support the cases used by ovftool
		switch req.This.Type {
		case "ManagedEntity":
			for o := range ctx.Map.objects {
				if o.Value == req.This.Value {
					req.This.Type = o.Type
					break
				}
			}
		case "ComputeResource":
			req.This.Type = "Cluster" + req.This.Type
		}
	}

	res := pc.RetrievePropertiesEx(ctx, &types.RetrievePropertiesEx{
		SpecSet: []types.PropertyFilterSpec{{
			PropSet: []types.PropertySpec{{
				Type:    req.This.Type,
				PathSet: []string{req.Prop},
			}},
			ObjectSet: []types.ObjectSpec{{
				Obj: req.This,
			}},
		}}})

	if res.Fault() != nil {
		return res
	}

	obj := res.(*methods.RetrievePropertiesExBody).Res.Returnval.Objects[0]
	if len(obj.PropSet) == 0 {
		if len(obj.MissingSet) > 0 {
			fault := obj.MissingSet[0].Fault
			body.Fault_ = Fault(fault.LocalizedMessage, fault.Fault)
			return body
		}
		return res
	}

	body.Res = &internal.FetchResponse{
		Returnval: obj.PropSet[0].Val,
	}
	return body
}
