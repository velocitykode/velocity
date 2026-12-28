// Package registry keeps the drivers each service's driver packages
// register in init, by name.
package registry

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"go.vel.build/velocity/config"
)

// Registry is one service's drivers by name.
type Registry[T any] struct {
	// service names the service in a panic, such as cache.
	service string
	// known is the drivers that come with the framework, each in its own
	// package under the service's, for Find's import hint.
	known []string
	// mu guards drivers.
	mu sync.RWMutex
	// drivers is each driver by its name.
	drivers map[string]T
}

// Service is a service and the names of its drivers.
type Service struct {
	// Name is the service, such as cache.
	Name string
	// Drivers is the names of its drivers, sorted.
	Drivers []string
}

// lists is each Names func by its service, for All.
var lists = struct {
	mu    sync.Mutex
	names map[string]func() []string
}{names: map[string]func() []string{}}

// New returns an empty registry for service and lists it in All. known
// names the drivers that come with the framework.
func New[T any](service string, known ...string) *Registry[T] {
	r := &Registry[T]{service: service, known: known, drivers: map[string]T{}}
	lists.mu.Lock()
	defer lists.mu.Unlock()
	lists.names[service] = r.Names

	return r
}

// Add keeps d under name. It panics when name is empty or another driver has
// it, so a clash shows at startup.
func (r *Registry[T]) Add(name string, d T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if name == "" {
		panic(r.service + ": Register of a driver with no name")
	}

	if _, ok := r.drivers[name]; ok {
		panic(r.service + ": Register called twice for driver " + name)
	}

	r.drivers[name] = d
}

// Get returns the driver under name, and whether there is one.
func (r *Registry[T]) Get(name string) (T, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[name]

	return d, ok
}

// Find returns the driver under name, the config's Driver, or a setting
// error for an empty name and errNoDriver for a name no driver has.
func (r *Registry[T]) Find(name string, errNoDriver error) (T, error) {
	// A config must name its driver.
	var zero T
	if name == "" {
		return zero, config.Invalid(r.service, "Driver", name, "must be set")
	}

	// Find the driver the config names.
	d, ok := r.Get(name)
	switch {
	case !ok && slices.Contains(r.known, name):
		return zero, fmt.Errorf("%w %s: import _ %q", errNoDriver, name, "go.vel.build/velocity/"+r.service+"/"+name)
	case !ok:
		return zero, fmt.Errorf("%w %s: import a driver package for it; %s", errNoDriver, name, r.Imported())
	}

	return d, nil
}

// OpenError returns err, the error of the driver name when it opened: a
// setting error as it is, any other naming the driver, and nil for nil.
func (r *Registry[T]) OpenError(name string, err error) error {
	if _, ok := errors.AsType[*config.SettingError](err); ok || err == nil {
		return err
	}

	return fmt.Errorf("%s: driver %s: %w", r.service, name, err)
}

// Imported names the drivers, for the error of a name none has.
func (r *Registry[T]) Imported() string {
	names := r.Names()
	if len(names) == 0 {
		return "none is imported"
	}

	return "imported: " + strings.Join(names, ", ")
}

// Names returns the names of the drivers, sorted.
func (r *Registry[T]) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return slices.Sorted(maps.Keys(r.drivers))
}

// All returns each service the program links and its drivers, sorted by
// service.
func All() []Service {
	lists.mu.Lock()
	defer lists.mu.Unlock()
	var all []Service
	for _, name := range slices.Sorted(maps.Keys(lists.names)) {
		all = append(all, Service{Name: name, Drivers: lists.names[name]()})
	}

	return all
}
