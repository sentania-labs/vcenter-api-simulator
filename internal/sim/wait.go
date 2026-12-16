package sim

import (
	"context"
	"net/http"
	"sync"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// waitHub tells the property collector what only the HTTP layer knows during
// a long WaitForUpdates: the request's context, which ends when the client
// goes away, and whether this simulator is closing. vcsim gives collector
// methods a background context and no way to reach the request.
type waitHub struct {
	mu     sync.Mutex
	reqs   map[waitKey][]*waitRequest
	closed chan struct{}
	once   sync.Once
}

// waitKey is a session's cookie (vcsim's session key) and the collector
// that the request names.
type waitKey struct{ session, collector string }

type waitRequest struct{ ctx context.Context }

// waitHubs maps each simulator's /sdk registry to its hub, so a per-session
// collector, which vcsim creates as a zero value, can find it.
var waitHubs sync.Map

func newWaitHub() *waitHub {
	return &waitHub{reqs: map[waitKey][]*waitRequest{}, closed: make(chan struct{})}
}

func hubFor(m *simulator.Registry) *waitHub {
	h, _ := waitHubs.Load(m)
	hub, _ := h.(*waitHub)
	return hub
}

func (h *waitHub) close() { h.once.Do(func() { close(h.closed) }) }

// track records a WaitForUpdates request for the collector to find. The
// returned func forgets it.
func (h *waitHub) track(r *http.Request, body []byte) func() {
	cookie, err := r.Cookie(soap.SessionCookieName)
	if err != nil {
		return func() {}
	}
	var op struct {
		This types.ManagedObjectReference `xml:"_this"`
	}
	if decodeOperation(body, &op) != nil {
		return func() {}
	}
	key := waitKey{cookie.Value, op.This.Value}
	req := &waitRequest{ctx: r.Context()}
	h.mu.Lock()
	h.reqs[key] = append(h.reqs[key], req)
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		list := h.reqs[key]
		for i, x := range list {
			if x == req {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(h.reqs, key)
		} else {
			h.reqs[key] = list
		}
	}
}

// requestDone is the Done channel of the newest tracked request for this
// session and collector, or nil when there is none (an in-process call).
func (h *waitHub) requestDone(session, collector string) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.reqs[waitKey{session, collector}]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1].ctx.Done()
}
