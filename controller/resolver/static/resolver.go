package static

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/aperturerobotics/controllerbus/config"
	"github.com/aperturerobotics/controllerbus/controller"
	"github.com/aperturerobotics/util/broadcast"
)

// ResolverID is the resolver identifier.
const ResolverID = "static"

// Version is the resolver version.
var Version = controller.MustParseVersion("0.0.1")

// Resolver implements the controller resolver using a list of built-in
// controller implementations.
type Resolver struct {
	// bcast guards factories and broadcasts when factories are added.
	bcast     broadcast.Broadcast
	factories map[string]controller.Factory
}

// NewResolver constructs a new resolver.
func NewResolver(factories ...controller.Factory) *Resolver {
	r := &Resolver{
		factories: make(map[string]controller.Factory),
	}

	for _, f := range factories {
		r.AddFactory(f)
	}

	return r
}

// GetResolverID returns the resolver identifier.
func (r *Resolver) GetResolverID() string {
	return ResolverID
}

// GetResolverVersion returns the resolver version.
func (r *Resolver) GetResolverVersion() controller.Version {
	return Version
}

// AddFactory adds a factory to the resolver.
func (r *Resolver) AddFactory(factory controller.Factory) {
	// Capture factory metadata before acquiring the broadcast lock.
	configID := factory.GetConfigID()
	version := factory.GetVersion()

	// Replace only when the new version exceeds any registered factory.
	locked := r.bcast.Lock()
	if existing, ok := r.factories[configID]; ok && existing.GetVersion().GTE(version) {
		locked.Unlock()
		return
	}
	r.factories[configID] = factory
	locked.Broadcast()
	locked.Unlock()
}

// GetFactories returns the factories associated w/ the resolver.
func (r *Resolver) GetFactories() []controller.Factory {
	// Snapshot the registered factories under the broadcast lock.
	locked := r.bcast.Lock()
	vals := slices.Collect(maps.Values(r.factories))
	locked.Unlock()

	// Sort factories deterministically by config ID.
	slices.SortFunc(vals, func(a, b controller.Factory) int {
		return strings.Compare(a.GetConfigID(), b.GetConfigID())
	})
	return vals
}

// GetConfigCtorByID returns a config constructor matching the ID.
// If none found, return nil, nil.
func (r *Resolver) GetConfigCtorByID(
	ctx context.Context, id string,
) (config.Constructor, error) {
	// Search registered factories for a matching config ID.
	var ctor config.Constructor
	locked := r.bcast.Lock()
	for _, f := range r.factories {
		cid := f.GetConfigID()
		if cid == id {
			ctor = NewConfigCtor(cid, f)
			break
		}
	}
	locked.Unlock()
	return ctor, nil
}

// GetFactoryMatchingConfig returns the factory that matches the config.
// If no factory is found, return nil.
// If an unexpected error occurs, return it.
func (r *Resolver) GetFactoryMatchingConfig(
	ctx context.Context, c config.Config,
) (controller.Factory, error) {
	locked := r.bcast.Lock()
	f := r.factories[c.GetConfigID()]
	locked.Unlock()
	return f, nil
}

// GetFactoryMatchingConfigWatch returns the factory matching the config.
// The wait channel closes when the resolver's factory set changes.
// Returns (nil, waitCh, nil) if no factory currently matches.
func (r *Resolver) GetFactoryMatchingConfigWatch(
	ctx context.Context, c config.Config,
) (controller.Factory, <-chan struct{}, error) {
	// Look up the factory and subscribe only when absent.
	var waitCh <-chan struct{}
	locked := r.bcast.Lock()
	f := r.factories[c.GetConfigID()]
	if f == nil {
		waitCh = locked.WaitCh()
	}
	locked.Unlock()
	return f, waitCh, nil
}

// _ is a type assertion
var _ controller.FactoryResolver = ((*Resolver)(nil))
