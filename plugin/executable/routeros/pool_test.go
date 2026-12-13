package routeros

import (
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	ros "github.com/go-routeros/routeros/v3"
	"github.com/go-routeros/routeros/v3/proto"
	"go.uber.org/zap"
)

// fakeBackend is an in-memory RouterOS route table.
type fakeBackend struct {
	mu        sync.Mutex
	connected bool
	nextID    uint32
	routes    map[uint32]remoteRoute
	adds      int
	sets      int
	removes   int // number of ids removed
	removeCmd int // number of RemoveRoutes calls
	addErr    error
	setErr    error
	removeErr error
	listErr   error
	table     string
	distance  int
}

func newFake() *fakeBackend {
	return &fakeBackend{
		connected: true,
		nextID:    1,
		routes:    map[uint32]remoteRoute{},
		table:     "main",
		distance:  1,
	}
}

func (f *fakeBackend) Connected() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.connected }

func (f *fakeBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected {
		return 0, errNotConnected
	}
	if f.addErr != nil {
		return 0, f.addErr
	}
	f.adds++
	id := f.nextID
	f.nextID++
	f.routes[id] = remoteRoute{id: id, dst: dst, gw: gw, table: f.table, distance: f.distance}
	return id, nil
}

func (f *fakeBackend) SetRoute(id uint32, gw netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected {
		return errNotConnected
	}
	if f.setErr != nil {
		return f.setErr
	}
	r, ok := f.routes[id]
	if !ok {
		return deviceErr("no such item")
	}
	r.gw = gw
	r.distance = f.distance
	f.routes[id] = r
	f.sets++
	return nil
}

func (f *fakeBackend) RemoveRoutes(ids []uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected {
		return errNotConnected
	}
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removeCmd++
	for _, id := range ids {
		delete(f.routes, id)
		f.removes++
	}
	return nil
}

func (f *fakeBackend) ListRoutes() ([]remoteRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected {
		return nil, errNotConnected
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]remoteRoute, 0, len(f.routes))
	for _, r := range f.routes {
		out = append(out, r)
	}
	return out, nil
}

// inject adds a route directly to the "router" (as if created by someone else / a previous run).
func (f *fakeBackend) inject(dst string, gw string) uint32 {
	return f.injectAttrs(dst, gw, f.table, f.distance)
}

func (f *fakeBackend) injectAttrs(dst, gw, table string, distance int) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID
	f.nextID++
	f.routes[id] = remoteRoute{
		id: id, dst: netip.MustParsePrefix(dst), gw: netip.MustParseAddr(gw),
		table: table, distance: distance,
	}
	return id
}

func (f *fakeBackend) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.routes) }

func (f *fakeBackend) find(dst string) (remoteRoute, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := netip.MustParsePrefix(dst)
	for _, r := range f.routes {
		if r.dst == p {
			return r, true
		}
	}
	return remoteRoute{}, false
}

func deviceErr(msg string) error {
	s := proto.NewSentence()
	s.Word = "!trap"
	s.Map["message"] = msg
	return &ros.DeviceError{Sentence: s}
}

func fatalErr(msg string) error {
	s := proto.NewSentence()
	s.Word = "!fatal"
	s.Map["message"] = msg
	return &ros.DeviceError{Sentence: s}
}

var (
	gwA = netip.MustParseAddr("192.168.88.254")
	gwB = netip.MustParseAddr("192.168.88.253")
)

func newTestPool(t *testing.T, be backend, maxDyn int, replace bool) (*pool, uint8, uint8) {
	t.Helper()
	p := newPool(be, zap.NewNop(), poolConfig{maxDyn: maxDyn, replace: replace})
	a, _ := p.gateway(gwA)
	b, _ := p.gateway(gwB)
	return p, a, b
}

// newDelayPool is newTestPool with hw_delay set.
func newDelayPool(t *testing.T, be backend, maxDyn int, replace bool, hwDelay time.Duration) (*pool, uint8, uint8) {
	t.Helper()
	p := newPool(be, zap.NewNop(), poolConfig{maxDyn: maxDyn, replace: replace, hwDelay: hwDelay})
	a, _ := p.gateway(gwA)
	b, _ := p.gateway(gwB)
	return p, a, b
}

func learn(p *pool, gw uint8, ips ...string) {
	addrs := make([]netip.Addr, len(ips))
	for i, s := range ips {
		addrs[i] = netip.MustParseAddr(s)
	}
	acts, rm := p.Learn(addrs, gw)
	p.Apply(acts, rm)
}

func TestLearnAddAndDedup(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()

	learn(p, a, "1.1.1.1", "1.1.1.1", "8.8.8.8")
	if f.adds != 2 || f.count() != 2 {
		t.Fatalf("adds=%d count=%d", f.adds, f.count())
	}
	// second time: fast path, no API
	acts, rm := p.Learn([]netip.Addr{netip.MustParseAddr("1.1.1.1")}, a)
	if len(acts) != 0 || len(rm) != 0 {
		t.Fatalf("expected no actions, got %d/%d", len(acts), len(rm))
	}
	st := p.Stats()
	if st.Dynamic != 2 || st.Synced != 2 {
		t.Fatalf("stats %+v", st)
	}
	r, _ := f.find("1.1.1.1/32")
	if r.gw != gwA {
		t.Fatalf("gw %v", r.gw)
	}
}

func TestInflightDedup(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()

	ip := []netip.Addr{netip.MustParseAddr("1.1.1.1")}
	acts1, _, w1 := learnW(p, ip, a) // inflight now
	if len(acts1) != 1 {
		t.Fatal("expected add")
	}
	if len(w1) != 1 || w1[0] != acts1[0].done {
		t.Fatalf("owner must wait on its own flight: waits=%d", len(w1))
	}
	acts2, _, w2 := learnW(p, ip, a) // same gw while inflight -> nothing
	acts3, _, w3 := learnW(p, ip, b) // different gw while inflight -> ignored even with replace
	if len(acts2) != 0 || len(acts3) != 0 {
		t.Fatalf("expected no actions while inflight: %d %d", len(acts2), len(acts3))
	}
	// ... but both are handed the flight of the query that is writing the IP.
	if len(w2) != 1 || w2[0] != w1[0] || len(w3) != 1 || w3[0] != w1[0] {
		t.Fatalf("later queries did not join the flight: %d %d", len(w2), len(w3))
	}
	if chanClosed(w1[0]) {
		t.Fatal("flight closed before Apply")
	}
	p.Apply(acts1, nil)
	if f.adds != 1 {
		t.Fatalf("adds=%d", f.adds)
	}
	if !chanClosed(w1[0]) || len(p.flights) != 0 {
		t.Fatalf("flight not settled: closed=%v flights=%d", chanClosed(w1[0]), len(p.flights))
	}
	// Settled: nothing to do and nothing to wait for.
	if acts, rm, w := learnW(p, ip, a); len(acts) != 0 || len(rm) != 0 || len(w) != 0 {
		t.Fatalf("synced hit returned acts=%d rm=%d waits=%d", len(acts), len(rm), len(w))
	}
}

// learnW is learn as a wait:true query calls it: it also returns the
// completion channels the answer has to wait for.
func learnW(p *pool, ips []netip.Addr, gi uint8) (acts []action, removeIDs []uint32, waits []chan struct{}) {
	acts, removeIDs = p.learn(ips, gi, &waits)
	return acts, removeIDs, waits
}

func chanClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func mustClose(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: not closed", what)
	}
}

// gateBackend releases AddRoute one call at a time: each call reports its dst
// on entered and then takes one token from gate. RemoveRoutes blocks until
// rmGate is closed when rmGate is set.
type gateBackend struct {
	*fakeBackend
	entered   chan netip.Prefix
	gate      chan struct{}
	rmEntered chan struct{}
	rmGate    chan struct{}
}

func newGate() *gateBackend {
	return &gateBackend{
		fakeBackend: newFake(),
		entered:     make(chan netip.Prefix, 64),
		gate:        make(chan struct{}, 64),
		rmEntered:   make(chan struct{}, 64),
	}
}

func (b *gateBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	b.entered <- dst
	<-b.gate
	return b.fakeBackend.AddRoute(dst, gw)
}

func (b *gateBackend) RemoveRoutes(ids []uint32) error {
	if b.rmGate != nil {
		b.rmEntered <- struct{}{}
		<-b.rmGate
	}
	return b.fakeBackend.RemoveRoutes(ids)
}

// pass lets n AddRoute calls through.
func (b *gateBackend) pass(n int) {
	for i := 0; i < n; i++ {
		b.gate <- struct{}{}
	}
}

// awaitAdd blocks until the next AddRoute call has been entered.
func (b *gateBackend) awaitAdd(t *testing.T, want string) {
	t.Helper()
	select {
	case dst := <-b.entered:
		if dst.String() != want {
			t.Fatalf("AddRoute entered for %s, want %s", dst, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("AddRoute for %s was never called", want)
	}
}

func addrs(ips ...string) []netip.Addr {
	out := make([]netip.Addr, len(ips))
	for i, s := range ips {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

// Every way an action can end must close its flight exactly once and leave
// nothing registered, otherwise a query waiting on it is held until timeout.
func TestFlightSettledOnEveryExit(t *testing.T) {
	const ip = "1.1.1.1"
	disconnect := func(f *fakeBackend) {
		f.mu.Lock()
		f.connected = false
		f.mu.Unlock()
	}
	// replaceSet leaves a synced route via A and returns the set to B.
	replaceSet := func(t *testing.T, p *pool, a, b uint8) ([]action, []chan struct{}) {
		learn(p, a, ip)
		acts, _, waits := learnW(p, addrs(ip), b)
		if len(acts) != 1 || acts[0].kind != actSet {
			t.Fatalf("setup: expected one set, got %+v", acts)
		}
		return acts, waits
	}
	cases := []struct {
		name string
		// held: the router accepted the write, so with hw_delay the flight
		// stays open that much longer. Every other exit settles at once.
		held  bool
		setup func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{})
		check func(t *testing.T, p *pool, f *fakeBackend)
	}{
		{"add ok", true, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, _, waits := learnW(p, addrs(ip), a)
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Synced != 1 {
				t.Fatalf("%+v", st)
			}
		}},
		{"add rejected by trap", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, _, waits := learnW(p, addrs(ip), a)
			f.addErr = deviceErr("failure: nope")
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Dynamic != 0 {
				t.Fatalf("%+v", st)
			}
		}},
		{"add transport error", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, _, waits := learnW(p, addrs(ip), a)
			f.addErr = errors.New("transport")
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Offline != 1 {
				t.Fatalf("%+v", st)
			}
		}},
		{"add after disconnect", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, _, waits := learnW(p, addrs(ip), a)
			disconnect(f)
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Offline != 1 {
				t.Fatalf("%+v", st)
			}
		}},
		{"add orphaned by flush", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, _, waits := learnW(p, addrs(ip), a)
			p.Flush()
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Dynamic != 0 || f.count() != 0 {
				t.Fatalf("%+v router=%d", st, f.count())
			}
		}},
		{"set ok", true, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			return replaceSet(t, p, a, b)
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if r, _ := f.find(ip + "/32"); r.gw != gwB || p.Stats().Synced != 1 {
				t.Fatalf("route=%+v stats=%+v", r, p.Stats())
			}
		}},
		{"set rejected, rolled back", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, waits := replaceSet(t, p, a, b)
			f.setErr = deviceErr("failure: nope")
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if r, _ := f.find(ip + "/32"); r.gw != gwA || p.Stats().Synced != 1 {
				t.Fatalf("route=%+v stats=%+v", r, p.Stats())
			}
		}},
		{"set transport error", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, waits := replaceSet(t, p, a, b)
			f.setErr = errors.New("transport")
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Offline != 1 {
				t.Fatalf("%+v", st)
			}
		}},
		{"set orphaned by flush", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, waits := replaceSet(t, p, a, b)
			p.Flush()
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Dynamic != 0 || f.count() != 0 {
				t.Fatalf("%+v router=%d", st, f.count())
			}
		}},
		{"set on deleted route re-adds", true, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			acts, waits := replaceSet(t, p, a, b)
			r, _ := f.find(ip + "/32")
			f.mu.Lock()
			delete(f.routes, r.id)
			f.mu.Unlock()
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if r, ok := f.find(ip + "/32"); !ok || r.gw != gwB || p.Stats().Synced != 1 || f.adds != 2 {
				t.Fatalf("route=%+v ok=%v stats=%+v adds=%d", r, ok, p.Stats(), f.adds)
			}
		}},
		{"retry set rejected keeps stale id", false, func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) ([]action, []chan struct{}) {
			learn(p, a, ip)
			p.mu.Lock()
			p.dyn[0x01010101].state = stateOffline
			p.mu.Unlock()
			acts, _, waits := learnW(p, addrs(ip), a)
			if len(acts) != 1 || acts[0].kind != actSet {
				t.Fatalf("setup: expected one retry set, got %+v", acts)
			}
			f.setErr = deviceErr("not enough permissions")
			return acts, waits
		}, func(t *testing.T, p *pool, f *fakeBackend) {
			if st := p.Stats(); st.Offline != 1 || f.adds != 1 {
				t.Fatalf("%+v adds=%d", st, f.adds)
			}
		}},
	}
	// Without hw_delay, and with it. A write the router accepted is held for
	// the delay. One that failed has nothing to wait for and must not be held;
	// for those the delay is made long enough to tell.
	for _, withDelay := range []bool{false, true} {
		for _, tc := range cases {
			name, delay := tc.name, time.Duration(0)
			if withDelay {
				name, delay = name+", hw_delay", 30*time.Millisecond
				if !tc.held {
					delay = 5 * time.Second
				}
			}
			t.Run(name, func(t *testing.T) {
				f := newFake()
				p, a, b := newTestPool(t, f, 100, true)
				p.finishStatic()
				acts, waits := tc.setup(t, p, f, a, b)
				p.hwDelay = delay // after the setup, which writes routes of its own
				if len(waits) != 1 || waits[0] != acts[0].done || chanClosed(waits[0]) {
					t.Fatalf("setup: waits=%d", len(waits))
				}
				if len(p.flights) != 1 {
					t.Fatalf("setup: flights=%d", len(p.flights))
				}
				start := time.Now()
				p.Apply(acts, nil)
				took := time.Since(start)
				if withDelay && tc.held && took < delay {
					t.Fatalf("Apply returned after %v, before hw_delay %v was over", took, delay)
				}
				if withDelay && !tc.held && took > 3*time.Second {
					t.Fatalf("Apply took %v: a write that did not succeed was held for hw_delay", took)
				}
				if !chanClosed(waits[0]) {
					t.Fatal("flight left open")
				}
				if len(p.flights) != 0 {
					t.Fatalf("flights=%d after settle", len(p.flights))
				}
				if st := p.Stats(); st.Inflight != 0 {
					t.Fatalf("entry left inflight: %+v", st)
				}
				tc.check(t, p, f)
			})
		}
	}
}

// A set that finds its route deleted re-adds in the same Apply. The flight
// must stay open (and registered) until that add has settled.
func TestFlightStaysOpenAcrossSetReadd(t *testing.T) {
	be := newGate()
	p, a, b := newTestPool(t, be, 100, true)
	p.finishStatic()
	be.pass(1)
	learn(p, a, "1.1.1.1")
	be.awaitAdd(t, "1.1.1.1/32")
	r, _ := be.find("1.1.1.1/32")
	be.mu.Lock()
	delete(be.routes, r.id)
	be.mu.Unlock()

	acts, _, waits := learnW(p, addrs("1.1.1.1"), b)
	applied := make(chan struct{})
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	be.awaitAdd(t, "1.1.1.1/32") // the set failed with not-found; the re-add is now blocked
	if chanClosed(waits[0]) {
		t.Fatal("flight closed before the re-add settled")
	}
	// A query arriving now must still be able to join it.
	if _, _, w := learnW(p, addrs("1.1.1.1"), b); len(w) != 1 || w[0] != waits[0] {
		t.Fatalf("could not join during re-add: waits=%d", len(w))
	}
	be.pass(1)
	mustClose(t, applied, "Apply")
	if !chanClosed(waits[0]) || len(p.flights) != 0 {
		t.Fatalf("closed=%v flights=%d", chanClosed(waits[0]), len(p.flights))
	}
	if got, ok := be.find("1.1.1.1/32"); !ok || got.gw != gwB || p.Stats().Synced != 1 {
		t.Fatalf("route=%+v ok=%v stats=%+v", got, ok, p.Stats())
	}
}

// After Flush orphaned an inflight entry, a new entry for the same IP gets its
// own flight. The late Apply of the old one must not unregister or close it.
func TestLateOrphanKeepsNewFlight(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	ip := addrs("2.2.2.2")
	acts1, _, w1 := learnW(p, ip, a)
	p.Flush()
	acts2, _, w2 := learnW(p, ip, a)
	if len(acts2) != 1 || len(w2) != 1 || w2[0] == w1[0] {
		t.Fatalf("expected a fresh flight: acts=%d waits=%d", len(acts2), len(w2))
	}
	p.Apply(acts1, nil) // late add of the orphan
	if !chanClosed(w1[0]) {
		t.Fatal("orphan flight left open")
	}
	if chanClosed(w2[0]) || p.flights[0x02020202] != w2[0] {
		t.Fatal("late orphan settled the new entry's flight")
	}
	if _, _, w := learnW(p, ip, a); len(w) != 1 || w[0] != w2[0] {
		t.Fatal("new flight no longer joinable")
	}
	p.Apply(acts2, nil)
	if !chanClosed(w2[0]) || len(p.flights) != 0 {
		t.Fatalf("closed=%v flights=%d", chanClosed(w2[0]), len(p.flights))
	}
	if st := p.Stats(); st.Synced != 1 || f.count() != 1 {
		t.Fatalf("stats=%+v router=%d", st, f.count())
	}
}

func TestLearnWaitsCoverOwnAndJoinedIPs(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "3.3.3.3") // already synced: never waited for

	actsO, _, wO := learnW(p, addrs("1.1.1.1"), a) // another query owns 1.1.1.1
	acts, rm, w := learnW(p, addrs("2.2.2.2", "1.1.1.1", "3.3.3.3"), a)
	if len(acts) != 1 || len(rm) != 0 {
		t.Fatalf("acts=%d rm=%d", len(acts), len(rm))
	}
	if len(w) != 2 || w[0] != acts[0].done || w[1] != wO[0] {
		t.Fatalf("waits=%d, want own flight then the joined one", len(w))
	}

	// The same address twice in one answer: one add, the channel twice.
	actsD, _, wD := learnW(p, addrs("4.4.4.4", "4.4.4.4"), a)
	if len(actsD) != 1 || len(wD) != 2 || wD[0] != wD[1] {
		t.Fatalf("duplicate ip: acts=%d waits=%d", len(actsD), len(wD))
	}

	p.Apply(actsO, nil)
	p.Apply(acts, nil)
	p.Apply(actsD, nil)
	for i, ch := range append(append(wO, w...), wD...) {
		if !chanClosed(ch) {
			t.Fatalf("wait %d left open", i)
		}
	}
	if len(p.flights) != 0 || f.adds != 4 {
		t.Fatalf("flights=%d adds=%d", len(p.flights), f.adds)
	}
}

// An inflight entry without a registered flight (Sync's own writes) must not
// hand out a nil channel: receiving from nil blocks forever.
func TestLearnSkipsInflightWithoutFlight(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	p.mu.Lock()
	p.dyn[0x01010101].state = stateInflight
	p.mu.Unlock()
	for _, gw := range []uint8{a, b} {
		acts, _, w := learnW(p, addrs("1.1.1.1"), gw)
		if len(acts) != 0 || len(w) != 0 {
			t.Fatalf("acts=%d waits=%d", len(acts), len(w))
		}
	}
}

// Notification is per IP: each /32 releases its waiters when it settles, not
// when the owner's whole batch returns.
func TestFlightPerIPNotification(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	acts, _, waits := learnW(p, addrs("1.1.1.1", "1.1.1.2"), a)
	if len(acts) != 2 || len(waits) != 2 {
		t.Fatalf("acts=%d waits=%d", len(acts), len(waits))
	}
	applied := make(chan struct{})
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	be.awaitAdd(t, "1.1.1.1/32")
	if chanClosed(waits[0]) || chanClosed(waits[1]) {
		t.Fatal("flight closed before its add returned")
	}
	be.pass(1)
	mustClose(t, waits[0], "first ip")
	be.awaitAdd(t, "1.1.1.2/32") // Apply is now blocked on the second add
	if chanClosed(waits[1]) {
		t.Fatal("second ip released together with the first")
	}
	if !p.FastHit(addrs("1.1.1.1"), a) || p.FastHit(addrs("1.1.1.1", "1.1.1.2"), a) {
		t.Fatal("pool state does not match settled flights")
	}
	// A query for both now only has the second one left to wait for.
	if _, _, w := learnW(p, addrs("1.1.1.1", "1.1.1.2"), a); len(w) != 1 || w[0] != waits[1] {
		t.Fatalf("late joiner waits=%d", len(w))
	}
	be.pass(1)
	mustClose(t, waits[1], "second ip")
	mustClose(t, applied, "Apply")
	if len(p.flights) != 0 {
		t.Fatalf("flights=%d", len(p.flights))
	}
}

// waitRoutes blocks until the fake router holds n routes, i.e. until the add
// that makes it n has been accepted.
func waitRoutes(t *testing.T, f *fakeBackend, n int) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); f.count() != n; {
		if time.Now().After(end) {
			t.Fatalf("router has %d routes, want %d", f.count(), n)
		}
		time.Sleep(200 * time.Microsecond)
	}
}

// Regression test for notes/routeros-wait-hardware-window.md: the router's
// reply to an add is not the moment the switch chip forwards by the new
// route. With hw_delay the flight stays open, and the entry in flight, for
// that long after the reply, so a wait:true answer is not released early and
// a query arriving in between joins instead of taking the fast path.
func TestHWDelayHoldsFlightAfterAdd(t *testing.T) {
	const delay = 150 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	ip := addrs("1.1.1.1")
	acts, _, waits := learnW(p, ip, a)
	applied := make(chan struct{})
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	be.awaitAdd(t, "1.1.1.1/32")
	passed := time.Now() // the add returns after this
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)

	// The route is on the router. Nothing may treat it as usable yet.
	mustBlock(t, waits[0], "flight of a route the router has just confirmed")
	if p.FastHit(ip, a) {
		t.Fatal("FastHit succeeded inside hw_delay")
	}
	if st := p.Stats(); st.Inflight != 1 || st.Synced != 0 {
		t.Fatalf("stats inside hw_delay: %+v", st)
	}
	if acts2, rm, w := learnW(p, ip, a); len(acts2) != 0 || len(rm) != 0 || len(w) != 1 || w[0] != waits[0] {
		t.Fatalf("query inside hw_delay: acts=%d rm=%d waits=%d, want to join the flight", len(acts2), len(rm), len(w))
	}
	if chanClosed(applied) {
		t.Fatal("Apply returned inside hw_delay")
	}

	mustClose(t, waits[0], "flight after hw_delay")
	if held := time.Since(passed); held < delay {
		t.Fatalf("flight closed %v after the add returned, hw_delay is %v", held, delay)
	}
	mustClose(t, applied, "Apply")
	if !p.FastHit(ip, a) || len(p.flights) != 0 {
		t.Fatalf("after hw_delay: fasthit=%v flights=%d", p.FastHit(ip, a), len(p.flights))
	}
	if st := p.Stats(); st.Synced != 1 || st.Inflight != 0 || be.adds != 1 {
		t.Fatalf("stats=%+v adds=%d", st, be.adds)
	}
	// The entry owns the route the router created: without its id the route
	// could never be removed again.
	if r, ok := be.find("1.1.1.1/32"); !ok || len(p.Routes()) != 1 || p.Routes()[0].ID != formatID(r.id) {
		t.Fatalf("pool routes %+v, router route %+v", p.Routes(), r)
	}
	if acts2, rm, w := learnW(p, ip, a); len(acts2) != 0 || len(rm) != 0 || len(w) != 0 {
		t.Fatalf("settled hit returned acts=%d rm=%d waits=%d", len(acts2), len(rm), len(w))
	}
}

// hw_delay runs per IP from that IP's own reply. The first address of a
// batch is released while a later add of the same batch is still in flight.
func TestHWDelayIsPerIP(t *testing.T) {
	const delay = 120 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	acts, _, waits := learnW(p, addrs("1.1.1.1", "1.1.1.2"), a)
	applied := make(chan struct{})
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	be.awaitAdd(t, "1.1.1.1/32")
	be.pass(1)
	be.awaitAdd(t, "1.1.1.2/32") // Apply is now blocked in the second add
	mustBlock(t, waits[0], "first ip inside its hw_delay")
	mustClose(t, waits[0], "first ip after its hw_delay, second add still blocked")
	if !p.FastHit(addrs("1.1.1.1"), a) {
		t.Fatal("first ip not synced after its hw_delay")
	}
	if chanClosed(waits[1]) || chanClosed(applied) {
		t.Fatal("second ip or Apply finished while its add is blocked")
	}
	passed := time.Now()
	be.pass(1)
	mustClose(t, waits[1], "second ip")
	if held := time.Since(passed); held < delay {
		t.Fatalf("second ip released %v after its add returned, hw_delay is %v", held, delay)
	}
	mustClose(t, applied, "Apply")
	if !p.FastHit(addrs("1.1.1.1", "1.1.1.2"), a) || len(p.flights) != 0 {
		t.Fatalf("flights=%d", len(p.flights))
	}
}

// A set that changes the gateway of an existing route is held like an add:
// the chip keeps forwarding by the old next hop for a while as well.
func TestHWDelayHoldsFlightAfterSet(t *testing.T) {
	const delay = 120 * time.Millisecond
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	p.hwDelay = delay
	ip := addrs("1.1.1.1")
	acts, _, waits := learnW(p, ip, b)
	if len(acts) != 1 || acts[0].kind != actSet {
		t.Fatalf("expected one set, got %+v", acts)
	}
	applied := make(chan struct{})
	start := time.Now()
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	for end := time.Now().Add(2 * time.Second); ; {
		if r, _ := f.find("1.1.1.1/32"); r.gw == gwB {
			break
		}
		if time.Now().After(end) {
			t.Fatal("set never reached the router")
		}
		time.Sleep(200 * time.Microsecond)
	}
	mustBlock(t, waits[0], "flight of a set the router has just confirmed")
	if p.FastHit(ip, b) || p.FastHit(ip, a) {
		t.Fatal("FastHit succeeded inside hw_delay")
	}
	mustClose(t, applied, "Apply")
	if took := time.Since(start); took < delay {
		t.Fatalf("Apply returned after %v, hw_delay is %v", took, delay)
	}
	if !chanClosed(waits[0]) || !p.FastHit(ip, b) || len(p.flights) != 0 || f.sets != 1 {
		t.Fatalf("closed=%v fasthit=%v flights=%d sets=%d", chanClosed(waits[0]), p.FastHit(ip, b), len(p.flights), f.sets)
	}
}

// A Flush that runs while a confirmed route is still inside hw_delay (only
// possible for a caller that does not go through the plugin, which waits for
// Apply first) removes the route by the id the entry already carries. When
// the hold expires it must release its waiters and nothing else: not revive
// the dropped entry, not touch a newer one for the same IP.
func TestHWDelayFlushInsideHold(t *testing.T) {
	const delay = 100 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	ip := addrs("2.2.2.2")
	acts1, _, w1 := learnW(p, ip, a)
	applied1 := make(chan struct{})
	go func() {
		p.Apply(acts1, nil)
		close(applied1)
	}()
	be.awaitAdd(t, "2.2.2.2/32")
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)

	// Removed == 0: Flush took the route out by the entry's id. Had the entry
	// not known its id yet, only the sweep after it would have found the route.
	if res := p.Flush(); res.Err != "" || res.Removed != 0 {
		t.Fatalf("flush: %+v", res)
	}
	if be.count() != 0 || p.Stats().Dynamic != 0 {
		t.Fatalf("flush inside hw_delay left router=%d pool=%+v", be.count(), p.Stats())
	}
	acts2, _, w2 := learnW(p, ip, a) // a new entry, its add not issued yet
	if len(acts2) != 1 || len(w2) != 1 || w2[0] == w1[0] {
		t.Fatalf("expected a fresh flight: acts=%d waits=%d", len(acts2), len(w2))
	}

	mustClose(t, w1[0], "flight of the flushed entry")
	mustClose(t, applied1, "first Apply")
	if chanClosed(w2[0]) || p.flights[0x02020202] != w2[0] {
		t.Fatal("the expired hold settled the new entry's flight")
	}
	if st := p.Stats(); st.Dynamic != 1 || st.Inflight != 1 || st.Synced != 0 {
		t.Fatalf("the expired hold changed the new entry: %+v", st)
	}
	if be.count() != 0 {
		t.Fatalf("router has %d routes before the new add", be.count())
	}

	be.pass(1)
	p.Apply(acts2, nil)
	if !chanClosed(w2[0]) || len(p.flights) != 0 || !p.FastHit(ip, a) {
		t.Fatalf("closed=%v flights=%d", chanClosed(w2[0]), len(p.flights))
	}
	if st := p.Stats(); st.Synced != 1 || be.count() != 1 || be.adds != 2 {
		t.Fatalf("stats=%+v router=%d adds=%d", st, be.count(), be.adds)
	}
}

// Close inside hw_delay (again only reachable without the plugin in front)
// removes the held route with the rest, and the hold expiring on a closed
// pool only releases its waiters.
func TestHWDelayCloseInsideHold(t *testing.T) {
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, 100*time.Millisecond)
	p.finishStatic()
	acts, _, waits := learnW(p, addrs("3.3.3.3"), a)
	applied := make(chan struct{})
	go func() {
		p.Apply(acts, nil)
		close(applied)
	}()
	be.awaitAdd(t, "3.3.3.3/32")
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)
	p.Close(true)
	if be.count() != 0 {
		t.Fatalf("Close(clean) inside hw_delay left %d routes", be.count())
	}
	mustClose(t, waits[0], "flight")
	mustClose(t, applied, "Apply")
	if len(p.flights) != 0 {
		t.Fatalf("flights=%d", len(p.flights))
	}
}

func TestStaticCoverage(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, false)
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
		t.Fatal(err)
	}
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
		t.Fatal("dedupe should not error:", err)
	}
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwB); err == nil {
		t.Fatal("expected static conflict error")
	}
	p.finishStatic()
	p.Sync(syncClean) // installs the static route
	if f.adds != 1 {
		t.Fatalf("static add expected, adds=%d", f.adds)
	}
	learn(p, a, "10.1.2.3") // covered, same gw -> nothing
	learn(p, b, "10.1.2.4") // covered, other gw -> warning, nothing
	if f.adds != 1 || p.Stats().Dynamic != 0 {
		t.Fatalf("static coverage not honoured: adds=%d dyn=%d", f.adds, p.Stats().Dynamic)
	}
}

func TestConflictKeepAndReplace(t *testing.T) {
	for _, replace := range []bool{false, true} {
		f := newFake()
		p, a, b := newTestPool(t, f, 100, replace)
		p.finishStatic()
		learn(p, a, "1.1.1.1")
		learn(p, b, "1.1.1.1")
		r, _ := f.find("1.1.1.1/32")
		want := gwA
		wantSets := 0
		if replace {
			want = gwB
			wantSets = 1
		}
		if r.gw != want || f.sets != wantSets || f.adds != 1 {
			t.Fatalf("replace=%v gw=%v sets=%d adds=%d", replace, r.gw, f.sets, f.adds)
		}
	}
}

func TestEviction(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 10, false)
	p.finishStatic()
	for i := 0; i < 10; i++ {
		learn(p, a, netip.AddrFrom4([4]byte{1, 1, 1, byte(i)}).String())
	}
	// touch 1.1.1.0 so it is "recently used"
	learn(p, a, "1.1.1.0")
	learn(p, a, "2.2.2.2") // forces eviction
	st := p.Stats()
	if st.Dynamic > 10 {
		t.Fatalf("pool exceeded max: %d", st.Dynamic)
	}
	if f.removes == 0 || f.count() != st.Dynamic {
		t.Fatalf("removes=%d router=%d pool=%d", f.removes, f.count(), st.Dynamic)
	}
	if _, ok := f.find("1.1.1.0/32"); !ok {
		t.Fatal("recently referenced entry was evicted")
	}
	if _, ok := f.find("2.2.2.2/32"); !ok {
		t.Fatal("new entry missing")
	}
}

func TestOfflineThenSync(t *testing.T) {
	f := newFake()
	f.connected = false
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1", "2.2.2.2")
	st := p.Stats()
	if st.Offline != 2 || f.adds != 0 {
		t.Fatalf("expected 2 offline entries, got %+v adds=%d", st, f.adds)
	}
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	res := p.Sync(syncClean)
	if res.Added != 2 || f.count() != 2 || p.Stats().Synced != 2 {
		t.Fatalf("sync did not add offline entries: %+v count=%d", res, f.count())
	}
}

func TestAddRejectedByDevice(t *testing.T) {
	f := newFake()
	f.addErr = deviceErr("invalid gateway")
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	if p.Stats().Dynamic != 0 {
		t.Fatal("rejected entry should be forgotten")
	}
	f.addErr = errors.New("transport")
	learn(p, a, "1.1.1.1")
	if p.Stats().Offline != 1 {
		t.Fatal("transport failure should leave entry offline for sync")
	}
}

func TestSyncAdoptAndClean(t *testing.T) {
	for _, mode := range []syncMode{syncAdopt, syncClean} {
		f := newFake()
		p, a, _ := newTestPool(t, f, 100, false)
		_ = p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA)
		_ = p.addStatic(netip.MustParsePrefix("172.16.0.0/12"), gwA)
		p.finishStatic()

		idStatic := f.inject("10.0.0.0/8", "192.168.88.254")     // matches -> adopt
		idWrongGw := f.inject("172.16.0.0/12", "192.168.88.253") // static, wrong gw -> set
		idDyn := f.inject("1.1.1.1/32", "192.168.88.254")        // leftover dynamic
		idCIDR := f.inject("9.9.9.0/24", "192.168.88.254")       // not ours -> remove

		res := p.Sync(mode)
		if res.Set != 1 || res.Removed == 0 {
			t.Fatalf("mode=%d res=%+v", mode, res)
		}
		if r := f.routes[idWrongGw]; r.gw != gwA {
			t.Fatalf("static gw not fixed: %v", r.gw)
		}
		if _, ok := f.routes[idCIDR]; ok {
			t.Fatal("foreign CIDR not removed")
		}
		if _, ok := f.routes[idStatic]; !ok {
			t.Fatal("static route removed")
		}
		_, dynKept := f.routes[idDyn]
		if mode == syncAdopt {
			if !dynKept || p.Stats().Synced != 1 {
				t.Fatalf("adopt: dyn kept=%v stats=%+v", dynKept, p.Stats())
			}
			// adopted entry is now a fast-path hit
			acts, _ := p.Learn([]netip.Addr{netip.MustParseAddr("1.1.1.1")}, a)
			if len(acts) != 0 {
				t.Fatal("adopted entry should not be re-added")
			}
		} else if dynKept || p.Stats().Dynamic != 0 {
			t.Fatalf("clean: dyn kept=%v stats=%+v", dynKept, p.Stats())
		}
	}
}

func TestSyncAddsMissingStatic(t *testing.T) {
	f := newFake()
	p, _, _ := newTestPool(t, f, 100, false)
	_ = p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA)
	p.finishStatic()
	res := p.Sync(syncClean)
	if res.Added != 1 || f.count() != 1 {
		t.Fatalf("%+v", res)
	}
	// second sync is a no-op
	res = p.Sync(syncClean)
	if res.Added+res.Set+res.Removed != 0 || res.Adopted != 1 {
		t.Fatalf("second sync not idempotent: %+v", res)
	}
}

func TestFlushAndClose(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	_ = p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA)
	p.finishStatic()
	p.Sync(syncClean)
	learn(p, a, "1.1.1.1", "2.2.2.2")
	if f.count() != 3 {
		t.Fatalf("count=%d", f.count())
	}
	p.Flush()
	if f.count() != 1 || p.Stats().Dynamic != 0 {
		t.Fatalf("flush: count=%d stats=%+v", f.count(), p.Stats())
	}
	learn(p, a, "3.3.3.3")
	p.Close(true)
	if f.count() != 0 {
		t.Fatalf("close(clean) left %d routes", f.count())
	}
	// after close, Learn is a no-op
	acts, _ := p.Learn([]netip.Addr{netip.MustParseAddr("4.4.4.4")}, a)
	if len(acts) != 0 {
		t.Fatal("learn after close")
	}
}

func TestCloseKeep(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	p.Close(false)
	if f.count() != 1 {
		t.Fatal("close(keep) removed routes")
	}
}

func TestRemoveBatching(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 2000, false)
	p.finishStatic()
	for i := 0; i < 1200; i++ {
		learn(p, a, netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1}).String())
	}
	p.Flush()
	// fake counts commands, not chunks; pool hands all ids in one call and the
	// real client chunks by removeBatch. Just make sure everything is gone.
	if f.count() != 0 {
		t.Fatalf("left %d", f.count())
	}
}

func TestConcurrentLearn(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 500, true)
	p.finishStatic()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			gw := a
			if g%2 == 1 {
				gw = b
			}
			for i := 0; i < 300; i++ {
				learn(p, gw, netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}).String())
			}
		}(g)
	}
	wg.Wait()
	st := p.Stats()
	if st.Inflight != 0 || st.Dynamic != 300 || f.count() != 300 {
		t.Fatalf("stats=%+v router=%d", st, f.count())
	}
}

// Review #1: an entry left offline by a transport error must be retried by the
// next query while the API is up, without waiting for a reconnect sync.
func TestOfflineRetriedOnNextLearn(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	f.addErr = errors.New("transport")
	learn(p, a, "1.1.1.1")
	if p.Stats().Offline != 1 || f.count() != 0 {
		t.Fatalf("setup: %+v", p.Stats())
	}
	f.addErr = nil
	learn(p, a, "1.1.1.1")
	if st := p.Stats(); st.Synced != 1 || st.Offline != 0 || f.count() != 1 {
		t.Fatalf("offline entry not retried: %+v router=%d", st, f.count())
	}
}

// Review #1b: an entry that is offline but still holds a router id (a set
// failed on transport) must be repaired with set, never re-added.
func TestOfflineWithStaleIDUsesSet(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()
	learn(p, a, "1.1.1.1") // synced via A
	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	// replace while disconnected -> offline with stale id, gw now B
	learn(p, b, "1.1.1.1")
	if st := p.Stats(); st.Offline != 1 {
		t.Fatalf("expected offline: %+v", st)
	}
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	learn(p, b, "1.1.1.1")
	if f.adds != 1 || f.sets != 1 || f.count() != 1 {
		t.Fatalf("expected one set, no duplicate add: adds=%d sets=%d count=%d", f.adds, f.sets, f.count())
	}
	if r, _ := f.find("1.1.1.1/32"); r.gw != gwB {
		t.Fatalf("gw=%v", r.gw)
	}
}

// A retry-set on a route that was deleted behind our back must re-add it in
// the same Apply, so the query that triggered it ends with a route in place.
func TestRetrySetOnDeletedRouteReadds(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	r, _ := f.find("1.1.1.1/32")
	// leave the entry offline with a stale id, then delete the route on the router
	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	p.mu.Lock()
	p.dyn[0x01010101].state = stateOffline
	p.mu.Unlock()
	f.mu.Lock()
	delete(f.routes, r.id)
	f.connected = true
	f.mu.Unlock()

	learn(p, a, "1.1.1.1") // retry -> set fails (no such item) -> immediate add
	if st := p.Stats(); st.Synced != 1 || f.count() != 1 || f.adds != 2 {
		t.Fatalf("stats=%+v count=%d adds=%d", st, f.count(), f.adds)
	}
}

func TestRetrySetOtherTrapKeepsStaleID(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	route, _ := f.find("1.1.1.1/32")

	p.mu.Lock()
	p.dyn[0x01010101].state = stateOffline
	p.mu.Unlock()
	f.setErr = deviceErr("not enough permissions")

	learn(p, a, "1.1.1.1")
	p.mu.RLock()
	e := p.dyn[0x01010101]
	gotID, gotState := e.id, e.state
	p.mu.RUnlock()
	if gotID != route.id || gotState != stateOffline || f.adds != 1 || f.count() != 1 {
		t.Fatalf("id=%d state=%d adds=%d count=%d", gotID, gotState, f.adds, f.count())
	}

	f.setErr = nil
	learn(p, a, "1.1.1.1")
	if st := p.Stats(); st.Synced != 1 || f.adds != 1 || f.count() != 1 {
		t.Fatalf("retry did not recover with set: stats=%+v adds=%d count=%d", st, f.adds, f.count())
	}
}

func TestReplaceSetOnDeletedRouteReadds(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	r, _ := f.find("1.1.1.1/32")
	f.mu.Lock()
	delete(f.routes, r.id) // external deletion while the pool still says synced
	f.mu.Unlock()

	learn(p, b, "1.1.1.1") // replace-set sees no-such-item and must re-add B
	got, ok := f.find("1.1.1.1/32")
	if st := p.Stats(); !ok || st.Synced != 1 || f.count() != 1 || f.adds != 2 || got.gw != gwB {
		t.Fatalf("route=%+v ok=%v stats=%+v count=%d adds=%d", got, ok, st, f.count(), f.adds)
	}
	acts, rm := p.Learn([]netip.Addr{netip.MustParseAddr("1.1.1.1")}, b)
	if len(acts) != 0 || len(rm) != 0 {
		t.Fatal("re-added route was not a fast hit")
	}
}

// Review #3: max_routes is a hard cap even when nothing is evictable.
func TestMaxRoutesHardCap(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 3, false)
	p.finishStatic()
	// fill with inflight entries (never applied) so eviction cannot free anything
	for _, ip := range []string{"1.1.1.1", "1.1.1.2", "1.1.1.3"} {
		p.Learn([]netip.Addr{netip.MustParseAddr(ip)}, a)
	}
	acts, _ := p.Learn([]netip.Addr{netip.MustParseAddr("1.1.1.4")}, a)
	if len(acts) != 0 || p.Stats().Dynamic != 3 {
		t.Fatalf("cap exceeded: acts=%d dyn=%d", len(acts), p.Stats().Dynamic)
	}
}

// Review #4: a keep-conflict hit still marks the kept route as recently used.
func TestKeepConflictKeepsRouteWarm(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 4, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1", "1.1.1.2", "1.1.1.3", "1.1.1.4")
	learn(p, b, "1.1.1.1") // conflict on .1 via other gateway -> must set ref
	learn(p, a, "2.2.2.2") // forces eviction of one cold entry
	if _, ok := f.find("1.1.1.1/32"); !ok {
		t.Fatal("kept route was evicted although it was just referenced")
	}
}

// Flush removes inflight pool entries; a late successful add is reclaimed.
func TestFlushReclaimsInflight(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	acts, _ := p.Learn([]netip.Addr{netip.MustParseAddr("2.2.2.2")}, a) // inflight, not applied yet
	p.Flush()
	p.Apply(acts, nil) // the late add completes
	if st := p.Stats(); st.Dynamic != 0 {
		t.Fatalf("flush retained inflight entry: %+v", st)
	}
	if f.count() != 0 {
		t.Fatalf("router has %d routes after late add, want 0", f.count())
	}
}

// #10: residual /32 covered by a static CIDR is removed, not adopted.
func TestAdoptSkipsStaticCovered(t *testing.T) {
	f := newFake()
	p, _, _ := newTestPool(t, f, 100, false)
	_ = p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA)
	p.finishStatic()
	f.inject("10.0.0.0/8", "192.168.88.254")
	f.inject("10.1.1.1/32", "192.168.88.253") // conflicts with static
	f.inject("1.1.1.1/32", "192.168.88.254")  // genuine leftover
	res := p.Sync(syncAdopt)
	if res.Removed != 1 || p.Stats().Dynamic != 1 || f.count() != 2 {
		t.Fatalf("res=%+v stats=%+v count=%d", res, p.Stats(), f.count())
	}
}

// #11: eviction and close must remove routes of offline entries that still
// hold a router id.
func TestCloseRemovesStaleIDs(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, true)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	learn(p, b, "1.1.1.1") // offline with stale id
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	p.Close(true)
	if f.count() != 0 {
		t.Fatalf("stale-id route left on router: %d", f.count())
	}
}

func TestStaticLongestPrefixGateway(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, false)
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
		t.Fatal(err)
	}
	if err := p.addStatic(netip.MustParsePrefix("10.1.0.0/16"), gwB); err != nil {
		t.Fatal(err)
	}
	p.finishStatic()

	// The more-specific /16 via B wins; a request via A must not be treated
	// as covered by the less-specific /8.
	acts, rm := p.Learn([]netip.Addr{netip.MustParseAddr("10.1.2.3")}, a)
	if len(acts) != 0 || len(rm) != 0 || p.Stats().Dynamic != 0 {
		t.Fatalf("conflicting static coverage created dynamic work: acts=%d rm=%d stats=%+v", len(acts), len(rm), p.Stats())
	}
	if gw, ok := p.staticGateway(netip.MustParseAddr("10.1.2.3")); !ok || gw != b {
		t.Fatalf("longest prefix gateway=%d ok=%v, want %d", gw, ok, b)
	}
}

func TestSyncReconcilesTableAndDistance(t *testing.T) {
	f := newFake()
	f.table, f.distance = "vpn", 5
	p := newPool(f, zap.NewNop(), poolConfig{
		maxDyn: 100, routingTable: "vpn", distance: 5,
	})
	a, _ := p.gateway(gwA)
	p.finishStatic()

	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	p.Learn([]netip.Addr{netip.MustParseAddr("1.1.1.1")}, a) // offline pool truth
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	wrongTable := f.injectAttrs("1.1.1.1/32", gwA.String(), "main", 5)

	res := p.Sync(syncClean)
	if res.Added != 1 || res.Removed != 1 {
		t.Fatalf("wrong-table reconcile: %+v", res)
	}
	if _, ok := f.routes[wrongTable]; ok {
		t.Fatal("wrong-table route was retained")
	}
	r, ok := f.find("1.1.1.1/32")
	if !ok || r.table != "vpn" || r.distance != 5 {
		t.Fatalf("reconciled route=%+v ok=%v", r, ok)
	}

	// A distance-only drift is repaired in place.
	f.mu.Lock()
	for id, route := range f.routes {
		route.distance = 1
		f.routes[id] = route
	}
	f.mu.Unlock()
	res = p.Sync(syncClean)
	if res.Set != 1 || f.sets == 0 {
		t.Fatalf("distance drift not repaired: %+v sets=%d", res, f.sets)
	}
}

func TestSyncAdoptRepairsDistance(t *testing.T) {
	f := newFake()
	f.distance = 5
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 100, distance: 5})
	p.finishStatic()
	f.injectAttrs("1.1.1.1/32", gwA.String(), "main", 1)

	res := p.Sync(syncAdopt)
	if res.Set != 1 || p.Stats().Synced != 1 {
		t.Fatalf("adopt did not repair distance: res=%+v stats=%+v", res, p.Stats())
	}
	r, _ := f.find("1.1.1.1/32")
	if r.distance != 5 {
		t.Fatalf("distance=%d, want 5", r.distance)
	}
}

type deleteBeforeSetBackend struct {
	*fakeBackend
}

func (b *deleteBeforeSetBackend) SetRoute(id uint32, _ netip.Addr) error {
	b.mu.Lock()
	delete(b.routes, id)
	b.mu.Unlock()
	return deviceErr("no such item")
}

func TestSyncStaticSetNotFoundReadds(t *testing.T) {
	be := &deleteBeforeSetBackend{fakeBackend: newFake()}
	p, _, _ := newTestPool(t, be, 100, false)
	prefix := netip.MustParsePrefix("10.0.0.0/8")
	if err := p.addStatic(prefix, gwA); err != nil {
		t.Fatal(err)
	}
	p.finishStatic()
	be.inject(prefix.String(), gwB.String())

	res := p.Sync(syncClean)
	route, ok := be.find(prefix.String())
	if res.Err != "" || res.Added != 1 || !ok || route.gw != gwA || be.count() != 1 {
		t.Fatalf("res=%+v route=%+v ok=%v count=%d", res, route, ok, be.count())
	}
	p.mu.RLock()
	synced := p.static[0].synced
	id := p.static[0].id
	p.mu.RUnlock()
	if !synced || id != route.id {
		t.Fatalf("static state synced=%v id=%d route=%d", synced, id, route.id)
	}
}

type blockingListBackend struct {
	*fakeBackend
	listed  chan struct{}
	release chan struct{}
}

func (b *blockingListBackend) ListRoutes() ([]remoteRoute, error) {
	routes, err := b.fakeBackend.ListRoutes()
	close(b.listed)
	<-b.release
	return routes, err
}

func TestSyncDoesNotCrossLearnApplyTransaction(t *testing.T) {
	be := &blockingListBackend{
		fakeBackend: newFake(),
		listed:      make(chan struct{}),
		release:     make(chan struct{}),
	}
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()

	synced := make(chan syncResult, 1)
	go func() { synced <- p.Sync(syncClean) }()
	<-be.listed

	applied := make(chan struct{})
	go func() {
		acts, ids, active := p.beginLearn([]netip.Addr{netip.MustParseAddr("1.1.1.1")}, a, nil)
		if active {
			p.Apply(acts, ids)
			p.endLearn()
		}
		close(applied)
	}()
	select {
	case <-applied:
		t.Fatal("Learn+Apply crossed an in-progress reconciliation snapshot")
	case <-time.After(20 * time.Millisecond):
	}

	close(be.release)
	select {
	case res := <-synced:
		if res.Err != "" {
			t.Fatalf("sync failed: %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("sync did not finish")
	}
	select {
	case <-applied:
	case <-time.After(time.Second):
		t.Fatal("Learn+Apply did not resume after sync")
	}
	if be.count() != 1 || be.adds != 1 {
		t.Fatalf("router count=%d adds=%d, want one tracked route", be.count(), be.adds)
	}
}

// tryBeginLearn is what a wait:true query uses: it must come back at once,
// with the pool untouched, both while a reconciliation runs and while one is
// waiting for the transactions in progress to end.
func TestTryBeginLearnDoesNotWaitForSync(t *testing.T) {
	be := &blockingListBackend{
		fakeBackend: newFake(),
		listed:      make(chan struct{}),
		release:     make(chan struct{}),
	}
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.200")
	known, fresh := addrs("1.1.1.200"), addrs("1.1.1.1")
	// refused reports whether tryBeginLearn turned ips down. It must say so
	// at once.
	refused := func(ips []netip.Addr) bool {
		t.Helper()
		res := make(chan bool, 1)
		go func() {
			_, _, _, ok := p.tryBeginLearn(ips, a, nil)
			res <- !ok
		}()
		select {
		case no := <-res:
			return no
		case <-time.After(2 * time.Second):
			t.Fatal("tryBeginLearn blocked")
			return false
		}
	}

	// A transaction in progress: Sync has to wait for it.
	acts, ids, active, ok := p.tryBeginLearn(addrs("1.1.1.2"), a, nil)
	if !ok || !active || len(acts) != 1 {
		t.Fatalf("idle pool: ok=%v active=%v acts=%d", ok, active, len(acts))
	}
	synced := make(chan syncResult, 1)
	go func() { synced <- p.Sync(syncClean) }()
	// Sync is now queued behind the transaction. From the moment it is,
	// nobody else gets in. A synced address never becomes a transaction, so
	// probing with it leaves nothing behind.
	for end := time.Now().Add(2 * time.Second); !refused(known); {
		if time.Now().After(end) {
			t.Fatal("a waiting reconciliation did not keep new transactions out")
		}
		time.Sleep(200 * time.Microsecond)
	}
	if !refused(fresh) {
		t.Fatal("transaction started while a reconciliation was waiting")
	}
	p.Apply(acts, ids)
	p.endLearn()

	// The reconciliation itself, held in its list command.
	<-be.listed
	if !refused(fresh) {
		t.Fatal("transaction started inside a reconciliation")
	}
	if st := p.Stats(); st.Dynamic != 2 || st.Inflight != 0 {
		t.Fatalf("a refused transaction changed the pool: %+v", st)
	}
	close(be.release)
	if res := <-synced; res.Err != "" {
		t.Fatalf("sync: %+v", res)
	}

	acts, ids, active, ok = p.tryBeginLearn(fresh, a, nil)
	if !ok || !active {
		t.Fatalf("after the reconciliation: ok=%v active=%v", ok, active)
	}
	p.Apply(acts, ids)
	p.endLearn()
	if be.count() != 3 || p.Stats().Synced != 3 {
		t.Fatalf("routes=%d stats=%+v", be.count(), p.Stats())
	}
}

// Review finding 5: when a reconciliation finds that the router no longer
// has the route of an entry, the id on the entry names nothing of ours. If
// the add that should bring the route back fails, the entry must not go on
// holding that id: it would be used for a later set or remove, and RouterOS
// may have given it to another route by then.
func TestSyncForgetsIDOfRouteGoneFromRouter(t *testing.T) {
	const ip = 0x01010101
	entry := func(p *pool) (id uint32, state uint8) {
		p.mu.RLock()
		defer p.mu.RUnlock()
		e := p.dyn[ip]
		if e == nil {
			return 0, 0xff
		}
		return e.id, e.state
	}
	transport := errors.New("write: broken pipe")

	t.Run("route deleted, add fails", func(t *testing.T) {
		f := newFake()
		p, a, _ := newTestPool(t, f, 100, false)
		p.finishStatic()
		learn(p, a, "1.1.1.1")
		old, _ := entry(p)
		f.mu.Lock()
		delete(f.routes, old) // deleted behind our back
		f.addErr = transport
		f.mu.Unlock()

		if res := p.Sync(syncClean); res.Err == "" {
			t.Fatalf("setup: the sync did not fail: %+v", res)
		}
		if id, state := entry(p); state != stateOffline || id != 0 {
			t.Fatalf("entry state=%d id=%d (was %d), want offline without an id", state, id, old)
		}
		// The next query adds the route. With the old id it would have sent
		// a set for a route that is not ours.
		f.mu.Lock()
		f.addErr = nil
		f.mu.Unlock()
		learn(p, a, "1.1.1.1")
		if st := p.Stats(); st.Synced != 1 || f.sets != 0 || f.count() != 1 {
			t.Fatalf("stats=%+v sets=%d routes=%d", st, f.sets, f.count())
		}
	})

	t.Run("set finds the route gone, add fails", func(t *testing.T) {
		be := &deleteBeforeSetBackend{fakeBackend: newFake()}
		p, a, _ := newTestPool(t, be, 100, false)
		p.finishStatic()
		learn(p, a, "1.1.1.1")
		old, _ := entry(p)
		be.mu.Lock()
		r := be.routes[old]
		r.gw = gwB // drifted: the sync repairs it with a set
		be.routes[old] = r
		be.addErr = transport
		be.mu.Unlock()

		if res := p.Sync(syncClean); res.Err == "" {
			t.Fatalf("setup: the sync did not fail: %+v", res)
		}
		if id, state := entry(p); state != stateOffline || id != 0 {
			t.Fatalf("entry state=%d id=%d (was %d), want offline without an id", state, id, old)
		}
	})

	// The id also decides what the same sync may remove: an id an entry
	// holds is never removed. A route that moved to another table has to
	// go, whether or not the add into the right table succeeded.
	t.Run("route in another table, add fails", func(t *testing.T) {
		f := newFake()
		p, a, _ := newTestPool(t, f, 100, false)
		p.finishStatic()
		learn(p, a, "1.1.1.1")
		old, _ := entry(p)
		f.mu.Lock()
		r := f.routes[old]
		r.table = "other"
		f.routes[old] = r
		f.addErr = transport
		f.mu.Unlock()

		if res := p.Sync(syncClean); res.Err == "" {
			t.Fatalf("setup: the sync did not fail: %+v", res)
		}
		if id, state := entry(p); state != stateOffline || id != 0 {
			t.Fatalf("entry state=%d id=%d (was %d), want offline without an id", state, id, old)
		}
		if f.count() != 0 {
			t.Fatal("the route in the wrong table was kept because the entry still claimed its id")
		}
	})
}

// Review finding 4, the rule itself.
func TestRoutable(t *testing.T) {
	p := newPool(newFake(), zap.NewNop(), poolConfig{
		exclude: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("10.1.2.3/32")},
	})
	for ip, want := range map[string]string{
		"0.0.0.0":         dropReserved,
		"127.0.0.1":       dropReserved,
		"127.255.255.254": dropReserved,
		"169.254.1.1":     dropReserved,
		"224.0.0.251":     dropReserved,
		"239.255.255.250": dropReserved,
		"255.255.255.255": dropReserved,
		"192.168.88.1":    dropExcluded,
		"192.168.255.255": dropExcluded,
		"10.1.2.3":        dropExcluded,
		// Routable: public addresses, and private ones nobody excluded.
		"1.1.1.1":       "",
		"0.0.0.1":       "",
		"10.1.2.4":      "",
		"172.16.0.1":    "",
		"192.167.1.1":   "",
		"169.253.1.1":   "",
		"223.255.255.1": "",
		"240.0.0.1":     "",
	} {
		ok, why := p.routable(netip.MustParseAddr(ip))
		if ok != (want == "") || why != want {
			t.Errorf("%s: ok=%v why=%q, want %q", ip, ok, why, want)
		}
	}
	// No exclude list: only the reserved addresses are refused.
	p = newPool(newFake(), zap.NewNop(), poolConfig{})
	if ok, _ := p.routable(netip.MustParseAddr("192.168.88.1")); !ok {
		t.Fatal("a private address was refused without an exclude list")
	}
	if ok, _ := p.routable(netip.MustParseAddr("127.0.0.1")); ok {
		t.Fatal("loopback accepted")
	}
}

// A leftover /32 that Exec would no longer write is not taken over at
// startup either: it is removed like any other route that is not wanted.
func TestAdoptSkipsUnroutable(t *testing.T) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{
		maxDyn: 100, exclude: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")},
	})
	p.finishStatic()
	for _, dst := range []string{"0.0.0.0/32", "127.0.0.1/32", "224.0.0.251/32", "192.168.1.5/32"} {
		f.inject(dst, gwA.String())
	}
	f.inject("1.1.1.1/32", gwA.String())
	f.inject("10.0.0.5/32", gwA.String()) // private, not excluded

	res := p.Sync(syncAdopt)
	if res.Err != "" || res.Removed != 4 || p.Stats().Synced != 2 || f.count() != 2 {
		t.Fatalf("res=%+v stats=%+v routes=%d", res, p.Stats(), f.count())
	}
	for _, dst := range []string{"1.1.1.1/32", "10.0.0.5/32"} {
		if _, ok := f.find(dst); !ok {
			t.Fatalf("%s was not adopted", dst)
		}
	}
}

func TestFatalAddStaysOffline(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	f.addErr = fatalErr("session terminated")
	learn(p, a, "1.1.1.1")
	if st := p.Stats(); st.Offline != 1 || st.Dynamic != 1 {
		t.Fatalf("fatal error lost pool truth: %+v", st)
	}
	if isTrap(f.addErr) || !isFatal(f.addErr) {
		t.Fatalf("fatal classification trap=%v fatal=%v", isTrap(f.addErr), isFatal(f.addErr))
	}
}

func BenchmarkLearnSyncedHit(b *testing.B) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	ip := netip.MustParseAddr("1.1.1.1")
	acts, rm := p.Learn([]netip.Addr{ip}, a)
	p.Apply(acts, rm)
	ips := []netip.Addr{ip}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.Learn(ips, a)
	}
}

func BenchmarkFastHit(b *testing.B) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	ip := netip.MustParseAddr("1.1.1.1")
	acts, rm := p.Learn([]netip.Addr{ip}, a)
	p.Apply(acts, rm)
	ips := []netip.Addr{ip}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !p.FastHit(ips, a) {
			b.Fatal("miss")
		}
	}
}

func TestIDHelpers(t *testing.T) {
	for _, s := range []string{"*1", "*1A3F", "*FFFFFFFF"} {
		id, err := parseID(s)
		if err != nil {
			t.Fatal(err)
		}
		back, err := parseID(formatID(id))
		if err != nil || back != id {
			t.Fatalf("roundtrip %s -> %d -> %s", s, id, formatID(id))
		}
	}
	if _, err := parseID(""); err == nil {
		t.Fatal("empty id accepted")
	}
	if p, _ := parseDst("1.2.3.4"); p != netip.MustParsePrefix("1.2.3.4/32") {
		t.Fatal(p)
	}
	if p, _ := parseDst("1.2.3.4/24"); p != netip.MustParsePrefix("1.2.3.0/24") {
		t.Fatal(p)
	}
}
