package engine

import (
	"errors"
	"fmt"
	"sync"
)

// Registry holds the connector factories by name. It is safe for
// concurrent use. (A staged middleware pipeline used to live here; nothing
// in production ever called it, so it was removed in favour of this single
// responsibility.)
type Registry struct {
	mu        sync.RWMutex
	factories map[string]ConnectorFactory
}

// NewRegistry returns an empty registry with initialized maps.
func NewRegistry() *Registry {
	return &Registry{
		factories: make(map[string]ConnectorFactory),
	}
}

// RegisterConnector registers a factory under name. Names are unique and
// registration is safe for concurrent use.
func (r *Registry) RegisterConnector(name string, factory ConnectorFactory) error {
	if name == "" {
		return errors.New("engine: connector name is empty")
	}
	if factory == nil {
		return fmt.Errorf("engine: connector %q has a nil factory", name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.factories == nil {
		r.factories = make(map[string]ConnectorFactory)
	}
	if _, exists := r.factories[name]; exists {
		return fmt.Errorf("engine: connector %q already registered", name)
	}
	r.factories[name] = factory
	return nil
}

// Connector returns the connector registered under name, constructed with a
// zero Config. It is meant for stateless connectors; use NewConnector when
// the factory needs indexer settings.
func (r *Registry) Connector(name string) (Connector, bool) {
	factory, ok := r.Factory(name)
	if !ok {
		return nil, false
	}
	connector, err := factory(Config{})
	if err != nil || connector == nil {
		return nil, false
	}
	return connector, true
}

// NewConnector builds the connector registered under name with cfg.
func (r *Registry) NewConnector(name string, cfg Config) (Connector, error) {
	factory, ok := r.Factory(name)
	if !ok {
		return nil, fmt.Errorf("engine: connector %q not found", name)
	}
	connector, err := factory(cfg)
	if err != nil {
		return nil, fmt.Errorf("engine: build connector %q: %w", name, err)
	}
	if connector == nil {
		return nil, fmt.Errorf("engine: connector %q factory returned nil", name)
	}
	return connector, nil
}

// Factory returns the factory registered under name.
func (r *Registry) Factory(name string) (ConnectorFactory, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	factory, ok := r.factories[name]
	return factory, ok
}
