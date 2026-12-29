package bus

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/aperturerobotics/controllerbus/directive"
	"github.com/aperturerobotics/util/broadcast"
)

// errorsEqual compares two error slices for equality
func errorsEqual(a, b []error) bool {
	if len(a) != len(b) {
		return false
	}
	for i, errA := range a {
		errB := b[i]
		if (errA == nil) != (errB == nil) {
			return false
		}
		if errA != nil && errB != nil && errA.Error() != errB.Error() {
			return false
		}
	}
	return true
}

// ExecCollectValues collects one or more values while ctx is active and
// directive is not idle.
//
// Returns vals, ref, nil if the directive is idle.
// Returns err if any resolver returns an error.
// valDisposeCb is called if any of the values are no longer valid.
// valDisposeCb might be called multiple times.
// If err != nil, ref == nil.
// If waitOne=true, waits for at least one value before returning.
func ExecCollectValues[T directive.Value](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	waitOne bool,
	valDisposeCb func(),
) ([]T, directive.Instance, directive.Reference, error) {
	return ExecCollectValuesWithFilter[T](ctx, bus, dir, waitOne, valDisposeCb, nil)
}

// ExecCollectValuesWithFilter collects one or more values while ctx is active and
// directive is not idle, with an optional filter callback.
//
// filterCb is called for each value to determine if it should be included.
// If filterCb is nil, all values of type T are included.
// If filterCb returns false or an error, the value is not included.
//
// Returns vals, ref, nil if the directive is idle.
// Returns err if any resolver returns an error or if filterCb returns an error.
// valDisposeCb is called if any of the values are no longer valid.
// valDisposeCb might be called multiple times.
// If err != nil, ref == nil.
// If waitOne=true, waits for at least one value before returning.
func ExecCollectValuesWithFilter[T directive.Value](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	waitOne bool,
	valDisposeCb func(),
	filterCb func(val T) (bool, error),
) ([]T, directive.Instance, directive.Reference, error) {
	// Ensure the disposal callback fires at most once.
	var disposed atomic.Bool
	valDisposeCallback := func() {
		if !disposed.Swap(true) {
			if valDisposeCb != nil {
				valDisposeCb()
			}
		}
	}

	// Track collected values, errors, and idle state under bcast.
	var bcast broadcast.Broadcast
	var vals []T
	var valIDs []uint32
	var resErr error
	var idle bool
	var returned bool

	// Add the directive and handle value and disposal callbacks.
	di, ref, err := bus.AddDirective(
		ctx,
		dir,
		NewCallbackHandler(
			func(v directive.AttachedValue) {
				// Ignore values that do not match the requested type.
				val, valOk := v.GetValue().(T)
				if !valOk {
					return
				}

				// Apply filter if provided
				if filterCb != nil {
					ok, err := filterCb(val)
					if err != nil {
						locked := bcast.Lock()
						if !returned && resErr == nil {
							resErr = err
							locked.Broadcast()
						}
						locked.Unlock()
						return
					}
					if !ok {
						return
					}
				}

				// Record the accepted value until the caller returns.
				locked := bcast.Lock()
				if !returned {
					vals = append(vals, val)
					valIDs = append(valIDs, v.GetValueID())
					locked.Broadcast()
				}
				locked.Unlock()
			},
			func(v directive.AttachedValue) {
				// Ignore removals that do not match the requested type.
				_, valOk := v.GetValue().(T)
				if !valOk {
					return
				}

				// Remove the value before return or trigger disposal afterward.
				var cb func()
				locked := bcast.Lock()
				id := v.GetValueID()
				for i, valID := range valIDs {
					if valID == id {
						if returned {
							cb = valDisposeCallback
						} else {
							valIDs = slices.Clone(valIDs)
							valIDs[i] = valIDs[len(valIDs)-1]
							valIDs = valIDs[:len(valIDs)-1]
							vals = slices.Clone(vals)
							vals[i] = vals[len(vals)-1]
							var empty T
							vals[len(vals)-1] = empty
							vals = vals[:len(vals)-1]
							locked.Broadcast()
						}
						break
					}
				}
				locked.Unlock()
				if cb != nil {
					cb()
				}
			},
			func() {
				// Record disposal before return or notify the caller afterward.
				var cb func()
				locked := bcast.Lock()
				if returned {
					cb = valDisposeCallback
				} else if resErr == nil {
					resErr = directive.ErrDirectiveDisposed
					locked.Broadcast()
				}
				locked.Unlock()
				if cb != nil {
					cb()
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

	// Track idle transitions and resolver errors until returning.
	defer di.AddIdleCallback(func(isIdle bool, errs []error) {
		// Record idle state changes.
		locked := bcast.Lock()
		if idle != isIdle {
			idle = isIdle
			locked.Broadcast()
		}

		// Update resErr with the first active resolver error.
		var currentErr error
		for _, err := range errs {
			if err != nil {
				currentErr = err
				break
			}
		}
		if resErr != currentErr {
			resErr = currentErr
			locked.Broadcast()
		}
		locked.Unlock()
	})()

	// Wait until idle with enough values, an error, or context cancellation.
	for {
		locked := bcast.Lock()
		currVals, currResErr, currIdle, currRef := vals, resErr, idle, ref
		returnVals := currResErr == nil && currIdle && (!waitOne || len(currVals) != 0)
		returned = currResErr != nil || returnVals
		var waitCh <-chan struct{}
		if !returned {
			waitCh = locked.WaitCh()
		}
		locked.Unlock()
		if currResErr != nil {
			currRef.Release()
			return currVals, di, nil, currResErr
		}
		if returnVals {
			return currVals, di, currRef, nil
		}

		select {
		case <-ctx.Done():
			currRef.Release()
			return nil, nil, nil, context.Canceled
		case <-waitCh:
		}
	}
}

// ExecCollectValuesWatch collects values and calls a callback whenever the slice changes.
//
// The callback is called with a snapshot of the current values and resolver errors.
// Its behavior is determined by the waitIdle flag and the directive's state.
//
// Rules for Emitting:
//  1. If waitIdle is false: Any change (add, remove, error) triggers an immediate emit.
//  2. If waitIdle is true: Changes are buffered until the directive becomes idle.
//     The first emit occurs only when the directive becomes idle, even if the
//     collected value set is empty.
//  3. After the First Emit: Once the initial collection has been emitted, any
//     subsequent change (add, remove, error) will trigger an immediate emit,
//     regardless of the waitIdle flag.
//  4. Error Changes: Any change in the resolver error state (errors appearing,
//     disappearing, or changing) will trigger an immediate emit.
//
// The callback receives a slice of resolver errors. If any resolvers fail, their
// errors will be included in the slice. If all resolvers succeed, the slice will
// be empty. The callback can continue to be called as resolver errors come and go.
//
// The callback runs in a separate goroutine. If the callback returns an error,
// it will not be called again, and the error will be passed to errorCb.
//
// errorCb can be nil.
//
// Returns the directive instance and function for cleanup. If err != nil, ref == nil.
func ExecCollectValuesWatch[T directive.Value](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	waitIdle bool,
	callback func(resErr []error, vals []T) error,
	errorCb func(err error),
) (directive.Instance, func(), error) {
	return ExecCollectValuesWatchWithFilter(ctx, bus, dir, waitIdle, callback, errorCb, nil)
}

// ExecCollectValuesWatchWithFilter collects values and calls a callback whenever the slice changes,
// with an optional filter callback.
//
// filterCb is called for each value to determine if it should be included.
// If filterCb is nil, all values of type T are included.
// If filterCb returns false or an error, the value is not included.
//
// The callback is called with a snapshot of the current values and resolver errors.
// Its behavior is determined by the waitIdle flag and the directive's state.
//
// Rules for Emitting:
//  1. If waitIdle is false: Any change (add, remove, error) triggers an immediate emit.
//  2. If waitIdle is true: Changes are buffered until the directive becomes idle.
//     The first emit occurs only when the directive becomes idle, even if the
//     collected value set is empty.
//  3. After the First Emit: Once the initial collection has been emitted, any
//     subsequent change (add, remove, error) will trigger an immediate emit,
//     regardless of the waitIdle flag.
//  4. Error Changes: Any change in the resolver error state (errors appearing,
//     disappearing, or changing) will trigger an immediate emit.
//
// The callback receives a slice of resolver errors. If any resolvers fail, their
// errors will be included in the slice. If all resolvers succeed, the slice will
// be empty. The callback can continue to be called as resolver errors come and go.
//
// The callback runs in a separate goroutine. If the callback returns an error,
// it will not be called again, and the error will be passed to errorCb.
//
// errorCb can be nil.
//
// Returns the directive instance and function for cleanup. If err != nil, ref == nil.
func ExecCollectValuesWatchWithFilter[T directive.Value](
	ctx context.Context,
	bus Bus,
	dir directive.Directive,
	waitIdle bool,
	callback func(resErr []error, vals []T) error,
	errorCb func(err error),
	filterCb func(val T) (bool, error),
) (directive.Instance, func(), error) {
	// Track collected values, errors, and emit scheduling under bcast.
	var bcast broadcast.Broadcast
	var vals []T
	var valIDs []uint32
	var resErr []error
	var idle bool
	var emittedOnce bool // Set to true after the first emit and never reset.
	var pendingEmit bool

	// Add the directive and handle value, removal, and disposal callbacks.
	di, ref, err := bus.AddDirective(
		ctx,
		dir,
		NewCallbackHandler(
			func(v directive.AttachedValue) { // Add handler
				// Ignore values that do not match the requested type.
				val, valOk := v.GetValue().(T)
				if !valOk {
					return
				}

				// Apply filter if provided
				if filterCb != nil {
					ok, err := filterCb(val)
					if err != nil {
						locked := bcast.Lock()
						if len(resErr) == 0 {
							resErr = []error{err}
							pendingEmit = true
							locked.Broadcast()
						}
						locked.Unlock()
						return
					}
					if !ok {
						return
					}
				}

				// Append the accepted value and schedule an emit when ready.
				locked := bcast.Lock()
				vals = append(vals, val)
				valIDs = append(valIDs, v.GetValueID())
				if !waitIdle || emittedOnce {
					pendingEmit = true
					locked.Broadcast()
				}
				locked.Unlock()
			},
			func(v directive.AttachedValue) { // Remove handler
				// Ignore removals that do not match the requested type.
				_, valOk := v.GetValue().(T)
				if !valOk {
					return
				}

				// Remove the matching value and schedule an emit when ready.
				locked := bcast.Lock()
				id := v.GetValueID()
				for i, valID := range valIDs {
					if valID == id {
						valIDs[i] = valIDs[len(valIDs)-1]
						valIDs = valIDs[:len(valIDs)-1]
						vals[i] = vals[len(vals)-1]
						var empty T
						vals[len(vals)-1] = empty
						vals = vals[:len(vals)-1]
						if !waitIdle || emittedOnce {
							pendingEmit = true
							locked.Broadcast()
						}
						break
					}
				}
				locked.Unlock()
			},
			func() { // Dispose handler
				// Record directive disposal if no resolver error is active.
				locked := bcast.Lock()
				if len(resErr) == 0 {
					resErr = []error{directive.ErrDirectiveDisposed}
					pendingEmit = true
					locked.Broadcast()
				}
				locked.Unlock()
			},
		),
	)
	if err != nil {
		if ref != nil {
			ref.Release()
		}
		return nil, nil, err
	}

	// Track idle transitions and resolver error changes.
	relIdleCallback := di.AddIdleCallback(func(isIdle bool, errs []error) {
		// Record idle state before comparing resolver errors.
		locked := bcast.Lock()
		wasIdle := idle
		idle = isIdle

		// Update resErr with current error state and check if changed
		if !errorsEqual(resErr, errs) {
			resErr = slices.Clone(errs)
			pendingEmit = true
			locked.Broadcast()
			locked.Unlock()
			return
		}

		// If we just became idle and haven't emitted the initial set yet,
		// trigger the emit now. This is the core of the waitIdle logic.
		if !wasIdle && idle && !emittedOnce {
			pendingEmit = true
			locked.Broadcast()
		}
		locked.Unlock()
	})

	// Goroutine to handle callbacks
	go func() {
		defer relIdleCallback()

		// Drain pending snapshots until ctx ends or the callback fails.
		for {
			var currVals []T
			var currErr []error
			locked := bcast.Lock()
			currErr = slices.Clone(resErr)
			shouldEmit := pendingEmit
			pendingEmit = false
			waitCh := locked.WaitCh()
			if shouldEmit {
				// Mark that the emit has happened.
				// This is the one and only place this flag is set.
				emittedOnce = true
				currVals = slices.Clone(vals)
			}
			locked.Unlock()

			if shouldEmit {
				if err := callback(currErr, currVals); err != nil {
					if errorCb != nil {
						errorCb(err)
					}
					return // Stop processing on callback error.
				}
			}

			select {
			case <-ctx.Done():
				return
			case <-waitCh:
				// Await next broadcast
			}
		}
	}()

	return di, func() {
		relIdleCallback()
		ref.Release()
	}, nil
}
