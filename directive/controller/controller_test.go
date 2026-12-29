package controller

import (
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/aperturerobotics/controllerbus/directive"
	directive_mock "github.com/aperturerobotics/controllerbus/directive/mock"
	"github.com/sirupsen/logrus"
)

// TestRemovedHandlerRejectsPendingResolvers pauses a handler until removal
// finishes, then requires its late result to remain outside the directive.
func TestRemovedHandlerRejectsPendingResolvers(t *testing.T) {
	// Hold the handler call while another goroutine removes its registration.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctrl := NewController(ctx, nil)
	entered := make(chan struct{})
	resume := make(chan struct{})
	remove, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
		close(entered)
		select {
		case <-resume:
			return directive.R(directive.NewValueResolver([]string{"removed host"}), nil)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)

	// Begin a directive and remove the handler before its resolver returns.
	done := make(chan *directiveInstance, 1)
	go func() {
		di, ref, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, nil)
		if err != nil {
			t.Error(err)
			done <- nil
			return
		}
		t.Cleanup(ref.Release)
		done <- di.(*directiveInstance)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler did not enter")
	}
	remove()
	close(resume)

	// Inspect attachment synchronously, without waiting for a stale value.
	select {
	case di := <-done:
		if di == nil {
			t.Fatal("directive creation failed")
		}
		ctrl.mtx.Lock()
		defer ctrl.mtx.Unlock()
		if len(di.res) != 0 {
			t.Fatal("removed handler attached its late resolver")
		}
	case <-ctx.Done():
		t.Fatal("directive did not return")
	}
}

// TestRemovedDirectiveRejectsPendingResolvers covers the AddHandler path when
// its unlocked handler call outlives the directive it was called for.
func TestRemovedDirectiveRejectsPendingResolvers(t *testing.T) {
	// Create a directive before attaching the paused handler.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctrl := NewController(ctx, nil)
	instance, ref, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ref.Release)
	entered := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan func(), 1)

	// Close the directive while AddHandler waits for HandleDirective to return.
	go func() {
		remove, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
			close(entered)
			select {
			case <-resume:
				return directive.R(directive.NewValueResolver([]string{"removed host"}), nil)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}))
		if err != nil {
			t.Error(err)
		}
		done <- remove
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler did not enter")
	}
	instance.Close()
	close(resume)

	// A closed directive cannot acquire resolvers from the late handler result.
	select {
	case remove := <-done:
		if remove == nil {
			t.Fatal("handler registration failed")
		}
		t.Cleanup(remove)
		ctrl.mtx.Lock()
		defer ctrl.mtx.Unlock()
		if len(instance.(*directiveInstance).res) != 0 {
			t.Fatal("removed directive attached a late resolver")
		}
	case <-ctx.Done():
		t.Fatal("handler registration did not return")
	}
}

// TestIdleCallbackRemovalCancelsStartingResolver requires a reentrant removal
// to cancel the context that startup publishes before idle notification.
func TestIdleCallbackRemovalCancelsStartingResolver(t *testing.T) {
	// Make an empty directive idle before attaching a resolver.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctrl := NewController(ctx, nil)
	instance, ref, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ref.Release)
	defer instance.AddIdleCallback(func(idle bool, _ []error) {
		if !idle {
			ctrl.mtx.Lock()
			ctrl.removeHandlerLocked(ctrl.hnd[0])
			ctrl.mtx.Unlock()
		}
	})()

	// Observe the resolver's own cancellation rather than its parent's deadline.
	exited := make(chan error, 1)
	remove, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
		return directive.R(directive.NewFuncResolver(func(ctx context.Context, _ directive.ResolverHandler) error {
			<-ctx.Done()
			exited <- ctx.Err()
			return ctx.Err()
		}), nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)

	// The callback must leave no running context behind on the removed resolver.
	select {
	case <-exited:
		if ctx.Err() != nil {
			t.Fatal("resolver only stopped at the parent deadline")
		}
	case <-ctx.Done():
		t.Fatal("idle callback removal did not cancel the starting resolver")
	}
}

// TestStateCallbackCapturesConcurrentValueChange requires a mutation made while
// an earlier state callback is blocked to reach that same observer afterward.
func TestStateCallbackCapturesConcurrentValueChange(t *testing.T) {
	// Expose a real resolver handler without letting the resolver exit or idle.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctrl := NewController(ctx, nil)
	handlers := make(chan directive.ResolverHandler, 1)
	remove, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
		return directive.R(directive.NewFuncResolver(func(ctx context.Context, handler directive.ResolverHandler) error {
			handlers <- handler
			<-ctx.Done()
			return ctx.Err()
		}), nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)

	// Retain the directive while the observer and resolver exchange values.
	instance, ref, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ref.Release)

	// Pause the first value's notification with the controller mutex unlocked.
	entered := make(chan struct{})
	resume := make(chan struct{})
	latest := 0
	defer instance.AddStateCallback(func(_ bool, _ []error, vals []directive.AttachedValue) {
		latest = len(vals)
		if len(vals) == 1 {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	})()

	// Acquire the resolver handler after the initial observer snapshot.
	var handler directive.ResolverHandler
	select {
	case handler = <-handlers:
	case <-ctx.Done():
		t.Fatal("resolver did not start")
	}

	// Publish the first value and wait for its callback to release the lock.
	firstDone := make(chan struct{})
	go func() {
		handler.AddValue("first")
		close(firstDone)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first value notification did not enter")
	}

	// Commit a second value while the first callback is still blocked.
	if _, accepted := handler.AddValue("second"); !accepted {
		t.Fatal("second value was rejected")
	}
	close(resume)
	select {
	case <-firstDone:
	case <-ctx.Done():
		t.Fatal("state callback queue did not drain")
	}

	// The dispatcher must deliver the second snapshot without another mutation.
	if latest != 2 {
		t.Fatalf("state observer retained %d values after two publications", latest)
	}
}

// TestDebugLoggerDisabledSkipsDebugVals requires AddDirective and removal to
// skip GetDebugVals and ident formatting when debug logging is disabled.
func TestDebugLoggerDisabledSkipsDebugVals(t *testing.T) {
	// Add and release a debuggable directive under an Info-level logger.
	ctx := t.Context()
	ctrl := NewController(ctx, newBenchLogger())
	debugCalls := 0
	dir := &equivBenchDirective{name: "debug-skip", key: "k", debugCalls: &debugCalls}
	_, ref, err := ctrl.AddDirective(ctx, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref.Release()

	// Neither add nor removal should inspect debug values with Info logging.
	if debugCalls != 0 {
		t.Fatalf("GetDebugVals called %d times with debug logging off", debugCalls)
	}
}

// TestDirectiveBucketsEquivalenceAndSupersede checks that dirByName stays in
// sync with c.dir across deduplication, superseding, reentrant adds, and
// final removal.
func TestDirectiveBucketsEquivalenceAndSupersede(t *testing.T) {
	// Add two distinct names and one colliding name with a distinct key.
	ctx := t.Context()
	ctrl := NewController(ctx, newBenchLogger())
	diA1, refA1, err := ctrl.AddDirective(ctx, &equivBenchDirective{name: "alpha", key: "1", version: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, refA2, err := ctrl.AddDirective(ctx, &equivBenchDirective{name: "alpha", key: "2", version: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, refB1, err := ctrl.AddDirective(ctx, &equivBenchDirective{name: "beta", key: "1", version: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Deduplicate an equivalent directive with the same name and key.
	diA1Dup, refA1Dup, err := ctrl.AddDirective(ctx, &equivBenchDirective{name: "alpha", key: "1", version: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if diA1Dup != diA1 {
		t.Fatal("equivalent directive created a second instance")
	}
	refA1Dup.Release()

	// Supersede alpha/1 while its dispose callback adds alpha/3 in the same bucket.
	var refA3 directive.Reference
	var disposed bool
	diA1.AddDisposeCallback(func() {
		disposed = true
		var addErr error
		_, refA3, addErr = ctrl.AddDirective(ctx, &equivBenchDirective{name: "alpha", key: "3", version: 1}, nil)
		if addErr != nil {
			t.Error(addErr)
		}
	})
	diA1New, refA1New, err := ctrl.AddDirective(ctx, &equivBenchDirective{name: "alpha", key: "1", version: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !disposed || diA1New == diA1 {
		t.Fatal("superseding directive did not dispose and replace the prior instance")
	}
	refA1.Release()

	// Verify both indexes hold alpha/2, alpha/1(v2), alpha/3, and beta/1.
	ctrl.mtx.Lock()
	totalDir := len(ctrl.dir)
	alphaBucket := len(ctrl.dirByName["alpha"])
	betaBucket := len(ctrl.dirByName["beta"])
	ctrl.mtx.Unlock()
	if totalDir != 4 || alphaBucket != 3 || betaBucket != 1 {
		t.Fatalf("unexpected index counts: dir=%d alpha=%d beta=%d", totalDir, alphaBucket, betaBucket)
	}

	// Release all remaining references and verify empty buckets are deleted.
	refA1New.Release()
	refA2.Release()
	refA3.Release()
	refB1.Release()
	ctrl.mtx.Lock()
	defer ctrl.mtx.Unlock()
	if len(ctrl.dir) != 0 || len(ctrl.dirByName) != 0 {
		t.Fatalf("indexes not empty after release: dir=%d dirByName=%d", len(ctrl.dir), len(ctrl.dirByName))
	}
}

// equivBenchDirective is a directive with a configurable name, key, and version
// that tracks calls to GetDebugVals for logger-guard checks.
type equivBenchDirective struct {
	name       string
	key        string
	version    int
	debugCalls *int
}

func (d *equivBenchDirective) Validate() error { return nil }

func (d *equivBenchDirective) GetValueOptions() directive.ValueOptions {
	return directive.ValueOptions{}
}

func (d *equivBenchDirective) GetName() string { return d.name }

func (d *equivBenchDirective) GetDebugVals() directive.DebugValues {
	if d.debugCalls != nil {
		*d.debugCalls++
	}
	return directive.DebugValues{"key": {d.key}}
}

func (d *equivBenchDirective) IsEquivalent(other directive.Directive) bool {
	o, ok := other.(*equivBenchDirective)
	return ok && o.name == d.name && o.key == d.key
}

func (d *equivBenchDirective) Superceeds(other directive.Directive) bool {
	o, ok := other.(*equivBenchDirective)
	return ok && d.version > o.version
}

// noopRefHandler ignores all reference notifications.
type noopRefHandler struct{}

func (noopRefHandler) HandleValueAdded(directive.Instance, directive.AttachedValue)   {}
func (noopRefHandler) HandleValueRemoved(directive.Instance, directive.AttachedValue) {}
func (noopRefHandler) HandleInstanceDisposed(directive.Instance)                      {}

func newBenchLogger() *logrus.Entry {
	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.InfoLevel)
	return logrus.NewEntry(l)
}

// BenchmarkAddDirectiveScaling compares equivalence lookup and add/remove cost
// across 100 and 1,000 active distinct directives with Info-level logging.
func BenchmarkAddDirectiveScaling(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run("n="+strconv.Itoa(n)+"/hit", func(b *testing.B) {
			ctx := b.Context()
			ctrl := NewController(ctx, newBenchLogger())
			refs := make([]directive.Reference, n)
			var lastDir *equivBenchDirective
			for i := range n {
				d := &equivBenchDirective{
					name: "dir-" + strconv.Itoa(i),
					key:  "k",
				}
				_, ref, err := ctrl.AddDirective(ctx, d, nil)
				if err != nil {
					b.Fatal(err)
				}
				refs[i] = ref
				lastDir = d
			}
			defer func() {
				for _, ref := range refs {
					ref.Release()
				}
			}()
			target := &equivBenchDirective{name: lastDir.name, key: lastDir.key}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, ref, err := ctrl.AddDirective(ctx, target, nil)
				if err != nil {
					b.Fatal(err)
				}
				ref.Release()
			}
		})

		b.Run("n="+strconv.Itoa(n)+"/miss", func(b *testing.B) {
			ctx := b.Context()
			ctrl := NewController(ctx, newBenchLogger())
			refs := make([]directive.Reference, n)
			for i := range n {
				d := &equivBenchDirective{
					name: "dir-" + strconv.Itoa(i),
					key:  "k",
				}
				_, ref, err := ctrl.AddDirective(ctx, d, nil)
				if err != nil {
					b.Fatal(err)
				}
				refs[i] = ref
			}
			defer func() {
				for _, ref := range refs {
					ref.Release()
				}
			}()
			target := &equivBenchDirective{name: "probe-dir", key: "k"}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, ref, err := ctrl.AddDirective(ctx, target, nil)
				if err != nil {
					b.Fatal(err)
				}
				ref.Release()
			}
		})
	}
}

// BenchmarkAddValue measures AddValue and RemoveValue overhead with 1 and 4
// live reference handlers.
func BenchmarkAddValue(b *testing.B) {
	for _, numRefs := range []int{1, 4} {
		b.Run("refs="+strconv.Itoa(numRefs), func(b *testing.B) {
			ctx := b.Context()
			ctrl := NewController(ctx, newBenchLogger())
			handlers := make(chan directive.ResolverHandler, 1)
			removeHnd, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
				return directive.R(directive.NewFuncResolver(func(rctx context.Context, h directive.ResolverHandler) error {
					handlers <- h
					<-rctx.Done()
					return rctx.Err()
				}), nil)
			}))
			if err != nil {
				b.Fatal(err)
			}
			defer removeHnd()

			di, firstRef, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, noopRefHandler{})
			if err != nil {
				b.Fatal(err)
			}
			defer firstRef.Release()
			for range numRefs - 1 {
				ref := di.AddReference(ctx, noopRefHandler{}, false)
				defer ref.Release()
			}
			rh := <-handlers
			var val any = "payload"
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				vid, ok := rh.AddValue(val)
				if !ok {
					b.Fatal("value rejected")
				}
				rh.RemoveValue(vid)
			}
		})
	}
}

// TestRemoveHandlerSnapshotSurvivesDirectiveRemoval verifies that retiring a
// handler whose value-removed callback releases a directive neither panics on
// cleared c.dir slots nor skips canceling resolvers on remaining directives.
func TestRemoveHandlerSnapshotSurvivesDirectiveRemoval(t *testing.T) {
	ctx := t.Context()
	ctrl := NewController(ctx, newBenchLogger())

	// Register one handler that emits a value for every directive and tracks cancellations.
	canceled := make(chan struct{}, 2)
	ready := make(chan struct{}, 2)
	removeHnd, err := ctrl.AddHandler(directive.NewFuncHandler(func(context.Context, directive.Instance) ([]directive.Resolver, error) {
		return directive.R(directive.NewFuncResolver(func(rctx context.Context, h directive.ResolverHandler) error {
			h.AddValue("v")
			ready <- struct{}{}
			<-rctx.Done()
			canceled <- struct{}{}
			return nil
		}), nil)
	}))
	if err != nil {
		t.Fatal(err)
	}

	// Add two directives; removing the value on the first releases its reference immediately.
	var ref1 directive.Reference
	ref1Handler := directive.NewTypedCallbackHandler[string](nil, func(directive.TypedAttachedValue[string]) {
		if ref1 != nil {
			ref1.Release()
		}
	}, nil, nil)
	_, ref1, err = ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, ref1Handler)
	if err != nil {
		t.Fatal(err)
	}
	_, ref2, err := ctrl.AddDirective(ctx, &directive_mock.MockDirective{}, noopRefHandler{})
	if err != nil {
		t.Fatal(err)
	}
	defer ref2.Release()

	// Wait until both resolvers have emitted their values before removing the handler.
	<-ready
	<-ready

	// Retire the handler and confirm both resolvers receive cancellation without panicking.
	removeHnd()
	<-canceled
	<-canceled
}
