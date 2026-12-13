package generic

import (
	"context"
	"errors"
	"strings"
	"sync"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// maxDiscoveries caps the mappings being looked up at once, all admissions together: each is a
// goroutine that the REST mapper holds until the API server answers or the client times out.
const maxDiscoveries = 8

var errTooManyDiscoveries = errors.New("too many kinds are being discovered at once")

// mapperFlights shares the lookups of a Validator: one per kind at a time, and a few at once.
type mapperFlights struct {
	mu       sync.Mutex
	inflight map[string]*mappingCall
}

type mappingCall struct {
	done    chan struct{}
	mapping *apimeta.RESTMapping
	err     error
}

// boundedMapper is a RESTMapper whose RESTMapping gives up when ctx ends. The dynamic mapper of the
// manager runs discovery against the API server when it misses a kind, and takes no context: a
// lookup() of an unknown kind could hold the admission past the time the API server waits for it.
// The discovery that is left behind ends with the client's own timeout; it is started once per kind
// whatever the number of callers, not at all once ctx has ended, and at most maxDiscoveries at a time.
type boundedMapper struct {
	apimeta.RESTMapper
	ctx     context.Context
	flights *mapperFlights
}

func (m boundedMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	key := gk.String() + "|" + strings.Join(versions, ",")
	m.flights.mu.Lock()
	call, running := m.flights.inflight[key]
	if !running {
		if len(m.flights.inflight) >= maxDiscoveries {
			m.flights.mu.Unlock()
			return nil, errTooManyDiscoveries
		}
		call = &mappingCall{done: make(chan struct{})}
		m.flights.inflight[key] = call
		go func() {
			call.mapping, call.err = m.RESTMapper.RESTMapping(gk, versions...)
			m.flights.mu.Lock()
			delete(m.flights.inflight, key)
			m.flights.mu.Unlock()
			close(call.done)
		}()
	}
	m.flights.mu.Unlock()
	select {
	case <-call.done:
		return call.mapping, call.err
	case <-m.ctx.Done():
		return nil, m.ctx.Err()
	}
}
