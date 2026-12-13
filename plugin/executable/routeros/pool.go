package routeros

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

const (
	// removeBatch is the most routes one /ip/route/remove command names.
	// RouterOS takes about 23 ms per route and answers when the whole
	// command is done, so a command of 64 keeps it silent for about 1.5 s.
	// Larger commands are no faster per route; they only make the silence,
	// and what is queued behind it, longer.
	removeBatch    = 64
	maxGateways    = 255 // gateway index is a uint8
	evictBatchMax  = 64
	defaultMaxDyn  = 40000
	warnRateLimit  = 10 * time.Second
	asyncQueueSize = 1024
)

// dynamic entry states
const (
	stateInflight uint8 = iota // an add/set for this entry is in flight, or was confirmed less than hwDelay ago
	stateSynced                // exists on the router with id
	stateOffline               // learned while disconnected; sync will add it
)

type dynEntry struct {
	ip    uint32
	id    uint32
	slot  int32 // index in pool.clock
	gw    uint8
	state uint8
	ref   atomic.Bool // CLOCK reference bit
}

type staticEntry struct {
	prefix netip.Prefix
	gw     uint8
	id     uint32
	synced bool
}

// syncMode selects what to do with router routes that are not in the pool.
type syncMode uint8

const (
	syncAdopt syncMode = iota // startup, on_start=adopt: take them over as dynamic
	syncClean                 // startup on_start=clean / reconnect / flush: remove
)

type syncResult struct {
	Time    time.Time `json:"time"`
	Listed  bool      `json:"listed"`
	Router  int       `json:"router"`
	Pool    int       `json:"pool"`
	Adopted int       `json:"adopted"`
	Set     int       `json:"set"`
	Added   int       `json:"added"`
	Removed int       `json:"removed"`
	Err     string    `json:"err,omitempty"`
	cause   error
}

// pool owns every route this plugin created on the router.
//
// Static routes are immutable after construction and need no lock. Dynamic
// routes live in dyn/clock under mu; the hot path (an IP already present) only
// takes the shared read lock and flips one atomic bit.
type pool struct {
	be     backend
	logger *zap.Logger

	// gateway table; index is the uint8 stored in entries
	gwMu  sync.RWMutex
	gws   []netip.Addr
	gwIdx map[netip.Addr]uint8

	// static (immutable after newPool)
	static      []staticEntry
	staticExact map[netip.Prefix]int // prefix -> index in static
	staticBits  []int                // configured prefix lengths, longest first

	// dynamic
	mu       sync.RWMutex
	dyn      map[uint32]*dynEntry
	clock    []*dynEntry
	free     []int32
	hand     int
	maxDyn   int
	replace  bool // conflict=replace
	table    string
	distance int
	closed   bool
	// hwDelay is how long a route stays in flight after the router confirmed
	// its add/set. The switch chip installs a /32 some tens of milliseconds
	// after the API reply and keeps forwarding by the old route until then
	// (see holdFlight). Zero settles a route as soon as the router replies.
	// Immutable after newPool.
	hwDelay time.Duration
	// flights holds one completion channel per IP whose add/set was issued by
	// Learn and has not been settled by Apply yet. Guarded by mu. An entry is
	// registered in the critical section that sets stateInflight and removed
	// (and its channel closed) in the critical section that leaves it, so a
	// query that sees stateInflight under mu always gets a channel that will
	// be closed. FastHit never touches it.
	flights map[uint32]chan struct{}
	// exclude lists the networks no dynamic route is written into, see
	// routable. Immutable after newPool.
	exclude []netip.Prefix
	// opMu keeps a complete Learn+Apply miss transaction from crossing a
	// reconciliation snapshot. FastHit deliberately bypasses it.
	opMu      sync.RWMutex
	syncMu    sync.Mutex // serialises Sync/Flush/Close
	lastSync  atomic.Pointer[syncResult]
	syncFails atomic.Int64

	// rate-limited warnings
	warnOffline  rateLimiter
	warnConflict rateLimiter
	warnEvict    rateLimiter
}

type poolConfig struct {
	maxDyn       int
	replace      bool
	routingTable string
	distance     int
	hwDelay      time.Duration // see pool.hwDelay; zero disables the hold
	exclude      []netip.Prefix
}

func newPool(be backend, logger *zap.Logger, cfg poolConfig) *pool {
	if cfg.maxDyn <= 0 {
		cfg.maxDyn = defaultMaxDyn
	}
	if cfg.routingTable == "" {
		cfg.routingTable = "main"
	}
	if cfg.distance == 0 {
		cfg.distance = 1
	}
	return &pool{
		be:          be,
		logger:      logger,
		gwIdx:       make(map[netip.Addr]uint8),
		staticExact: make(map[netip.Prefix]int),
		dyn:         make(map[uint32]*dynEntry),
		flights:     make(map[uint32]chan struct{}),
		maxDyn:      cfg.maxDyn,
		replace:     cfg.replace,
		table:       cfg.routingTable,
		distance:    cfg.distance,
		hwDelay:     max(cfg.hwDelay, 0),
		exclude:     cfg.exclude,
	}
}

var broadcastIPv4 = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// unroutableIPv4 reports whether a is an address that is never reached
// through a gateway: unspecified, loopback, link-local, multicast or the
// limited broadcast address.
func unroutableIPv4(a netip.Addr) bool {
	return a.IsUnspecified() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a == broadcastIPv4
}

// Why routable turned an address down.
const (
	dropReserved = "reserved address"
	dropExcluded = "in the exclude list"
)

// routable reports whether a dynamic /32 may be written for addr, and why
// not if not. DNS answers are not under our control: a blocking upstream
// answers 0.0.0.0 or 127.0.0.1, a split-horizon name resolves to a LAN host,
// and a hostile name can resolve to anything. Such an address must not become
// a host route through the gateway. Reserved addresses are refused always,
// the networks of the exclude option because the configuration says so.
//
// It is not part of FastHit: an address it refuses never gets a pool entry,
// so an answer that has one always misses there, and the caller filters on
// the miss path.
func (p *pool) routable(addr netip.Addr) (ok bool, why string) {
	if unroutableIPv4(addr) {
		return false, dropReserved
	}
	for _, pf := range p.exclude {
		if pf.Contains(addr) {
			return false, dropExcluded
		}
	}
	return true, ""
}

// gateway returns the index of gw, registering it if new.
func (p *pool) gateway(gw netip.Addr) (uint8, error) {
	p.gwMu.RLock()
	i, ok := p.gwIdx[gw]
	p.gwMu.RUnlock()
	if ok {
		return i, nil
	}
	p.gwMu.Lock()
	defer p.gwMu.Unlock()
	if i, ok := p.gwIdx[gw]; ok {
		return i, nil
	}
	if len(p.gws) >= maxGateways {
		return 0, fmt.Errorf("too many distinct gateways (max %d)", maxGateways)
	}
	i = uint8(len(p.gws))
	p.gws = append(p.gws, gw)
	p.gwIdx[gw] = i
	return i, nil
}

func (p *pool) gwAddr(i uint8) netip.Addr {
	p.gwMu.RLock()
	defer p.gwMu.RUnlock()
	return p.gws[i]
}

// addStatic registers a static prefix. Must be called before the pool is used
// concurrently (i.e. during Init). Same prefix with the same gateway is
// de-duplicated; with a different gateway it is an error.
func (p *pool) addStatic(prefix netip.Prefix, gw netip.Addr) error {
	prefix = prefix.Masked()
	gi, err := p.gateway(gw)
	if err != nil {
		return err
	}
	if idx, ok := p.staticExact[prefix]; ok {
		if p.static[idx].gw != gi {
			return fmt.Errorf("static route conflict for %s: gateway %s vs %s",
				prefix, p.gwAddr(p.static[idx].gw), gw)
		}
		return nil
	}
	p.staticExact[prefix] = len(p.static)
	p.static = append(p.static, staticEntry{prefix: prefix, gw: gi})
	return nil
}

// finishStatic builds the immutable longest-prefix matcher. Call once after
// the last addStatic.
func (p *pool) finishStatic() {
	var present [33]bool
	for _, s := range p.static {
		present[s.prefix.Bits()] = true
	}
	p.staticBits = p.staticBits[:0]
	for bits, ok := range present {
		if ok {
			p.staticBits = append(p.staticBits, bits)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(p.staticBits)))
}

// staticGateway performs IPv4 longest-prefix matching using only the prefix
// lengths that are actually configured. Static state is immutable after Init.
func (p *pool) staticGateway(addr netip.Addr) (uint8, bool) {
	for _, bits := range p.staticBits {
		pf := netip.PrefixFrom(addr, bits).Masked()
		if idx, ok := p.staticExact[pf]; ok {
			return p.static[idx].gw, true
		}
	}
	return 0, false
}

// coveredByStatic reports whether a static route covers addr, in which case
// it gets no dynamic route. It warns when the static route goes through
// another gateway than the requested gi. Longest-prefix matching is required
// when static groups overlap across gateways.
//
// Static state is immutable, so this takes no lock and can be asked before a
// miss transaction is started. An address it covers never has a pool entry:
// learn does not create one and Sync does not adopt one.
func (p *pool) coveredByStatic(addr netip.Addr, gi uint8) bool {
	staticGw, ok := p.staticGateway(addr)
	if !ok {
		return false
	}
	if staticGw != gi && p.warnConflict.allow() {
		p.logger.Warn("dynamic route ignored: covered by a static route with another gateway",
			zap.Stringer("ip", addr), zap.Stringer("static_gateway", p.gwAddr(staticGw)),
			zap.Stringer("requested_gateway", p.gwAddr(gi)))
	}
	return true
}

// action is one API operation produced by Learn, executed outside the lock.
type action struct {
	kind   uint8 // actAdd / actSet
	e      *dynEntry
	gw     netip.Addr
	oldGw  uint8 // for actSet rollback
	oldSyn bool
	// done is closed by Apply when this IP's route has settled on the router
	// (installed and hwDelay over, rejected, left offline or orphaned). See
	// pool.flights.
	done chan struct{}
}

const (
	actAdd uint8 = iota
	actSet
)

// FastHit handles the common case where every answer already has a synced
// dynamic route through gi. It deliberately contains only the original hot
// path operations: one shared lock, map lookups and atomic CLOCK ref stores.
func (p *pool) FastHit(ips []netip.Addr, gi uint8) bool {
	p.mu.RLock()
	for _, addr := range ips {
		if !addr.Is4() {
			continue
		}
		ip := binary.BigEndian.Uint32(addr.AsSlice())
		e := p.dyn[ip]
		if e == nil || e.gw != gi || e.state != stateSynced {
			p.mu.RUnlock()
			return false
		}
		e.ref.Store(true)
	}
	p.mu.RUnlock()
	return true
}

// Learn is learn for callers that do not hold the DNS response until the
// routes have settled.
func (p *pool) Learn(ips []netip.Addr, gi uint8) (acts []action, removeIDs []uint32) {
	return p.learn(ips, gi, nil)
}

// learn is the hot path: make sure every ip in ips has a route via gateway gi.
// It returns the pending actions (API calls) the caller must run via Apply.
// removeIDs are routes evicted to stay under max_routes.
//
// If waits is not nil, one channel is appended to it per ip whose route is
// being written right now, by this call's actions or by another query's. Each
// is closed when that /32 has settled on the router, so a caller that wants
// the route in place before it answers waits for all of them. The same
// channel may be appended more than once.
func (p *pool) learn(ips []netip.Addr, gi uint8, waits *[]chan struct{}) (acts []action, removeIDs []uint32) {
	for _, addr := range ips {
		if !addr.Is4() {
			continue
		}
		ip := binary.BigEndian.Uint32(addr.AsSlice())

		// 1. read-only fast path
		p.mu.RLock()
		e := p.dyn[ip]
		if e != nil && e.gw == gi && e.state == stateSynced {
			e.ref.Store(true)
			p.mu.RUnlock()
			continue
		}
		p.mu.RUnlock()

		// 2. static coverage (immutable, no lock).
		if p.coveredByStatic(addr, gi) {
			continue
		}

		// 3. write path
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return acts, removeIDs
		}
		e = p.dyn[ip]
		switch {
		case e == nil:
			if len(p.dyn) >= p.maxDyn {
				removeIDs = p.evictLocked(removeIDs)
			}
			if len(p.dyn) >= p.maxDyn {
				// Hard cap: eviction found nothing removable (everything is
				// in flight or hot). Drop this request; it will be retried by
				// the next query for the same IP.
				if p.warnEvict.allow() {
					p.logger.Warn("max_routes reached and nothing evictable; route dropped", zap.Stringer("ip", addr))
				}
				break
			}
			// New entries start unreferenced: an IP that is learned once and
			// never resolved again is the first eviction candidate.
			e = &dynEntry{ip: ip, gw: gi}
			p.insertLocked(e)
			if p.be.Connected() {
				e.state = stateInflight
				acts = p.startFlightLocked(acts, waits, action{kind: actAdd, e: e, gw: p.gwAddr(gi)})
			} else {
				e.state = stateOffline
				if p.warnOffline.allow() {
					p.logger.Warn("routeros api offline; route queued until reconnect", zap.Stringer("ip", addr))
				}
			}
		case e.gw == gi:
			// Same gateway. Inflight: someone else is writing it; issue nothing
			// and hand out its completion channel. Offline (a previous add/set
			// failed on transport, or learned while disconnected): retry now
			// if the API is back.
			e.ref.Store(true)
			switch {
			case e.state == stateInflight:
				p.joinFlightLocked(waits, ip)
			case e.state == stateOffline && p.be.Connected():
				e.state = stateInflight
				acts = p.startFlightLocked(acts, waits, p.retryAction(e))
			}
		case e.state == stateInflight:
			if p.warnConflict.allow() {
				p.logger.Warn("gateway conflict while add in flight; ignored",
					zap.Stringer("ip", addr), zap.Stringer("existing", p.gwAddr(e.gw)), zap.Stringer("requested", p.gwAddr(gi)))
			}
			// The requested gateway is ignored, but this IP's route is still
			// about to change under the client: wait for it like any other.
			p.joinFlightLocked(waits, ip)
		default: // synced or offline with a different gateway
			if p.warnConflict.allow() {
				p.logger.Warn("gateway conflict",
					zap.Stringer("ip", addr), zap.Stringer("existing", p.gwAddr(e.gw)), zap.Stringer("requested", p.gwAddr(gi)),
					zap.String("policy", map[bool]string{true: "replace", false: "keep"}[p.replace]))
			}
			// The kept route is still the one in use: keep it warm for CLOCK.
			e.ref.Store(true)
			if p.replace {
				old, wasSynced := e.gw, e.state == stateSynced
				e.gw = gi
				if !p.be.Connected() {
					e.state = stateOffline // fixed by the reconnect sync
				} else if wasSynced {
					e.state = stateInflight
					acts = p.startFlightLocked(acts, waits, action{kind: actSet, e: e, gw: p.gwAddr(gi), oldGw: old, oldSyn: true})
				} else {
					e.state = stateInflight
					acts = p.startFlightLocked(acts, waits, p.retryAction(e))
				}
			}
		}
		p.mu.Unlock()
	}
	return acts, removeIDs
}

// startFlightLocked registers the completion channel of a new add/set and
// appends the action, and its channel if the caller collects them. The
// channel is registered even when this caller does not wait, so that every
// entry Learn puts in flight can be joined. Caller holds mu and has just set
// a.e.state = stateInflight.
func (p *pool) startFlightLocked(acts []action, waits *[]chan struct{}, a action) []action {
	a.done = make(chan struct{})
	p.flights[a.e.ip] = a.done
	if waits != nil {
		*waits = append(*waits, a.done)
	}
	return append(acts, a)
}

// joinFlightLocked appends the completion channel of the add/set in flight
// for ip. Caller holds mu. An inflight entry without a registered channel
// belongs to Sync, which Learn cannot overlap in production (opMu); it is
// skipped because receiving from a nil channel would block forever.
func (p *pool) joinFlightLocked(waits *[]chan struct{}, ip uint32) {
	if waits == nil {
		return
	}
	if ch := p.flights[ip]; ch != nil {
		*waits = append(*waits, ch)
	}
}

// settleLocked closes the completion channel of a. It must run in the same
// mu critical section that moves a.e out of stateInflight (or finds it
// orphaned): a query that sees stateInflight under mu must always find the
// channel still registered. Caller holds mu.
func (p *pool) settleLocked(a action) {
	if a.done == nil {
		return
	}
	// After Flush orphaned this entry a newer one for the same IP may have
	// registered its own channel; leave that one alone.
	if p.flights[a.e.ip] == a.done {
		delete(p.flights, a.e.ip)
	}
	// Every close happens here under mu, so this check cannot race. A second
	// close would panic the whole server; ignoring it costs nothing.
	select {
	case <-a.done:
	default:
		close(a.done)
	}
}

// beginLearn starts a miss transaction that remains visible as one unit to
// Sync. The common FastHit path never calls this method. waits is described
// at learn; a caller that only got channels (active == false) holds nothing.
//
// It blocks for as long as a reconciliation (Sync, Flush, Close) holds the
// pool or is waiting for it, so it is not for a goroutine that a DNS client
// is waiting on; that one uses tryBeginLearn.
func (p *pool) beginLearn(ips []netip.Addr, gi uint8, waits *[]chan struct{}) (acts []action, removeIDs []uint32, active bool) {
	p.opMu.RLock()
	return p.learnInTransaction(ips, gi, waits)
}

// tryBeginLearn is beginLearn that never blocks. ok is false, and nothing
// was done, if a reconciliation holds the pool or is waiting for it.
func (p *pool) tryBeginLearn(ips []netip.Addr, gi uint8, waits *[]chan struct{}) (acts []action, removeIDs []uint32, active, ok bool) {
	if !p.opMu.TryRLock() {
		return nil, nil, false, false
	}
	acts, removeIDs, active = p.learnInTransaction(ips, gi, waits)
	return acts, removeIDs, active, true
}

// learnInTransaction runs learn under the read side of opMu, which the
// caller has taken, and gives it back if there is nothing to apply.
func (p *pool) learnInTransaction(ips []netip.Addr, gi uint8, waits *[]chan struct{}) (acts []action, removeIDs []uint32, active bool) {
	acts, removeIDs = p.learn(ips, gi, waits)
	if len(acts) == 0 && len(removeIDs) == 0 {
		p.opMu.RUnlock()
		return acts, removeIDs, false
	}
	return acts, removeIDs, true
}

func (p *pool) endLearn() {
	p.opMu.RUnlock()
}

// retryAction builds the API call that brings an offline entry back in sync:
// an add if the router never gave us an id, otherwise a set on the existing
// route (a stale id means an earlier set failed on transport; re-adding would
// create a duplicate route). Caller holds mu and has set e.state=stateInflight.
func (p *pool) retryAction(e *dynEntry) action {
	if e.id == 0 {
		return action{kind: actAdd, e: e, gw: p.gwAddr(e.gw)}
	}
	return action{kind: actSet, e: e, gw: p.gwAddr(e.gw), oldGw: e.gw}
}

// insertLocked places e into dyn and the CLOCK ring. Caller holds mu.
func (p *pool) insertLocked(e *dynEntry) {
	p.dyn[e.ip] = e
	if n := len(p.free); n > 0 {
		e.slot = p.free[n-1]
		p.free = p.free[:n-1]
		p.clock[e.slot] = e
		return
	}
	e.slot = int32(len(p.clock))
	p.clock = append(p.clock, e)
}

// removeLocked drops e from dyn and frees its ring slot. Caller holds mu.
func (p *pool) removeLocked(e *dynEntry) {
	delete(p.dyn, e.ip)
	if int(e.slot) < len(p.clock) && p.clock[e.slot] == e {
		p.clock[e.slot] = nil
		p.free = append(p.free, e.slot)
	}
}

// evictLocked runs the CLOCK hand to free a small batch of entries. Returns
// removeIDs extended with the router ids of evicted synced entries.
func (p *pool) evictLocked(removeIDs []uint32) []uint32 {
	batch := max(1, min(evictBatchMax, p.maxDyn/100))
	evicted := 0
	n := len(p.clock)
	if n == 0 {
		return removeIDs
	}
	for steps := 0; steps < 2*n && evicted < batch; steps++ {
		e := p.clock[p.hand]
		p.hand = (p.hand + 1) % n
		if e == nil {
			continue
		}
		if e.ref.Load() {
			e.ref.Store(false)
			continue
		}
		if e.state == stateInflight {
			continue
		}
		if e.id != 0 { // synced, or offline with a stale id still on the router
			removeIDs = append(removeIDs, e.id)
		}
		p.removeLocked(e)
		evicted++
	}
	if evicted > 0 && p.warnEvict.allow() {
		p.logger.Warn("max_routes reached; evicting least recently used dynamic routes",
			zap.Int("max_routes", p.maxDyn), zap.Int("evicted", evicted))
	}
	return removeIDs
}

// Apply executes the actions produced by Learn and updates entry state when
// the router replies. Each action's completion channel is closed as soon as
// its own route has settled, not when the whole batch returns. It must be
// called outside the lock.
//
// With hwDelay set, a route the router accepted settles hwDelay after that
// reply (see holdFlight). Apply returns only when the last such hold of its
// own actions has expired, so the caller's transaction (opMu, the plugin's
// opsWG) spans everything that still changes these entries, exactly as it
// does without the delay.
func (p *pool) Apply(acts []action, removeIDs []uint32) {
	var held []chan struct{}
	p.runActions(acts, &held)
	if len(removeIDs) > 0 {
		if err := p.be.RemoveRoutes(removeIDs); err != nil {
			p.logger.Warn("remove evicted routes failed (will be cleaned by next sync)", zap.Int("count", len(removeIDs)), zap.Error(err))
		}
	}
	for _, ch := range held {
		<-ch
	}
}

// landLocked records that the router confirmed the write of a. It reports
// whether the flight must be held open for hwDelay. If not, the entry is
// synced here and the caller settles the flight in the same critical section.
// Caller holds mu and has checked that a.e is still the pool's inflight entry.
func (p *pool) landLocked(a action) (hold bool) {
	if p.hwDelay > 0 && a.done != nil {
		return true
	}
	a.e.state = stateSynced
	return false
}

// holdFlight keeps the flight of a open for hwDelay after the router
// confirmed its route, then marks the entry synced and settles the flight.
//
// On a switch with L3 hardware offloading the API reply only means the route
// is in RouterOS's table. The chip gets the /32 some tens of milliseconds
// later and until then keeps forwarding that destination by the route it
// already has (the default route). A client that received its DNS answer in
// between would connect over the old path and be moved to the new one in the
// middle of the connection. RouterOS has no per-route signal for "now in
// hardware" that could be waited for instead.
//
// Until the timer fires the entry is still stateInflight with its flight
// registered, so everything that holds for a write in progress holds here
// too: FastHit misses, later queries join the flight, eviction and Sync leave
// the entry alone. The one difference is that e.id is already set, as it is
// during a set, so a Flush or Close in this window removes the route.
//
// Every IP has its own timer, started when its own write returned: an IP is
// not held for the rest of the batch it was written in. held collects the
// flights for the caller to wait on: Apply, or Sync for the routes it writes
// itself.
func (p *pool) holdFlight(a action, held *[]chan struct{}) {
	*held = append(*held, a.done)
	time.AfterFunc(p.hwDelay, func() {
		p.mu.Lock()
		// A Flush that did not wait for this Apply may have dropped the
		// entry (and removed its route, by the id). Then there is no state
		// left to update, only waiters to release.
		if a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {
			a.e.state = stateSynced
		}
		p.settleLocked(a)
		p.mu.Unlock()
	})
}

// runActions is the body of Apply: it issues the API calls of acts one after
// the other. Flights that are held open past the router's reply are appended
// to held.
func (p *pool) runActions(acts []action, held *[]chan struct{}) {
	for _, a := range acts {
		switch a.kind {
		case actAdd:
			id, err := p.be.AddRoute(netip.PrefixFrom(ipFromU32(a.e.ip), 32), a.gw)
			orphan, hold := false, false
			p.mu.Lock()
			if a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {
				switch {
				case err == nil:
					a.e.id = id
					hold = p.landLocked(a)
				case errors.Is(err, errNotConnected) || !isTrap(err):
					a.e.state = stateOffline // transport problem: retry via sync
				default:
					p.removeLocked(a.e) // router rejected it; forget and retry on next query
				}
			} else if err == nil {
				// Flush/Close removed this inflight entry while the API command
				// was running. Reclaim the late route immediately.
				orphan = true
			}
			if !hold {
				p.settleLocked(a)
			}
			p.mu.Unlock()
			if hold {
				p.holdFlight(a, held)
			}
			if orphan {
				if rmErr := p.be.RemoveRoutes([]uint32{id}); rmErr != nil {
					p.logger.Warn("remove late orphan route failed", zap.Uint32("id", id), zap.Error(rmErr))
				}
			}
			if err != nil {
				p.logger.Warn("add route failed", zap.Stringer("ip", ipFromU32(a.e.ip)), zap.Stringer("gateway", a.gw), zap.Error(err))
			}
		case actSet:
			err := p.be.SetRoute(a.e.id, a.gw)
			readd, hold := false, false
			p.mu.Lock()
			if a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {
				switch {
				case err == nil:
					hold = p.landLocked(a)
				case isNotFoundTrap(err):
					// The route was deleted behind our back. This also applies
					// to a direct synced->replace set: rolling back to oldSyn
					// would preserve a stale id and make FastHit hide it.
					a.e.id = 0
					readd = true
				case !isTrap(err):
					a.e.state = stateOffline // transport: retried on next query / sync
				case a.oldSyn:
					a.e.gw, a.e.state = a.oldGw, stateSynced // conflict replace rejected; router kept the old gateway
				default:
					// A retry-set trap other than not-found does not prove the
					// route disappeared. Keep its id and retry later; re-adding
					// here could create an untracked duplicate.
					a.e.state = stateOffline
				}
			}
			// Outside the if: an orphaned set settles too. On readd the entry
			// stays inflight and the channel is handed to the add below, which
			// closes it when the route has really settled.
			if !readd && !hold {
				p.settleLocked(a)
			}
			p.mu.Unlock()
			if hold {
				p.holdFlight(a, held)
			}
			if err != nil {
				p.logger.Warn("set gateway failed", zap.Stringer("ip", ipFromU32(a.e.ip)), zap.Stringer("gateway", a.gw), zap.Error(err))
			}
			if readd {
				p.runActions([]action{{kind: actAdd, e: a.e, gw: a.gw, done: a.done}}, held)
			}
		}
	}
}

// Sync reconciles the router with the pool. See the plan: adopt matching
// routes, fix gateways, add missing ones, and either adopt or remove unknown
// ones depending on mode. Returns the summary; logs exactly one line.
func (p *pool) Sync(mode syncMode) syncResult {
	p.syncMu.Lock()
	p.opMu.Lock()
	defer func() {
		p.opMu.Unlock()
		p.syncMu.Unlock()
	}()
	return p.syncLocked(mode)
}

// syncLocked reconciles while the caller holds syncMu.
func (p *pool) syncLocked(mode syncMode) syncResult {
	res := syncResult{Time: time.Now()}
	remote, err := p.be.ListRoutes()
	if err != nil {
		res.Err = err.Error()
		res.cause = err
		p.syncFails.Add(1)
		p.lastSync.Store(&res)
		p.logger.Error("routeros sync: list routes failed", zap.Error(err))
		return res
	}
	res.Listed = true
	res.Router = len(remote)

	type setOp struct {
		id uint32
		gw netip.Addr
		e  *dynEntry
		s  *staticEntry
	}
	var (
		sets      []setOp
		addStatic []*staticEntry
		addDyn    []*dynEntry
		removeIDs []uint32
		adoptDyn  []remoteRoute
	)
	seenStatic := make(map[int]bool)
	seenDyn := make(map[uint32]bool)

	p.mu.Lock()
	res.Pool = len(p.static) + len(p.dyn)
	for _, r := range remote {
		// A route in another table cannot satisfy this pool. Removing it first
		// avoids set conflicts when a desired-table duplicate also exists.
		if r.table != p.table {
			removeIDs = append(removeIDs, r.id)
			continue
		}
		// static?
		if idx, ok := p.staticExact[r.dst]; ok {
			s := &p.static[idx]
			if seenStatic[idx] {
				removeIDs = append(removeIDs, r.id) // duplicate on router
				continue
			}
			seenStatic[idx] = true
			if r.gw != p.gwAddr(s.gw) || r.distance != p.distance {
				s.id, s.synced = r.id, false
				sets = append(sets, setOp{id: r.id, gw: p.gwAddr(s.gw), s: s})
			} else {
				s.id, s.synced = r.id, true
				res.Adopted++
			}
			continue
		}
		// dynamic /32?
		if r.dst.Bits() != 32 || !r.dst.Addr().Is4() {
			removeIDs = append(removeIDs, r.id)
			continue
		}
		ip := binary.BigEndian.Uint32(r.dst.Addr().AsSlice())
		e := p.dyn[ip]
		switch {
		case e == nil:
			// Adopt only when it is a plausible dynamic route: valid IP gateway,
			// not a duplicate, not covered by a static CIDR (static wins), and
			// an address Exec would write a route for today.
			_, coveredByStatic := p.staticGateway(r.dst.Addr())
			routable, _ := p.routable(r.dst.Addr())
			if mode == syncAdopt && r.gw.IsValid() && !seenDyn[ip] && !coveredByStatic && routable {
				adoptDyn = append(adoptDyn, r)
				seenDyn[ip] = true
			} else {
				removeIDs = append(removeIDs, r.id)
			}
		case e.state == stateInflight:
			// its own goroutine will settle it; do not touch
			seenDyn[ip] = true
		case seenDyn[ip]:
			removeIDs = append(removeIDs, r.id) // duplicate on router
		default:
			seenDyn[ip] = true
			e.id, e.state = r.id, stateSynced
			if r.gw != p.gwAddr(e.gw) || r.distance != p.distance {
				e.state = stateInflight
				sets = append(sets, setOp{id: r.id, gw: p.gwAddr(e.gw), e: e})
			} else {
				res.Adopted++
			}
		}
	}
	// pool entries missing on the router
	for i := range p.static {
		if !seenStatic[i] {
			addStatic = append(addStatic, &p.static[i])
		}
	}
	for _, e := range p.dyn {
		if !seenDyn[e.ip] && e.state != stateInflight {
			// The router has no route for this entry, so whatever id it holds
			// names nothing of ours any more: the route was deleted behind
			// our back, or it sits in another table and is removed below.
			// Forget the id now. If the add below fails, an id left here
			// would later be used for a set or a remove, and would keep
			// filterOwnedIDs from removing the wrong-table route.
			e.id = 0
			e.state = stateInflight
			addDyn = append(addDyn, e)
		}
	}
	// adopt unknown /32s as dynamic (startup only)
	for _, r := range adoptDyn {
		gi, err := p.gateway(r.gw)
		if err != nil || len(p.dyn) >= p.maxDyn {
			removeIDs = append(removeIDs, r.id)
			continue
		}
		ip := binary.BigEndian.Uint32(r.dst.Addr().AsSlice())
		e := &dynEntry{ip: ip, id: r.id, gw: gi, state: stateSynced}
		p.insertLocked(e)
		if r.distance != p.distance {
			e.state = stateInflight
			sets = append(sets, setOp{id: r.id, gw: p.gwAddr(gi), e: e})
		} else {
			res.Adopted++
		}
	}
	p.mu.Unlock()

	// --- API calls outside the lock ---
	//
	// A dynamic route this sync writes (an add, or a set that changes where
	// it points) is new to the switch chip like any other, so it is held the
	// same way: the entry stays in flight for hwDelay after the router
	// confirmed it and FastHit misses meanwhile. Nobody can join such an
	// entry, because no miss transaction runs alongside a sync; a query that
	// asks for it waits at the barrier instead. The sync waits for its last
	// holds before it returns, so every entry it leaves behind has settled.
	var held []chan struct{}
	defer func() {
		for _, ch := range held {
			<-ch
		}
	}()
	// confirmedLocked records the router's confirmation for e. Caller holds
	// mu and has checked that e is still the pool's inflight entry.
	confirmedLocked := func(e *dynEntry, id uint32) (hold action, ok bool) {
		e.id = id
		a := action{e: e, done: make(chan struct{})}
		return a, p.landLocked(a)
	}
	var failed bool
	recordFailure := func(err error) {
		failed = true
		if res.cause == nil {
			res.cause = err
		}
	}
	for _, op := range sets {
		err := p.be.SetRoute(op.id, op.gw)
		if isNotFoundTrap(err) {
			if op.e != nil {
				id, addErr := p.be.AddRoute(netip.PrefixFrom(ipFromU32(op.e.ip), 32), op.gw)
				orphan, hold := false, false
				var a action
				p.mu.Lock()
				if p.dyn[op.e.ip] == op.e && op.e.state == stateInflight {
					if addErr == nil {
						a, hold = confirmedLocked(op.e, id)
					} else {
						// The set just proved that the id is gone.
						op.e.id, op.e.state = 0, stateOffline
					}
				} else if addErr == nil {
					orphan = true
				}
				p.mu.Unlock()
				if hold {
					p.holdFlight(a, &held)
				}
				if orphan {
					if rmErr := p.be.RemoveRoutes([]uint32{id}); rmErr != nil {
						recordFailure(rmErr)
					}
				}
				if addErr != nil {
					recordFailure(addErr)
					p.logger.Debug("sync: re-add dynamic failed", zap.Uint32("id", op.id), zap.Error(addErr))
				} else {
					res.Added++
				}
			} else {
				id, addErr := p.be.AddRoute(op.s.prefix, op.gw)
				p.mu.Lock()
				if addErr == nil {
					op.s.id, op.s.synced = id, true
				} else {
					op.s.id, op.s.synced = 0, false
				}
				p.mu.Unlock()
				if addErr != nil {
					recordFailure(addErr)
					p.logger.Debug("sync: re-add static failed", zap.Uint32("id", op.id), zap.Error(addErr))
				} else {
					res.Added++
				}
			}
			continue
		}
		if op.e != nil {
			hold := false
			var a action
			p.mu.Lock()
			if p.dyn[op.e.ip] == op.e && op.e.state == stateInflight {
				if err == nil {
					a, hold = confirmedLocked(op.e, op.id)
				} else {
					op.e.state = stateOffline
				}
			}
			p.mu.Unlock()
			if hold {
				p.holdFlight(a, &held)
			}
		} else {
			p.mu.Lock()
			if err == nil {
				op.s.id, op.s.synced = op.id, true
			} else {
				op.s.synced = false
			}
			p.mu.Unlock()
		}
		if err != nil {
			recordFailure(err)
			p.logger.Debug("sync: set gateway failed", zap.Uint32("id", op.id), zap.Error(err))
		} else {
			res.Set++
		}
	}
	for _, s := range addStatic {
		id, err := p.be.AddRoute(s.prefix, p.gwAddr(s.gw))
		if err != nil {
			recordFailure(err)
			p.logger.Debug("sync: add static failed", zap.Stringer("dst", s.prefix), zap.Error(err))
			continue
		}
		p.mu.Lock()
		s.id, s.synced = id, true
		p.mu.Unlock()
		res.Added++
	}
	for _, e := range addDyn {
		id, err := p.be.AddRoute(netip.PrefixFrom(ipFromU32(e.ip), 32), p.gwAddr(e.gw))
		orphan, hold := false, false
		var a action
		p.mu.Lock()
		if p.dyn[e.ip] == e && e.state == stateInflight {
			switch {
			case err == nil:
				a, hold = confirmedLocked(e, id)
			case isTrap(err):
				p.removeLocked(e)
			default:
				e.state = stateOffline
			}
		} else if err == nil {
			orphan = true
		}
		p.mu.Unlock()
		if hold {
			p.holdFlight(a, &held)
		}
		if orphan {
			if rmErr := p.be.RemoveRoutes([]uint32{id}); rmErr != nil {
				recordFailure(rmErr)
				p.logger.Debug("sync: remove late orphan failed", zap.Uint32("id", id), zap.Error(rmErr))
			}
		}
		if err != nil {
			recordFailure(err)
			p.logger.Debug("sync: add dynamic failed", zap.Stringer("ip", ipFromU32(e.ip)), zap.Error(err))
		} else {
			res.Added++
		}
	}
	if len(removeIDs) > 0 {
		// never remove an id some entry claimed meanwhile
		removeIDs = p.filterOwnedIDs(removeIDs)
		if err := p.be.RemoveRoutes(removeIDs); err != nil {
			recordFailure(err)
			p.logger.Debug("sync: remove failed", zap.Error(err))
		} else {
			res.Removed = len(removeIDs)
		}
	}

	if failed {
		res.Err = "some operations failed"
		p.syncFails.Add(1)
		p.logger.Error("routeros sync finished with errors", syncFields(res)...)
	} else if res.Set+res.Added+res.Removed > 0 {
		p.logger.Warn("routeros sync repaired", syncFields(res)...)
	} else {
		p.logger.Info("routeros sync ok", syncFields(res)...)
	}
	p.lastSync.Store(&res)
	return res
}

func syncFields(r syncResult) []zap.Field {
	return []zap.Field{
		zap.Int("router", r.Router), zap.Int("pool", r.Pool), zap.Int("adopted", r.Adopted),
		zap.Int("set", r.Set), zap.Int("added", r.Added), zap.Int("removed", r.Removed),
	}
}

// filterOwnedIDs drops ids currently held by any pool entry.
func (p *pool) filterOwnedIDs(ids []uint32) []uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	owned := make(map[uint32]bool, len(ids))
	for _, s := range p.static {
		if s.synced {
			owned[s.id] = true
		}
	}
	for _, e := range p.dyn {
		if e.id != 0 {
			owned[e.id] = true
		}
	}
	out := ids[:0]
	for _, id := range ids {
		if !owned[id] {
			out = append(out, id)
		}
	}
	return out
}

// Flush drops every dynamic entry and removes it from the router, then runs a
// clean sync to catch anything left over. A late inflight add sees that its
// entry is no longer owned and removes the returned id in Apply.
func (p *pool) Flush() syncResult {
	p.syncMu.Lock()
	p.opMu.Lock()
	defer func() {
		p.opMu.Unlock()
		p.syncMu.Unlock()
	}()

	p.mu.Lock()
	ids := make([]uint32, 0, len(p.dyn))
	for _, e := range p.dyn {
		if e.id != 0 {
			ids = append(ids, e.id)
		}
		p.removeLocked(e)
	}
	p.mu.Unlock()
	if len(ids) > 0 {
		if err := p.be.RemoveRoutes(ids); err != nil {
			p.logger.Warn("flush: remove failed", zap.Error(err))
		}
	}
	return p.syncLocked(syncClean)
}

// Close marks the pool closed. If clean is true every route the plugin owns is
// removed from the router, with a final list-by-comment sweep.
func (p *pool) Close(clean bool) {
	p.syncMu.Lock()
	p.opMu.Lock()
	defer func() {
		p.opMu.Unlock()
		p.syncMu.Unlock()
	}()

	p.mu.Lock()
	p.closed = true
	ids := make([]uint32, 0, len(p.dyn)+len(p.static))
	for _, s := range p.static {
		if s.synced {
			ids = append(ids, s.id)
		}
	}
	for _, e := range p.dyn {
		if e.id != 0 {
			ids = append(ids, e.id)
		}
	}
	p.mu.Unlock()
	if !clean {
		return
	}
	if !p.be.Connected() {
		p.logger.Warn("routeros offline at shutdown; routes left on router", zap.Int("count", len(ids)))
		return
	}
	if len(ids) > 0 {
		if err := p.be.RemoveRoutes(ids); err != nil {
			p.logger.Warn("shutdown: remove routes failed", zap.Error(err))
		}
	}
	// sweep anything we lost track of (e.g. inflight adds that completed late)
	remote, err := p.be.ListRoutes()
	if err != nil {
		p.logger.Warn("shutdown: final list failed", zap.Error(err))
		return
	}
	if len(remote) > 0 {
		left := make([]uint32, len(remote))
		for i, r := range remote {
			left[i] = r.id
		}
		if err := p.be.RemoveRoutes(left); err != nil {
			p.logger.Warn("shutdown: final sweep failed", zap.Error(err))
		}
	}
	p.logger.Info("routeros routes cleaned up", zap.Int("removed", len(ids)+len(remote)))
}

// --- introspection for the HTTP API ---

type routeView struct {
	Dst     string `json:"dst"`
	Gateway string `json:"gateway"`
	ID      string `json:"id,omitempty"`
	State   string `json:"state"`
	Static  bool   `json:"static,omitempty"`
}

func (p *pool) Routes() []routeView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]routeView, 0, len(p.static)+len(p.dyn))
	for _, s := range p.static {
		v := routeView{Dst: s.prefix.String(), Gateway: p.gwAddr(s.gw).String(), Static: true, State: "offline"}
		if s.synced {
			v.ID, v.State = formatID(s.id), "synced"
		}
		out = append(out, v)
	}
	for _, e := range p.dyn {
		v := routeView{Dst: ipFromU32(e.ip).String(), Gateway: p.gwAddr(e.gw).String()}
		switch e.state {
		case stateSynced:
			v.ID, v.State = formatID(e.id), "synced"
		case stateInflight:
			v.State = "inflight"
		default:
			v.State = "offline"
		}
		out = append(out, v)
	}
	return out
}

type poolStats struct {
	Static       int         `json:"static"`
	Dynamic      int         `json:"dynamic"`
	Synced       int         `json:"dynamic_synced"`
	Inflight     int         `json:"dynamic_inflight"`
	Offline      int         `json:"dynamic_offline"`
	MaxRoutes    int         `json:"max_routes"`
	LastSync     *syncResult `json:"last_sync,omitempty"`
	SyncFailures int64       `json:"sync_failures"`
}

func (p *pool) Stats() poolStats {
	p.mu.RLock()
	st := poolStats{Static: len(p.static), Dynamic: len(p.dyn), MaxRoutes: p.maxDyn}
	for _, e := range p.dyn {
		switch e.state {
		case stateSynced:
			st.Synced++
		case stateInflight:
			st.Inflight++
		default:
			st.Offline++
		}
	}
	p.mu.RUnlock()
	st.LastSync = p.lastSync.Load()
	st.SyncFailures = p.syncFails.Load()
	return st
}

func ipFromU32(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}

// rateLimiter allows one event per warnRateLimit.
type rateLimiter struct{ last atomic.Int64 }

func (r *rateLimiter) allow() bool {
	now := time.Now().UnixNano()
	last := r.last.Load()
	if now-last < int64(warnRateLimit) {
		return false
	}
	return r.last.CompareAndSwap(last, now)
}
