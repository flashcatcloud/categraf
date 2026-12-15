package config

import (
	"net"
	"net/http"
	"sync"
	"time"
	"weak"

	"flashcat.cloud/categraf/pkg/netx"
)

// retiredPoolGrace is how long requests in progress may still return
// connections to a replaced pool before it is closed again.
const retiredPoolGrace = time.Minute

var familyTransports struct {
	sync.Mutex
	live []weak.Pointer[FamilyTransport]
}

// FamilyTransport is the HTTP transport of a standalone module such as
// agent.writer. It dials with the module policy captured when it was created
// and switches to a new connection pool when a reload changes that policy.
type FamilyTransport struct {
	module string
	base   *http.Transport
	dialer *net.Dialer

	mu     sync.RWMutex
	policy netx.FamilyPolicy
	tr     *http.Transport
}

// NewFamilyTransport returns a transport configured like base, whose
// DialContext is ignored, that dials with dialer under the policy of module.
func NewFamilyTransport(module string, base *http.Transport, dialer *net.Dialer) *FamilyTransport {
	t := &FamilyTransport{module: module, base: base, dialer: dialer, policy: MustModuleFamily(module)}
	t.tr = t.build(t.policy)
	familyTransports.Lock()
	defer familyTransports.Unlock()
	live := familyTransports.live[:0]
	for _, w := range familyTransports.live {
		if w.Value() != nil {
			live = append(live, w)
		}
	}
	familyTransports.live = append(live, weak.Make(t))
	return t
}

func (t *FamilyTransport) build(p netx.FamilyPolicy) *http.Transport {
	tr := t.base.Clone()
	tr.DialContext = p.DialContext(t.dialer)
	return tr
}

func (t *FamilyTransport) current() *http.Transport {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.tr
}

func (t *FamilyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.current().RoundTrip(r)
}

func (t *FamilyTransport) CloseIdleConnections() { t.current().CloseIdleConnections() }

// refresh switches to the active module policy. Idle connections of the old
// pool close now, and those still serving a request once they are returned.
func (t *FamilyTransport) refresh() {
	p := MustModuleFamily(t.module)
	t.mu.Lock()
	if p == t.policy {
		t.mu.Unlock()
		return
	}
	old := t.tr
	t.tr, t.policy = t.build(p), p
	t.mu.Unlock()
	old.CloseIdleConnections()
	time.AfterFunc(retiredPoolGrace, old.CloseIdleConnections)
}

// refreshFamilyTransports makes every live module transport follow the
// active address-family settings.
func refreshFamilyTransports() {
	familyTransports.Lock()
	var live []*FamilyTransport
	for _, w := range familyTransports.live {
		if t := w.Value(); t != nil {
			live = append(live, t)
		}
	}
	familyTransports.Unlock()
	for _, t := range live {
		t.refresh()
	}
}
