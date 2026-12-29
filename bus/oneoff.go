package bus

import (
	"context"

	"github.com/aperturerobotics/controllerbus/directive"
	"github.com/aperturerobotics/util/broadcast"
)

// ExecIdleCallback is an idle callback for ExecOneOffWithFilter.
//
// idleCb is called with the idle state and list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
type ExecIdleCallback func(isIdle bool, errs []error) (bool, error)

// WaitWhenIdle returns an ExecIdleCallback that waits when the directive becomes idle.
//
// if ignoreErrors is false, returns any non-nil resolver error that occurs.
func WaitWhenIdle(ignoreErrors bool) ExecIdleCallback {
	return func(isIdle bool, errs []error) (bool, error) {
		if !ignoreErrors {
			for _, err := range errs {
				if err != nil {
					return false, err
				}
			}
		}
		return true, nil
	}
}

// ReturnWhenIdle returns an ExecIdleCallback that returns when the directive becomes idle.
func ReturnWhenIdle() ExecIdleCallback {
	return func(isIdle bool, errs []error) (bool, error) {
		if !isIdle {
			return true, nil
		}
		for _, err := range errs {
			if err != nil {
				return false, err
			}
		}
		return false, nil
	}
}

// ReturnIfIdle returns an ExecIdleCallback that returns when the directive becomes idle if true.
func ReturnIfIdle(returnIfIdle bool) ExecIdleCallback {
	if returnIfIdle {
		return ReturnWhenIdle()
	}
	return WaitWhenIdle(false)
}

// ExecOneOff executes a one-off directive.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
//
// If any resolvers return an error, returns that error.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
// If err != nil, ref == nil.
func ExecOneOff(
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
) (directive.AttachedValue, directive.Instance, directive.Reference, error) {
	return ExecOneOffWithFilter(ctx, bus, dir, idleCb, valDisposeCallback, nil)
}

// ExecOneOffWithFilter executes a one-off directive with a filter cb.
//
// Waits until the callback returns true before returning a value.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: if the directive becomes idle & any resolvers failed, returns the resolver error.
// errs is the list of errors from the resolvers (if any)
//
// If err != nil, ref == nil.
func ExecOneOffWithFilter(
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
	filterCb func(val directive.AttachedValue) (bool, error),
) (directive.AttachedValue, directive.Instance, directive.Reference, error) {
	// Track the first matching value, resolver error, and idle decision.
	var bcast broadcast.Broadcast
	var val directive.AttachedValue
	var resErr error
	var idle, wait bool

	// Default to catching resolver errors when idle.
	if idleCb == nil {
		idleCb = WaitWhenIdle(false)
	}

	// Add the directive and handle value and disposal callbacks.
	di, ref, err := bus.AddDirective(
		ctx,
		dir,
		NewCallbackHandler(
			func(v directive.AttachedValue) {
				locked := bcast.Lock()
				if val == nil && resErr == nil {
					ok := filterCb == nil
					if !ok {
						ok, resErr = filterCb(v)
						if resErr != nil {
							locked.Broadcast()
						}
					}
					if ok && resErr == nil {
						val = v
						locked.Broadcast()
					}
				}
				locked.Unlock()
			},
			func(v directive.AttachedValue) {
				// Skip removal bookkeeping when the caller supplied no dispose callback.
				if valDisposeCallback == nil {
					return
				}
				locked := bcast.Lock()
				valueRemoved := val != nil && val.GetValueID() == v.GetValueID()
				locked.Unlock()
				if valueRemoved {
					valDisposeCallback()
				}
			},
			func() {
				locked := bcast.Lock()
				if resErr == nil {
					resErr = directive.ErrDirectiveDisposed
					locked.Broadcast()
				}
				locked.Unlock()
				if valDisposeCallback != nil {
					valDisposeCallback()
				}
			},
		),
	)
	if err != nil {
		if ref != nil {
			ref.Release()
		}
		return nil, nil, nil, err
	}

	// Observe idle and resolver-error transitions until returning.
	defer di.AddIdleCallback(func(isIdle bool, errs []error) {
		// Update idle state and re-evaluate idleCb under bcast.
		locked := bcast.Lock()
		idle = isIdle
		wait, resErr = idleCb(idle, errs)
		locked.Broadcast()
		locked.Unlock()
	})()

	// Wait for a matching value, error, idle return, or context cancellation.
	for {
		locked := bcast.Lock()
		currVal, currResErr, currIdle, currWait := val, resErr, idle, wait
		var waitCh <-chan struct{}
		if currVal == nil && currResErr == nil && !(currIdle && !currWait) {
			waitCh = locked.WaitCh()
		}
		locked.Unlock()
		if currVal != nil {
			return currVal, di, ref, nil
		}
		if currResErr != nil || (currIdle && !currWait) {
			ref.Release()
			return nil, nil, nil, currResErr
		}

		select {
		case <-ctx.Done():
			ref.Release()
			return nil, nil, nil, context.Canceled
		case <-waitCh:
		}
	}
}

// ExecOneOffTyped executes a one-off directive with a value type.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
//
// If any resolvers return an error, returns that error.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
// If err != nil, ref == nil.
func ExecOneOffTyped[T comparable](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
) (directive.TypedAttachedValue[T], directive.Instance, directive.Reference, error) {
	return ExecOneOffWithFilterTyped[T](ctx, bus, dir, idleCb, valDisposeCallback, nil)
}

// ExecOneOffWithFilterTyped executes a one-off directive with a filter cb.
//
// Waits until the callback returns true before returning a value.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
//
// If err != nil, ref == nil.
func ExecOneOffWithFilterTyped[T comparable](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
	filterCb func(val directive.TypedAttachedValue[T]) (bool, error),
) (directive.TypedAttachedValue[T], directive.Instance, directive.Reference, error) {
	av, di, ref, err := ExecOneOffWithFilter(
		ctx,
		bus,
		dir,
		idleCb,
		valDisposeCallback,
		func(val directive.AttachedValue) (bool, error) {
			tval, ok := val.GetValue().(T)
			if !ok {
				return false, nil
			}
			if filterCb != nil {
				return filterCb(directive.NewTypedAttachedValue(val.GetValueID(), tval))
			}
			return true, nil
		},
	)
	if err != nil || ref == nil {
		return nil, di, ref, err
	}

	// we type asserted in filterCb above.
	avVal := av.GetValue().(T)
	return directive.NewTypedAttachedValue(av.GetValueID(), avVal), di, ref, nil
}

// ExecOneOffWithXfrm executes a one-off directive with a transformation filter cb.
//
// Waits until the callback returns true and nil err before returning.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
//
// If err != nil, ref == nil.
func ExecOneOffWithXfrm(
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
	xfrmCb func(val directive.AttachedValue) (directive.Value, bool, error),
) (directive.Value, directive.AttachedValue, directive.Instance, directive.Reference, error) {
	var xfrm directive.Value
	av, di, ref, err := ExecOneOffWithFilter(
		ctx,
		bus,
		dir,
		idleCb,
		valDisposeCallback,
		func(val directive.AttachedValue) (bool, error) {
			xval, ok, err := xfrmCb(val)
			if !ok || err != nil {
				return false, err
			}
			xfrm = xval
			return true, nil
		},
	)
	if err != nil || av == nil {
		// Cancellation can return before the transform callback finishes.
		return nil, av, di, ref, err
	}
	return xfrm, av, di, ref, err
}

// ExecOneOffWithXfrmTyped executes a one-off directive with a transformation filter cb.
//
// Waits until the callback returns true and nil err before returning.
// valDisposeCb is called if the value is no longer valid.
// valDisposeCb might be called multiple times.
//
// idleCb is called when idle with the list of resolver errors.
// idleCb should return (wait, error): if wait=true, continues to wait.
// if idleCb is nil: continues to wait when the directive becomes idle
// errs is the list of errors from the resolvers (if any)
//
// If err != nil, ref == nil.
func ExecOneOffWithXfrmTyped[T, R directive.ComparableValue](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	idleCb ExecIdleCallback,
	valDisposeCallback func(),
	xfrmCb func(val directive.TypedAttachedValue[T]) (R, bool, error),
) (R, directive.TypedAttachedValue[T], directive.Instance, directive.Reference, error) {
	var xfrm R
	av, di, ref, err := ExecOneOffWithFilterTyped(
		ctx,
		bus,
		dir,
		idleCb,
		valDisposeCallback,
		func(val directive.TypedAttachedValue[T]) (bool, error) {
			xval, ok, err := xfrmCb(val)
			if !ok || err != nil {
				return false, err
			}
			xfrm = xval
			return true, nil
		},
	)
	if err != nil || av == nil {
		// Cancellation can return before the transform callback finishes.
		var empty R
		return empty, av, di, ref, err
	}
	return xfrm, av, di, ref, err
}
