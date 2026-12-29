package controller

import (
	"context"
	"net/url"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"github.com/aperturerobotics/controllerbus/directive"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

// directiveInstance implements the directive instance interface.
type directiveInstance struct {
	// released indicates this instance is released
	released atomic.Bool
	// c is the parent directive controller
	c *Controller
	// ctx is canceled when the directive instance expires
	ctx context.Context
	// ctxCancel cancels ctx
	ctxCancel context.CancelFunc
	// id is the id of this instance
	// incremented by 1 each time a directive is added
	id uint32
	// dir is the directive.
	dir directive.Directive
	// valueOpts are the directive options
	valueOpts directive.ValueOptions
	// ident contains the identifier string
	// unset until GetDirectiveIdent is called for the first time.
	ident atomic.Pointer[string]

	// c.mtx guards below fields

	// ready indicates we called the initial set of handlers.
	// until ready=false, the directive instance is NOT idle.
	ready bool
	// destroyTimer is the timer to destroy after 0 refs
	destroyTimer *time.Timer
	// rels contains all release callbacks
	rels []*callback[func()]
	// idles contains all idle callbacks
	idles []*callback[directive.IdleCallback]
	// stateChanged contains all state changed callbacks
	stateChanged []*callback[directive.StateCallback]
	// stateChangedSnapshot contains the current state snapshot for stateChanged callbacks.
	// only populated when len(stateChanged) != 0 for performance
	// when this changes, call the stateChanged callbacks
	stateChangedSnapshot directiveStateSnapshot
	// stateChangedSkip coalesces nested mutations until their outer state check.
	stateChangedSkip bool
	// callingRefs indicates we are currently calling a ref callback
	callingRefCbs bool
	// refCbs is the callbacks queue
	// called when callingRefCbs=true and unlocked
	refCbs []callbackEvent
	// refs contains all directive instance references
	// all weak references are at the beginning of the list
	refs []*dirRef
	// res contains attached resolvers
	res []*resolver
	// valCtr is the ID of the next value
	// note: the first value ID is 1, not 0
	valCtr uint32
	// idle indicates there are no running resolvers
	// call the idle callbacks if/when this changes
	idle bool
	// full indicates we have more than MaxValueCap values.
	full bool
}

// newDirectiveInstance constructs a new directive instance with an initial reference.
func newDirectiveInstance(
	c *Controller,
	id uint32,
	dir directive.Directive,
	origin directive.Origin,
	h directive.ReferenceHandler,
) (*directiveInstance, directive.Reference) {
	i := &directiveInstance{
		c:         c,
		id:        id,
		dir:       dir,
		valueOpts: dir.GetValueOptions(),
	}
	// #nosec G118 -- cancel func is stored on directiveInstance and called when the instance is released.
	i.ctx, i.ctxCancel = context.WithCancel(c.ctx)
	// Directives added under the instance context have this instance as origin.
	i.ctx = directive.WithOrigin(i.ctx, directive.Origin{Directive: i})
	return i, i.addReferenceLocked(origin, h, false)
}

// GetContext returns a context that is canceled when Instance is released.
func (i *directiveInstance) GetContext() context.Context {
	return i.ctx
}

// GetDirective returns the underlying directive.
func (i *directiveInstance) GetDirective() directive.Directive {
	return i.dir
}

// GetDirectiveIdent returns a human-readable string identifying the directive.
//
// Ex: DoSomething or DoSomething<param=foo>
func (i *directiveInstance) GetDirectiveIdent() string {
	// Reuse the cached directive name when another caller already built it.
	existing := i.ident.Load()
	if existing != nil {
		return *existing
	}

	// Encode the directive's optional debug parameters.
	var dirDebugStr string
	debuggable, isDebuggable := i.dir.(directive.Debuggable)
	if isDebuggable {
		if debugVals := debuggable.GetDebugVals(); debugVals != nil {
			dirDebugStr = url.Values(debugVals).Encode()
			dirDebugStr, _ = url.PathUnescape(dirDebugStr)
		}
	}

	// Cache the complete display name for later callers.
	dirNameDebugStr := i.dir.GetName()
	if dirDebugStr != "" {
		dirNameDebugStr += "<" + dirDebugStr + ">"
	}
	i.ident.CompareAndSwap(nil, &dirNameDebugStr)
	return dirNameDebugStr
}

// GetResolverErrors returns a snapshot of any errors returned by resolvers.
func (i *directiveInstance) GetResolverErrors() []error {
	i.c.mtx.Lock()
	errs := i.getResolverErrsLocked()
	i.c.mtx.Unlock()
	return errs
}

// GetReferences returns a snapshot of the live references and their origins.
func (i *directiveInstance) GetReferences() []directive.ReferenceInfo {
	// Snapshot reference metadata under the controller lock.
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()
	refs := make([]directive.ReferenceInfo, len(i.refs))
	for idx, ref := range i.refs {
		refs[idx] = directive.ReferenceInfo{Origin: ref.origin, Weak: ref.weak}
	}
	return refs
}

// getResolverErrsLocked returns the list of resolver errors while c.mtx is locked.
func (i *directiveInstance) getResolverErrsLocked() []error {
	var errs []error
	for _, resolver := range i.res {
		if err := resolver.err; err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// maxRetainedRefCbsCap limits the cleared callback queue slice kept per instance.
const maxRetainedRefCbsCap = 64

// directiveStateSnapshot is a snapshot of the state for a StateCallback.
type directiveStateSnapshot struct {
	set          bool // set to false if not populated
	idle         bool
	errs         []error
	attachedVals []directive.AttachedValue
}

// callbackEventKind selects which typed callback payload a callbackEvent carries.
type callbackEventKind uint8

const (
	// callbackFunc invokes a plain function callback.
	callbackFunc callbackEventKind = iota
	// callbackValueAdded invokes HandleValueAdded on refHandler.
	callbackValueAdded
	// callbackValueRemoved invokes HandleValueRemoved if removedRef is still live.
	callbackValueRemoved
	// callbackInstanceDisposed invokes HandleInstanceDisposed on refHandler.
	callbackInstanceDisposed
	// callbackIdle invokes an IdleCallback with state.idle and state.errs.
	callbackIdle
	// callbackState invokes a StateCallback with state.
	callbackState
)

// callbackEvent is a queued callback to call while c.mtx is unlocked.
type callbackEvent struct {
	// kind selects which fields below are read by call.
	kind callbackEventKind
	// fn is the plain callback for callbackFunc.
	fn func()
	// refHandler receives value-added and instance-disposed events.
	refHandler directive.ReferenceHandler
	// removedRef is checked for release before delivering callbackValueRemoved.
	removedRef *dirRef
	// val is the attached value for callbackValueAdded and callbackValueRemoved.
	val *value
	// idleCb receives callbackIdle events.
	idleCb directive.IdleCallback
	// stateCb receives callbackState events.
	stateCb directive.StateCallback
	// state carries the snapshot for callbackIdle and callbackState events.
	state directiveStateSnapshot
}

// call invokes the callback event with c.mtx unlocked.
func (e callbackEvent) call(i *directiveInstance) {
	switch e.kind {
	case callbackFunc:
		if e.fn != nil {
			e.fn()
		}
	case callbackValueAdded:
		if e.refHandler != nil && e.val != nil {
			e.refHandler.HandleValueAdded(i, e.val)
		}
	case callbackValueRemoved:
		if e.removedRef == nil || e.val == nil {
			return
		}
		if e.removedRef.released.Load() || e.removedRef.h == nil {
			return
		}
		e.removedRef.h.HandleValueRemoved(i, e.val)
	case callbackInstanceDisposed:
		if e.refHandler != nil {
			e.refHandler.HandleInstanceDisposed(i)
		}
	case callbackIdle:
		if e.idleCb != nil {
			e.idleCb(e.state.idle, e.state.errs)
		}
	case callbackState:
		if e.stateCb != nil {
			e.stateCb(e.state.idle, e.state.errs, e.state.attachedVals)
		}
	}
}

// getDirectiveStateSnapshotLocked returns the latest snapshot or populates it if empty.
func (i *directiveInstance) getDirectiveStateSnapshotLocked() directiveStateSnapshot {
	if i.stateChangedSnapshot.set {
		return i.stateChangedSnapshot
	}

	// populate values
	i.populateDirectiveStateSnapshotLocked()
	return i.stateChangedSnapshot
}

// populateDirectiveStateSnapshotLocked re-populates the entire state snapshot field.
func (i *directiveInstance) populateDirectiveStateSnapshotLocked() {
	i.stateChangedSnapshot.idle = i.ready && i.idle
	i.stateChangedSnapshot.errs = i.getResolverErrsLocked()
	i.stateChangedSnapshot.attachedVals = i.getResolverAttachedValsLocked()
	i.stateChangedSnapshot.set = true
}

// deferCheckStateChanged returns a function to defer state change checking.
// Usage: defer i.deferCheckStateChanged()()
func (i *directiveInstance) deferCheckStateChanged() func() {
	// If already skipping or no state callbacks, return empty function
	if i.stateChangedSkip || len(i.stateChanged) == 0 {
		return func() {}
	}

	// Set skip flag and return function to check state changes
	i.stateChangedSkip = true
	return func() {
		// End the mutation batch before callbacks unlock the controller.
		// Concurrent and reentrant changes must queue their own snapshots.
		i.stateChangedSkip = false
		i.maybeCallStateChanged()
	}
}

// maybeCallStateChanged checks if state changed and calls callbacks if so.
func (i *directiveInstance) maybeCallStateChanged() {
	// Skip state notification when there are no observers or the snapshot is current.
	if len(i.stateChanged) == 0 || i.stateChangedSnapshot.set {
		return
	}

	// Populate current state snapshot
	i.populateDirectiveStateSnapshotLocked()

	// Enqueue typed state events for live observers and drain them unlocked.
	snapshot := i.stateChangedSnapshot
	for _, stateCb := range i.stateChanged {
		if !stateCb.released.Load() && stateCb.cb != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind:    callbackState,
				stateCb: stateCb.cb,
				state:   snapshot,
			})
		}
	}
	i.flushCallbackEventsLocked()
}

// getResolverAttachedValsLocked returns the list of values while c.mtx is locked.
func (i *directiveInstance) getResolverAttachedValsLocked() []directive.AttachedValue {
	// count size for slice
	var numVals int
	for _, resolver := range i.res {
		numVals += len(resolver.vals)
	}

	// Allocate one snapshot containing every currently attached value.
	vals := make([]directive.AttachedValue, 0, numVals)
	for _, resolver := range i.res {
		for _, val := range resolver.vals {
			vals = append(vals, val)
		}
	}

	return vals
}

// AddReference adds a reference to the directive.
// cb is called for each value.
// cb calls should return immediately.
// returns nil if the directive is already expired.
// If marked as a weak ref, the handler will not count towards the ref count.
// The reference records the Origin carried by ctx.
func (i *directiveInstance) AddReference(ctx context.Context, cb directive.ReferenceHandler, weakRef bool) directive.Reference {
	origin := directive.OriginFromContext(ctx)
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()
	return i.addReferenceLocked(origin, cb, weakRef)
}

// addReferenceLocked adds a reference while i.c.mtx is locked.
// returns nil if the directive is already expired.
func (i *directiveInstance) addReferenceLocked(origin directive.Origin, cb directive.ReferenceHandler, weakRef bool) directive.Reference {
	// Return an already-released reference if the directive has ended.
	ref := &dirRef{di: i, h: cb, weak: weakRef, origin: origin}
	if i.released.Load() {
		ref.released.Store(true)
		if ref.h != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind:       callbackInstanceDisposed,
				refHandler: ref.h,
			})
			i.flushCallbackEventsLocked()
		}
		return ref
	}

	// Insert weak references before strong references for disposal checks.
	firstRef := len(i.refs) == 0
	firstNonWeakRef := !firstRef && !weakRef && i.refs[len(i.refs)-1].weak
	if weakRef {
		i.refs = append([]*dirRef{ref}, i.refs...)
	} else {
		i.refs = append(i.refs, ref)
	}

	// Keep the directive alive when its first strong reference arrives.
	if !weakRef && (firstRef || firstNonWeakRef) {
		i.handleReferencedLocked()
	}
	i.c.broadcastLocked()

	// Enqueue existing values for the new reference without per-value closures.
	if cb != nil {
		for _, res := range i.res {
			for _, val := range res.vals {
				i.refCbs = append(i.refCbs, callbackEvent{
					kind:       callbackValueAdded,
					refHandler: cb,
					val:        val,
				})
			}
		}
		i.flushCallbackEventsLocked()
	}
	return ref
}

// removeReferenceLocked removes a reference while i.c.mtx is locked.
func (i *directiveInstance) removeReferenceLocked(ref *dirRef) {
	for idx, iref := range i.refs {
		if iref == ref {
			i.refs = append(i.refs[:idx], i.refs[idx+1:]...)
			ref.released.Store(true)
			i.c.broadcastLocked()
			anyNonWeakRefs := len(i.refs) != 0 && !i.refs[len(i.refs)-1].weak
			if !anyNonWeakRefs {
				i.handleUnreferencedLocked()
			}
			break
		}
	}
}

// handleReferencedLocked handles when we reach 1 non-weak reference while i.c.mtx is locked
func (i *directiveInstance) handleReferencedLocked() {
	if i.released.Load() {
		return
	}
	// cancel dispose callback
	if i.destroyTimer != nil {
		_ = i.destroyTimer.Stop()
		i.destroyTimer = nil
	}
}

// countRunningResolversLocked counts the number of non-idle running resolvers.
func (i *directiveInstance) countRunningResolversLocked() int {
	var count int
	for _, res := range i.res {
		if !res.idle && !res.exited {
			count++
		}
	}
	return count
}

// anyValuesLocked checks if any values have been associated with the resolvers.
func (i *directiveInstance) anyValuesLocked() bool {
	for _, res := range i.res {
		if len(res.vals) != 0 {
			return true
		}
	}
	return false
}

// countValuesLocked counts the number of values attached to the resolvers.
func (i *directiveInstance) countValuesLocked() int {
	var count int
	for _, res := range i.res {
		count += len(res.vals)
	}
	return count
}

// handleUnreferencedLocked handles when we reach 0 non-weak references while i.c.mtx is locked.
func (i *directiveInstance) handleUnreferencedLocked() {
	if i.released.Load() {
		return
	}
	disposeDur := i.valueOpts.UnrefDisposeDur
	disposeEmptyImmediate := i.valueOpts.UnrefDisposeEmptyImmediate
	if disposeDur == 0 || (disposeEmptyImmediate && !i.anyValuesLocked()) {
		i.removeLocked()
	} else if i.destroyTimer == nil {
		var destroyTimer *time.Timer
		destroyTimer = time.AfterFunc(disposeDur, func() {
			if i.released.Load() {
				return
			}
			i.c.mtx.Lock()
			if !i.released.Load() && destroyTimer == i.destroyTimer {
				i.destroyTimer = nil
				i.removeLocked()
			}
			i.c.mtx.Unlock()
		})
		i.destroyTimer = destroyTimer
	}
}

// handleFullLocked handles reaching the max value cap.
func (i *directiveInstance) handleFullLocked() {
	// already full
	if i.full {
		return
	}

	// mark as full
	i.full = true

	// we have enough values, reaching the maxVals cap
	// mark resolvers with values as idle
	// cancel non-idle resolvers with no values
	for _, res := range i.res {
		if res.idle {
			continue
		}
		if !res.exited && len(res.vals) == 0 {
			res.stopped = true
			res.updateContextLocked(nil)
		} else {
			res.idle = true
		}
	}

	// check if the directive became idle
	i.handleIdleStateLocked()
}

// handleNotFullLocked handles going below the max value cap.
func (i *directiveInstance) handleNotFullLocked() {
	if !i.full {
		return
	}

	i.full = false
	// restart resolvers that exited with errors and/or were killed
	for _, res := range i.res {
		if (res.exited && res.err != nil) || res.stopped {
			res.updateContextLocked(&i.ctx)
		}
	}
}

// checkFullLocked checks if we have reached the maximum value cap.
func (i *directiveInstance) checkFullLocked() {
	// Compare the current value count with the configured cap.
	maxVals := i.valueOpts.MaxValueCount
	if maxVals == 0 {
		return
	}

	// Apply the transition into or out of the full state.
	valueCount := i.countValuesLocked()
	isFull := valueCount >= maxVals
	if isFull {
		i.handleFullLocked()
	} else {
		i.handleNotFullLocked()
	}
}

// handleIdleStateLocked checks if the idle state of the instance changes & handles that if so.
func (i *directiveInstance) handleIdleStateLocked() {
	// true if there are no running resolvers and the instance is ready.
	idle := i.countRunningResolversLocked() == 0 && i.ready
	if i.idle == idle {
		return
	}

	// Invalidate the state snapshot before publishing the new idle state.
	defer i.deferCheckStateChanged()()
	i.idle = idle
	i.stateChangedSnapshot = directiveStateSnapshot{} // mark state as changed

	// Publish the idle transition through the existing callback queue.
	i.notifyIdleCallbacksLocked()
}

// notifyIdleCallbacksLocked publishes current idle state and resolver errors.
// The controller mutex is held by the caller.
func (i *directiveInstance) notifyIdleCallbacksLocked() {
	// Skip idle notifications when no callback is registered.
	if len(i.idles) == 0 {
		return
	}

	// Capture the idle state and resolver errors for every observer.
	idle := i.ready && i.idle
	errs := i.getResolverErrsLocked()
	for _, idleCb := range i.idles {
		if !idleCb.released.Load() && idleCb.cb != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind:   callbackIdle,
				idleCb: idleCb.cb,
				state:  directiveStateSnapshot{idle: idle, errs: errs},
			})
		}
	}
	i.flushCallbackEventsLocked()
}

// removeReleaseCallbackLocked removes a release callback while i.c.mtx is locked.
func (i *directiveInstance) removeReleaseCallbackLocked(cb *callback[func()]) {
	i.rels = removeFromCallbacks(i.rels, cb)
}

// removeIdleCallbackLocked removes a idle callback while i.c.mtx is locked.
func (i *directiveInstance) removeIdleCallbackLocked(cb *callback[directive.IdleCallback]) {
	i.idles = removeFromCallbacks(i.idles, cb)
}

// removeStateCallbackLocked removes a state callback while i.c.mtx is locked.
func (i *directiveInstance) removeStateCallbackLocked(cb *callback[directive.StateCallback]) {
	i.stateChanged = removeFromCallbacks(i.stateChanged, cb)
}

// addValueLocked adds a value to the instance while i.c.mtx is locked
func (i *directiveInstance) addValueLocked(res *resolver, val directive.Value) (uint32, bool) {
	// Defer state notification until the value and its cap state agree.
	defer i.deferCheckStateChanged()()

	// Reject a value that would exceed the hard cap.
	maxVals := i.valueOpts.MaxValueCount
	if maxVals != 0 && i.countValuesLocked() >= maxVals && i.valueOpts.MaxValueHardCap {
		return 0, false
	}

	// Allocate the next value identifier.
	i.valCtr++
	vid := i.valCtr

	// Attach the value before notifying references.
	v := &value{id: vid, val: val}
	res.vals = append(res.vals, v)
	i.stateChangedSnapshot = directiveStateSnapshot{} // mark state as changed

	// Notify live references before updating the directive cap.
	for _, ref := range i.refs {
		if !ref.released.Load() && ref.h != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind:       callbackValueAdded,
				refHandler: ref.h,
				val:        v,
			})
		}
	}
	i.flushCallbackEventsLocked()
	i.checkFullLocked()

	return vid, true
}

// removeValueLocked removes a value from the instance while i.c.mtx is locked
func (i *directiveInstance) removeValueLocked(res *resolver, valID uint32) (directive.Value, bool) {
	for idx := 0; idx < len(res.vals); idx++ {
		val := res.vals[idx]
		if val.id == valID {
			res.vals = append(res.vals[:idx], res.vals[idx+1:]...)
			i.onValuesRemovedLocked(val)
			return val.val, true
		}
	}
	return nil, false
}

// addValueRemovedCallbackLocked adds a callback to be called when the given value id is removed.
// returns nil, nil, false if the value was not found
func (i *directiveInstance) addValueRemovedCallbackLocked(res *resolver, valID uint32, cb func()) (directive.Value, func(), bool) {
	for idx := 0; idx < len(res.vals); idx++ {
		val := res.vals[idx]
		if val.id == valID {
			val.removeCallbackCtr++
			cbID := val.removeCallbackCtr
			vrc := &valueRemoveCallback{id: cbID, cb: cb}
			val.removeCallbacks = append(val.removeCallbacks, vrc)
			relLocked := func() {
				if !vrc.released.Swap(true) {
					for k := 0; k < len(val.removeCallbacks); k++ {
						if val.removeCallbacks[k].id == cbID {
							val.removeCallbacks = append(val.removeCallbacks[:k], val.removeCallbacks[k+1:]...)
							break
						}
					}
				}
			}
			return val.val, func() {
				i.c.mtx.Lock()
				defer i.c.mtx.Unlock()
				relLocked()
			}, true
		}
	}

	// not found
	return nil, nil, false
}

// addResolverRemovedCallbackLocked adds a callback to be called when the given resolver is removed.
// returns nil, nil, false if the resolver was already removed
func (i *directiveInstance) addResolverRemovedCallbackLocked(res *resolver, cb func()) (func(), bool) {
	// Register the resolver removal callback while the resolver is attached.
	if !slices.Contains(i.res, res) {
		return nil, false
	}

	// Make callback release idempotent under the controller lock.
	rel := newCallback(cb)
	res.rels = append(res.rels, rel)
	relLocked := func() {
		if !rel.released.Swap(true) {
			for k := 0; k < len(res.rels); k++ {
				if res.rels[k] == rel {
					res.rels = append(res.rels[:k], res.rels[k+1:]...)
					break
				}
			}
		}
	}
	return func() {
		i.c.mtx.Lock()
		defer i.c.mtx.Unlock()
		relLocked()
	}, true
}

// attachStartSubResolverLocked adds and starts a sub-resolver for a parent resolver.
// returns nil, nil, false if the resolver was already removed
func (i *directiveInstance) attachStartSubResolverLocked(res *resolver, subRes directive.Resolver, removedCb func()) (func(), bool) {
	// Reject child resolvers whose parent registration has ended.
	if !slices.Contains(i.res, res) || res.hnd.rel.Load() || i.released.Load() {
		return nil, false
	}

	// Attach the child with its removal callback.
	subResReg := newResolver(i, res.hnd, subRes)
	if removedCb != nil {
		subResReg.rels = append(subResReg.rels, newCallback(removedCb))
	}
	i.attachStartResolverLocked(subResReg)

	return func() {
		i.c.mtx.Lock()
		defer i.c.mtx.Unlock()
		i.removeResolverLocked(-1, subResReg)
	}, true
}

// onValuesRemovedLocked is called after removing values from a resolver.
func (i *directiveInstance) onValuesRemovedLocked(vals ...*value) {
	// Skip value removal notification when nothing was removed.
	if len(vals) == 0 {
		return
	}

	// Invalidate the snapshot before publishing removals.
	defer i.deferCheckStateChanged()()
	i.stateChangedSnapshot = directiveStateSnapshot{} // mark state as changed

	// Enqueue removal callbacks and reference events in their existing order.
	for _, val := range vals {
		for _, removedCallback := range val.removeCallbacks {
			if !removedCallback.released.Swap(true) && removedCallback.cb != nil {
				i.refCbs = append(i.refCbs, callbackEvent{
					kind: callbackFunc,
					fn:   removedCallback.cb,
				})
			}
		}
		val.removeCallbacks = nil

		for _, ref := range i.refs {
			if !ref.released.Load() && ref.h != nil {
				i.refCbs = append(i.refCbs, callbackEvent{
					kind:       callbackValueRemoved,
					removedRef: ref,
					val:        val,
				})
			}
		}
	}
	i.flushCallbackEventsLocked()
	i.checkFullLocked()
}

// AddDisposeCallback adds a callback that will be called when the instance
// is disposed, either when Close() is called, or when the reference count
// drops to zero. The callback may occur immediately if the instance is
// already disposed, but will be made in a new goroutine.
// Returns a callback release function.
func (i *directiveInstance) AddDisposeCallback(cb func()) func() {
	// Observe disposal and register its callback under one lock.
	i.c.mtx.Lock()
	if i.released.Load() {
		i.c.mtx.Unlock()
		cb()
		return func() {}
	}
	rel := newCallback(cb)
	i.rels = append(i.rels, rel)
	i.c.mtx.Unlock()
	return func() {
		if !rel.released.Swap(true) {
			i.c.mtx.Lock()
			i.removeReleaseCallbackLocked(rel)
			i.c.mtx.Unlock()
		}
	}
}

// AddIdleCallback observes idle state and removal of resolver errors.
// Called immediately with the initial state.
// Returns a callback release function.
func (i *directiveInstance) AddIdleCallback(cb directive.IdleCallback) func() {
	// Register the idle callback before publishing the current state.
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()

	// Record the current idle state and resolver errors for the callback.
	cbCtr := newCallback(cb)
	i.idles = append(i.idles, cbCtr)
	isIdle := i.ready && i.idle
	errs := i.getResolverErrsLocked()

	// Publish the initial state through the existing callback queue.
	i.refCbs = append(i.refCbs, callbackEvent{
		kind:   callbackIdle,
		idleCb: cb,
		state:  directiveStateSnapshot{idle: isIdle, errs: errs},
	})
	i.flushCallbackEventsLocked()

	return func() {
		if !cbCtr.released.Swap(true) {
			i.c.mtx.Lock()
			i.removeIdleCallbackLocked(cbCtr)
			i.c.mtx.Unlock()
		}
	}
}

// AddStateCallback adds a callback that will be called when the directive state changes.
// Called when any of the parameters of the callback change.
// This is more expensive than AddIdleCallback or AddDisposeCallback.
// Returns a callback release function.
func (i *directiveInstance) AddStateCallback(cb directive.StateCallback) func() {
	// Register the state callback under the controller lock.
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()

	// Capture the current state for the new callback.
	cbCtr := newCallback(cb)
	i.stateChanged = append(i.stateChanged, cbCtr)
	stateSnapshot := i.getDirectiveStateSnapshotLocked()

	// Publish the initial state through the existing callback queue.
	i.refCbs = append(i.refCbs, callbackEvent{
		kind:    callbackState,
		stateCb: cb,
		state:   stateSnapshot,
	})
	i.flushCallbackEventsLocked()

	return func() {
		if !cbCtr.released.Swap(true) {
			i.c.mtx.Lock()
			i.removeStateCallbackLocked(cbCtr)
			i.c.mtx.Unlock()
		}
	}
}

// Close cancels the directive instance.
func (i *directiveInstance) Close() {
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()
	if !i.released.Swap(true) {
		i.removeLocked()
	}
}

// CloseIfUnreferenced cancels the directive instance if there are no refs.
//
// This bypasses the unref dispose timer.
// If inclWeakRefs=true, keeps the instance if there are any weak refs.
// Returns if the directive instance was closed.
func (i *directiveInstance) CloseIfUnreferenced(inclWeakRefs bool) bool {
	// Dispose only after checking both release state and reference strength.
	i.c.mtx.Lock()
	defer i.c.mtx.Unlock()
	if i.released.Load() {
		return true
	}
	hasRefs := len(i.refs) != 0
	if hasRefs && !inclWeakRefs {
		// if the last ref in the list is a weak ref
		// there are only weak refs, mark as unreferenced.
		hasRefs = !i.refs[len(i.refs)-1].weak
	}
	if !hasRefs && !i.released.Swap(true) {
		i.removeLocked()
	}
	return i.released.Load()
}

// callHandlerUnlocked calls the HandleDirective function while i.c.mtx is not locked.
//
// expects c.mtx to not be locked
func (i *directiveInstance) callHandlerUnlocked(handler *handler) (res []*resolver, err error) {
	// Convert a handler panic into a resolver construction failure.
	defer func() {
		if rerr := recover(); rerr != nil {
			perr := handlePanic(i.logger(), rerr)
			if err == nil {
				err = perr
			}
		}
	}()

	// Call the handler without holding the controller mutex.
	resolvers, err := handler.handleDirective(i.ctx, i)
	if err != nil {
		return nil, err
	}
	out := make([]*resolver, len(resolvers))
	for x, resolver := range resolvers {
		out[x] = newResolver(i, handler, resolver)
	}
	return out, nil
}

// attachStartResolverLocked attaches and starts a resolver while i.c.mtx is locked.
func (i *directiveInstance) attachStartResolverLocked(res *resolver) {
	// A pending handler call owns no attached resolver. Removal is terminal:
	// only a live handler and directive may attach its returned resolvers.
	// The controller mutex serializes this transition with both removals.
	if i.released.Load() || res.hnd.rel.Load() {
		return
	}

	// Publish the resolver before starting it or notifying idle callbacks.
	i.res = append(i.res, res)
	if i.full {
		// already full => already idle => don't call handleIdleStateLocked.
		// Mark it stopped so handleNotFullLocked starts it below the cap.
		res.idle = true
		res.updateContextLocked(nil)
		res.stopped = true
	} else {
		// we possibly just transitioned from idle => not idle.
		res.updateContextLocked(&i.ctx)
		i.handleIdleStateLocked()
	}
}

// removeLocked removes the directive instance from the controller while c.mtx is locked.
func (i *directiveInstance) removeLocked() {
	// Mark the instance released and stop its context and disposal timer.
	i.released.Store(true)
	i.ctxCancel()
	if i.destroyTimer != nil {
		_ = i.destroyTimer.Stop()
		i.destroyTimer = nil
	}

	// Remove the instance from the ID-ordered directive slice.
	diIdx := slices.Index(i.c.dir, i)
	if diIdx < 0 {
		return
	}
	if i.debugEnabled() {
		i.logger().Debug("removed directive")
	}
	last := len(i.c.dir) - 1
	copy(i.c.dir[diIdx:], i.c.dir[diIdx+1:])
	i.c.dir[last] = nil
	i.c.dir = i.c.dir[:last]

	// Remove the instance from its name bucket and drop empty buckets.
	name := i.dir.GetName()
	if bucket := i.c.dirByName[name]; len(bucket) != 0 {
		if bIdx := slices.Index(bucket, i); bIdx >= 0 {
			bLast := len(bucket) - 1
			bucket[bIdx] = bucket[bLast]
			bucket[bLast] = nil
			if bLast == 0 {
				delete(i.c.dirByName, name)
			} else {
				i.c.dirByName[name] = bucket[:bLast]
			}
		}
	}

	// Signal directive list watchers after updating both indexes.
	i.c.broadcastLocked()

	// Clear all idle callbacks before retiring resolvers.
	for _, idle := range i.idles {
		idle.released.Store(true)
	}
	i.idles = nil

	// Remove all resolvers and all values emitted by those resolvers.
	for len(i.res) != 0 {
		resIdx := len(i.res) - 1
		i.removeResolverLocked(resIdx, i.res[resIdx])
	}

	// Queue directive dispose callbacks and reference disposal events.
	for _, cb := range i.rels {
		if !cb.released.Swap(true) && cb.cb != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind: callbackFunc,
				fn:   cb.cb,
			})
		}
	}
	for _, ref := range i.refs {
		if !ref.released.Swap(true) && ref.h != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind:       callbackInstanceDisposed,
				refHandler: ref.h,
			})
		}
	}
	i.rels = nil
	i.flushCallbackEventsLocked()
	i.refs = nil
}

// removeHandlerLocked removes all resolvers associated with the handler.
// caller locks c.mtx
func (i *directiveInstance) removeHandlerLocked(hnd *handler) {
	for idx := 0; idx < len(i.res); idx++ {
		res := i.res[idx]
		if res.hnd == hnd {
			i.removeResolverLocked(idx, res)
			idx--
		}
	}
}

// removeResolverLocked removes the given resolver while c.mtx is locked.
// cancels the resolver and removes all values associated with it.
// if resIdx >= 0 removes that index from i.res, otherwise searches.
func (i *directiveInstance) removeResolverLocked(resIdx int, rres *resolver) {
	// search for the resolver in the list if necessary
	if resIdx < 0 {
		resIdx = slices.Index(i.res, rres)
		if resIdx < 0 {
			return
		}
	}

	// Defer state notification while retiring the resolver.
	defer i.deferCheckStateChanged()()
	i.stateChangedSnapshot = directiveStateSnapshot{}
	previousIdle := i.idle

	// remove the resolver from the list
	i.res = append(i.res[:resIdx], i.res[resIdx+1:]...)

	// Cancel the resolver after removing its registration.
	rres.updateContextLocked(nil)

	// Remove every value associated with the retired resolver.
	vals := rres.vals
	rres.vals = nil
	i.onValuesRemovedLocked(vals...)

	// Notify resolver removal callbacks after removing its values.
	for _, cb := range rres.rels {
		if !cb.released.Swap(true) && cb.cb != nil {
			i.refCbs = append(i.refCbs, callbackEvent{
				kind: callbackFunc,
				fn:   cb.cb,
			})
		}
	}
	rres.rels = nil
	i.flushCallbackEventsLocked()

	// Publish a changed error list even if the idle state stays the same.
	i.handleIdleStateLocked()
	if rres.err != nil && previousIdle == i.idle {
		i.notifyIdleCallbacksLocked()
	}
}

// flushCallbackEventsLocked drains queued callback events with c.mtx unlocked.
// If another dispatcher is already draining the queue, the caller returns and
// lets that dispatcher deliver the newly appended events in FIFO order.
func (i *directiveInstance) flushCallbackEventsLocked() {
	// Skip when already dispatching or when no events are queued.
	if i.callingRefCbs || len(i.refCbs) == 0 {
		return
	}

	// Drain batches while preserving FIFO order for reentrant enqueues.
	i.callingRefCbs = true
	for len(i.refCbs) != 0 {
		cbs := i.refCbs
		i.refCbs = nil
		i.c.mtx.Unlock()
		for _, cb := range cbs {
			i.callCallbackEvent(cb)
		}
		clear(cbs)
		i.c.mtx.Lock()
		if i.refCbs == nil {
			// Reuse the cleared backing slice when no reentrant events arrived.
			if cap(cbs) <= maxRetainedRefCbsCap {
				i.refCbs = cbs[:0]
			}
			break
		}
	}
	i.callingRefCbs = false
}

// callCallbackEvent invokes one queued callback event and recovers panics.
func (i *directiveInstance) callCallbackEvent(cb callbackEvent) {
	// Convert panics inside user callbacks into logged errors.
	defer func() {
		if rerr := recover(); rerr != nil {
			_ = handlePanic(i.logger(), rerr)
		}
	}()
	cb.call(i)
}

// handlePanic converts a panic error into a regular error
func handlePanic(le *logrus.Entry, panicErr any) error {
	// Convert the recovered panic to an error before logging it.
	debug.PrintStack()
	e, eOk := panicErr.(error)
	if !eOk {
		e = errors.Errorf("%v", panicErr)
	}
	le.WithError(e).Error("callback panic")
	return e
}

// debugEnabled reports whether debug logging is enabled for this instance.
func (i *directiveInstance) debugEnabled() bool {
	return i.c.le != nil && i.c.le.Logger != nil && i.c.le.Logger.IsLevelEnabled(logrus.DebugLevel)
}

// logger returns the logger for this instance
// no locks required
func (i *directiveInstance) logger() *logrus.Entry {
	return i.c.le.WithField("directive", i.GetDirectiveIdent())
}

// _ is a type assertion
var _ directive.Instance = (*directiveInstance)(nil)
