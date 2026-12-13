package routeros

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IrineSistiana/mosdns/v5/pkg/query_context"
	"github.com/IrineSistiana/mosdns/v5/pkg/utils"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

func TestLoadPrefixes(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "ips.txt")
	if err := os.WriteFile(f, []byte("# comment\n1.1.1.1\n10.0.0.0/8 # trailing\n\n2001:db8::/32\n192.168.1.5/24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadPrefixes(zap.NewNop(), []string{"8.8.8.8", "::1"}, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"8.8.8.8/32", "1.1.1.1/32", "10.0.0.0/8", "192.168.1.0/24"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i, w := range want {
		if got[i] != netip.MustParsePrefix(w) {
			t.Fatalf("#%d got %v want %v", i, got[i], w)
		}
	}
	if _, err := loadPrefixes(zap.NewNop(), []string{"not-an-ip"}, nil); err == nil {
		t.Fatal("expected error")
	}
	if _, err := loadPrefixes(zap.NewNop(), nil, []string{filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("expected error for missing file")
	}
	tooLong := filepath.Join(dir, "too-long")
	if err := os.WriteFile(tooLong, []byte(strings.Repeat("1", 70<<10)+"\n1.1.1.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPrefixes(zap.NewNop(), nil, []string{tooLong}); err == nil {
		t.Fatal("scanner error was silently ignored")
	}
}

func TestParseGateway(t *testing.T) {
	ok := []string{"192.168.88.1", " 10.0.0.1 "}
	bad := []string{"", "0.0.0.0", "127.0.0.1", "255.255.255.255", "224.0.0.1", "169.254.1.1", "fe80::1", "2001:db8::1", "1.2.3", "eth0"}
	for _, s := range ok {
		if _, err := parseGateway(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range bad {
		if _, err := parseGateway(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestNormalizeAddress(t *testing.T) {
	tests := []struct {
		in   string
		tls  bool
		want string
	}{
		{"192.168.88.1", false, "192.168.88.1:8728"},
		{"router.example", true, "router.example:8729"},
		{"router.example:9000", false, "router.example:9000"},
		{"2001:db8::1", false, "[2001:db8::1]:8728"},
		{"[2001:db8::1]:9000", true, "[2001:db8::1]:9000"},
	}
	for _, tt := range tests {
		got, err := normalizeAddress(tt.in, tt.tls)
		if err != nil || got != tt.want {
			t.Errorf("normalizeAddress(%q): got %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []string{"", "host:bad", "host:70000", "bad host", "bad/name", "bad/name:8728", ":8728"} {
		if got, err := normalizeAddress(bad, false); err == nil {
			t.Errorf("normalizeAddress(%q) accepted as %q", bad, got)
		}
	}
}

// Review #2: the first successful connection applies on_start (adopt), later
// ones clean. startupDiag is skipped here because cl is nil.
func TestParseHWDelay(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"":       defaultHWDelay,
		"0":      0,
		"0s":     0,
		"0ms":    0,
		"50ms":   50 * time.Millisecond,
		"100ms":  100 * time.Millisecond,
		"0.25s":  250 * time.Millisecond,
		"4999ms": 4999 * time.Millisecond,
	} {
		if got, err := parseHWDelay(in); err != nil || got != want {
			t.Errorf("%q -> %v, %v; want %v", in, got, err, want)
		}
	}
	// No unit, negative, not a duration, or so long that mosdns would end
	// the query before the hold is over: rejected, never silently adjusted.
	for _, in := range []string{"100", "-1ms", "-0.1s", "abc", "100 ms", "5s", "5000ms", "1m"} {
		if d, err := parseHWDelay(in); err == nil {
			t.Errorf("%q accepted as %v", in, d)
		}
	}
	if defaultHWDelay <= 0 || defaultHWDelay >= mosdnsQueryTimeout {
		t.Fatalf("default %v", defaultHWDelay)
	}
}

// The YAML scalar a user is most likely to write for "off" is a bare 0, which
// the config loader hands over as a number, not a string.
func TestHWDelayArgDecoding(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want time.Duration
	}{
		{0, 0},
		{"0", 0},
		{"150ms", 150 * time.Millisecond},
		{nil, defaultHWDelay},
	} {
		raw := map[string]any{"address": "192.168.88.1", "username": "u", "gateway": "192.168.88.254"}
		if tc.in != nil {
			raw["hw_delay"] = tc.in
		}
		var a Args
		if err := utils.WeakDecode(raw, &a); err != nil {
			t.Fatalf("%v: %v", tc.in, err)
		}
		if got, err := parseHWDelay(a.HWDelay); err != nil || got != tc.want {
			t.Errorf("hw_delay: %v -> %q -> %v, %v; want %v", tc.in, a.HWDelay, got, err, tc.want)
		}
	}
}

func TestOnConnectedFirstTimeAdopts(t *testing.T) {
	f := newFake()
	p, _, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	f.inject("1.1.1.1/32", "192.168.88.254")
	r := &RouterOS{logger: zap.NewNop(), pool: p, startMode: syncAdopt, paused: true}

	// simulate: first connect happened late (startup dial failed) -> must adopt
	r.onConnected()
	if p.Stats().Dynamic != 1 || f.count() != 1 {
		t.Fatalf("first sync did not adopt: %+v", p.Stats())
	}
	// a later reconnect with an unknown route on the router -> clean
	r.paused = false
	f.inject("2.2.2.2/32", "192.168.88.254")
	r.onConnected()
	if p.Stats().Dynamic != 1 || f.count() != 1 {
		t.Fatalf("reconnect sync did not clean: %+v count=%d", p.Stats(), f.count())
	}
}

func TestOnConnectedRetriesInitialAdoptAfterListFailure(t *testing.T) {
	f := newFake()
	p, _, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := &RouterOS{logger: zap.NewNop(), pool: p, startMode: syncAdopt, paused: true}

	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	r.onConnected()
	if r.firstSynced {
		t.Fatal("failed initial list consumed adopt mode")
	}

	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	f.inject("1.1.1.1/32", gwA.String())
	r.onConnected()
	if !r.firstSynced || p.Stats().Dynamic != 1 || f.count() != 1 {
		t.Fatalf("retry did not adopt: first=%v stats=%+v count=%d", r.firstSynced, p.Stats(), f.count())
	}
}

func TestOnConnectedDoesNotCompleteAfterRepairTrap(t *testing.T) {
	f := newFake()
	f.addErr = deviceErr("not enough permissions")
	p, _, _ := newTestPool(t, f, 100, false)
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
		t.Fatal(err)
	}
	p.finishStatic()
	r := &RouterOS{logger: zap.NewNop(), pool: p, startMode: syncAdopt, paused: true}

	res := r.onConnected()
	if res.Err == "" || !isTrap(res.cause) {
		t.Fatalf("sync result did not retain trap: %+v cause=%v", res, res.cause)
	}
	if r.firstSynced {
		t.Fatal("failed repair was marked as the completed initial sync")
	}
}

// #7: Exec in async mode must not panic when racing with Close.
func TestAsyncExecAfterClose(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()),
		pool: p, defGw: a, wait: false, timeout: time.Second, onExit: "keep",
		queue: make(chan func(), 4), queueSlots: make(chan struct{}, 4),
	}
	r.workerWG.Add(1)
	go r.worker()

	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	mk := func(ip byte) *query_context.Context {
		resp := new(dns.Msg)
		resp.SetReply(q)
		resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: []byte{1, 1, 1, ip}}}
		qc := query_context.NewContext(q)
		qc.SetResponse(resp)
		return qc
	}
	_ = r.Exec(context.Background(), mk(1))

	// Close while another goroutine keeps calling Exec.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 2; i < 60; i++ {
			_ = r.Exec(context.Background(), mk(byte(i)))
		}
	}()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if st := p.Stats(); st.Inflight != 0 {
		t.Fatalf("inflight entries left after close: %+v", st)
	}
}

func TestExecExtractsARecords(t *testing.T) {
	f := newFake()
	p, a, b := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := &RouterOS{logger: zap.NewNop(), pool: p, defGw: a, wait: true, timeout: time.Second}

	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	resp := new(dns.Msg)
	resp.SetReply(q)
	resp.Answer = append(resp.Answer,
		&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: []byte{1, 1, 1, 1}},
		&dns.AAAA{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET}, AAAA: make([]byte, 16)},
		&dns.CNAME{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET}, Target: "x."},
	)
	qc := query_context.NewContext(q)
	qc.SetResponse(resp)

	if err := r.Exec(context.Background(), qc); err != nil {
		t.Fatal(err)
	}
	if f.adds != 1 {
		t.Fatalf("adds=%d", f.adds)
	}
	rt, ok := f.find("1.1.1.1/32")
	if !ok || rt.gw != gwA {
		t.Fatalf("route %+v ok=%v", rt, ok)
	}

	// $tag <gw> form
	ex, err := r.QuickConfigureExec(gwB.String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: []byte{2, 2, 2, 2}}}
	if err := ex.(*gwExec).Exec(context.Background(), qc); err != nil {
		t.Fatal(err)
	}
	rt, _ = f.find("2.2.2.2/32")
	if rt.gw != gwB {
		t.Fatalf("gw %v", rt.gw)
	}
	_ = b

	if _, err := r.QuickConfigureExec("not-an-ip"); err == nil {
		t.Fatal("bad gateway accepted")
	}
	// nil response is a no-op
	if err := r.Exec(context.Background(), query_context.NewContext(q)); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncQueuedWorkDoesNotHoldReconcileBarrier(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), pool: p, defGw: a, wait: false,
		queue: make(chan func(), 1), queueSlots: make(chan struct{}, 1),
	}
	if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
		t.Fatal(err)
	}

	done := make(chan syncResult, 1)
	go func() { done <- p.Sync(syncClean) }()
	select {
	case res := <-done:
		if res.Err != "" {
			t.Fatalf("sync failed: %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("queued async work held the reconciliation barrier before execution")
	}

	(<-r.queue)()
	r.opsWG.Wait()
	if f.count() != 1 {
		t.Fatalf("queued update produced %d routes", f.count())
	}
}

func TestAsyncQueueFullDoesNotMutatePool(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), pool: p, defGw: a, wait: false, timeout: time.Second,
		queue: make(chan func(), 1), queueSlots: make(chan struct{}, 1),
	}
	r.queueSlots <- struct{}{} // reserve the only slot
	if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
		t.Fatal(err)
	}
	if st := p.Stats(); st.Dynamic != 0 || st.Inflight != 0 {
		t.Fatalf("queue-full Exec mutated pool: %+v", st)
	}
}

type blockingBackend struct {
	*fakeBackend
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return b.fakeBackend.AddRoute(dst, gw)
}

type reconnectDuringFlushBackend struct {
	*fakeBackend
	reconnect func()
	listOnce  sync.Once
	added     chan struct{}
	addOnce   sync.Once
}

func (b *reconnectDuringFlushBackend) ListRoutes() ([]remoteRoute, error) {
	first := false
	b.listOnce.Do(func() { first = true })
	if first {
		// Model the connection becoming usable after Flush started, but before
		// its failed list command returned and the pause was released.
		b.mu.Lock()
		b.connected = true
		b.mu.Unlock()
		b.reconnect()
		return nil, errNotConnected
	}
	return b.fakeBackend.ListRoutes()
}

func (b *reconnectDuringFlushBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	id, err := b.fakeBackend.AddRoute(dst, gw)
	if err == nil {
		b.addOnce.Do(func() { close(b.added) })
	}
	return id, err
}

func TestFlushReplaysReconnectReceivedWhilePaused(t *testing.T) {
	be := &reconnectDuringFlushBackend{
		fakeBackend: newFake(),
		added:       make(chan struct{}),
	}
	be.connected = false
	p := newPool(be, zap.NewNop(), poolConfig{maxDyn: 100})
	if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
		t.Fatal(err)
	}
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), pool: p, startMode: syncClean, firstSynced: true,
	}
	be.reconnect = r.scheduleConnected

	res := r.flush()
	if res.Err == "" {
		t.Fatal("setup did not make the Flush reconciliation fail")
	}
	select {
	case <-be.added:
	case <-time.After(time.Second):
		t.Fatal("reconnect received during Flush was not replayed")
	}
	r.opsWG.Wait()
	if _, ok := be.find("10.0.0.0/8"); !ok {
		t.Fatal("replayed reconnect did not restore the static route")
	}
}

func TestCloseWaitsForWaitModeApply(t *testing.T) {
	be := &blockingBackend{fakeBackend: newFake(), started: make(chan struct{}), release: make(chan struct{})}
	p := newPool(be, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()), pool: p,
		defGw: a, wait: true, timeout: 5 * time.Millisecond, onExit: "clean",
	}
	if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
		t.Fatal(err)
	}
	<-be.started

	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned before inflight Apply completed")
	case <-time.After(20 * time.Millisecond):
	}
	close(be.release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after Apply was released")
	}
	if be.count() != 0 {
		t.Fatalf("Close(clean) left %d routes", be.count())
	}
}

func TestFlushWaitsForInflightApply(t *testing.T) {
	be := &blockingBackend{fakeBackend: newFake(), started: make(chan struct{}), release: make(chan struct{})}
	p := newPool(be, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), pool: p, defGw: a, wait: true, timeout: 5 * time.Millisecond,
	}
	if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
		t.Fatal(err)
	}
	<-be.started

	done := make(chan syncResult, 1)
	go func() { done <- r.flush() }()
	select {
	case <-done:
		t.Fatal("Flush returned before inflight Apply completed")
	case <-time.After(20 * time.Millisecond):
	}
	close(be.release)
	select {
	case res := <-done:
		if res.Err != "" {
			t.Fatalf("flush result: %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("Flush did not finish after Apply was released")
	}
	if be.count() != 0 || p.Stats().Dynamic != 0 {
		t.Fatalf("flush left router=%d pool=%+v", be.count(), p.Stats())
	}
}

func queryWithA(ip byte) *query_context.Context {
	return queryWithAs(ip)
}

// queryWithAs builds a query whose response has one A record 1.1.1.<ip> per
// argument, in that order.
func queryWithAs(ips ...byte) *query_context.Context {
	as := make([]netip.Addr, len(ips))
	for i, ip := range ips {
		as[i] = netip.AddrFrom4([4]byte{1, 1, 1, ip})
	}
	return queryWithAddrs(as)
}

func queryWithAddrs(as []netip.Addr) *query_context.Context {
	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	resp := new(dns.Msg)
	resp.SetReply(q)
	for _, a := range as {
		resp.Answer = append(resp.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET},
			A:   a.AsSlice(),
		})
	}
	qc := query_context.NewContext(q)
	qc.SetResponse(resp)
	return qc
}

// contendedAnswer is the answer of worker w in round i of the stress tests:
// 1..4 addresses out of a window that moves with the round, so every worker
// keeps asking for addresses the others are writing at that very moment, in
// varying record order. wrap bounds the address space (0 = unbounded).
func contendedAnswer(w, i, wrap int) []netip.Addr {
	n := 1 + (w+i)%4
	as := make([]netip.Addr, n)
	for k := range as {
		v := i*3 + (w+k*5)%6
		if wrap > 0 {
			v %= wrap
		}
		as[k] = netip.AddrFrom4([4]byte{10, 9, byte(v >> 8), byte(v)})
	}
	if (w+i)%2 == 1 {
		for l, h := 0, n-1; l < h; l, h = l+1, h-1 {
			as[l], as[h] = as[h], as[l]
		}
	}
	return as
}

// execAsync runs one Exec in its own goroutine; the channel is closed when it
// returns, i.e. when the DNS response would be sent.
func execAsync(t *testing.T, ex sequence.Executable, qc *query_context.Context) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := ex.Exec(context.Background(), qc); err != nil {
			t.Errorf("Exec: %v", err)
		}
	}()
	return done
}

func mustBlock(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s returned early", what)
	case <-time.After(20 * time.Millisecond):
	}
}

func newWaitRouterOS(p *pool, gw uint8, timeout time.Duration) *RouterOS {
	return &RouterOS{
		logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()), pool: p,
		defGw: gw, wait: true, timeout: timeout, hwDelay: p.hwDelay, onExit: "keep",
	}
}

// Regression test for the early release described in
// notes/routeros-wait-inflight.md: a query whose IP is being written by an
// earlier query must not be answered before that route is in place.
func TestWaitModeJoinsInflightAdd(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32")
	joiner := execAsync(t, r, queryWithA(1))
	mustBlock(t, joiner, "query joining an inflight add")
	mustBlock(t, owner, "owner")

	be.pass(1)
	mustClose(t, owner, "owner")
	mustClose(t, joiner, "joiner")
	if be.adds != 1 || be.count() != 1 {
		t.Fatalf("adds=%d routes=%d", be.adds, be.count())
	}
	if !p.FastHit(addrs("1.1.1.1"), a) {
		t.Fatal("route not synced after both queries were answered")
	}
}

// A query waits for exactly the IPs in its own answer: one that only needs
// the first IP of someone else's batch is released as soon as that /32 is in.
func TestWaitModePartialOverlapReleasesEarly(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	owner := execAsync(t, r, queryWithAs(1, 2))
	be.awaitAdd(t, "1.1.1.1/32")
	first := execAsync(t, r, queryWithA(1))
	both := execAsync(t, r, queryWithAs(2, 1)) // other record order
	mustBlock(t, first, "query for the first ip")
	mustBlock(t, both, "query for both ips")

	be.pass(1)
	mustClose(t, first, "query for the first ip")
	be.awaitAdd(t, "1.1.1.2/32")
	mustBlock(t, owner, "owner with one ip still in flight")
	mustBlock(t, both, "query for both ips with one still in flight")

	be.pass(1)
	mustClose(t, owner, "owner")
	mustClose(t, both, "query for both ips")
	if be.adds != 2 {
		t.Fatalf("adds=%d", be.adds)
	}
}

// The owner is answered when its own IPs have settled. The batched removal of
// routes evicted to make room concerns other addresses and is not waited for,
// but it is still part of the operation Close waits for.
func TestWaitModeOwnerDoesNotWaitForEvictionRemove(t *testing.T) {
	be := newGate()
	be.rmGate = make(chan struct{})
	p, a, _ := newTestPool(t, be, 1, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	be.pass(2)
	mustClose(t, execAsync(t, r, queryWithA(1)), "first query")
	owner := execAsync(t, r, queryWithA(2)) // evicts 1.1.1.1
	mustClose(t, owner, "owner while the eviction remove is still running")
	select {
	case <-be.rmEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("eviction remove was never issued")
	}

	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	mustBlock(t, closed, "Close with the eviction remove in flight")
	close(be.rmGate)
	mustClose(t, closed, "Close")
	if _, ok := be.find("1.1.1.1/32"); ok || be.count() != 1 {
		t.Fatalf("evicted route still present, routes=%d", be.count())
	}
}

func TestWaitModeJoinTimesOut(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Millisecond)

	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32")
	mustClose(t, owner, "owner after timeout")
	start := time.Now()
	mustClose(t, execAsync(t, r, queryWithA(1)), "joiner after timeout")
	if d := time.Since(start); d < 5*time.Millisecond {
		t.Fatalf("joiner returned after %v, before the timeout", d)
	}
	if be.adds != 0 {
		t.Fatalf("adds=%d while the only add is still blocked", be.adds)
	}
	be.pass(1)
	r.opsWG.Wait()
	if be.adds != 1 || be.count() != 1 || len(p.flights) != 0 {
		t.Fatalf("adds=%d routes=%d flights=%d", be.adds, be.count(), len(p.flights))
	}
}

// Regression test for notes/routeros-wait-hardware-window.md at the level the
// client sees: the response is released hw_delay after the router confirmed
// the route, and a query that arrives inside that window is held with it
// instead of being answered from the pool.
func TestWaitModeHoldsResponseForHWDelay(t *testing.T) {
	const delay = 120 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32")
	passed := time.Now() // the add returns after this
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)
	joiner := execAsync(t, r, queryWithA(1)) // arrives after the router's reply
	mustBlock(t, owner, "owner inside hw_delay")
	mustBlock(t, joiner, "query arriving inside hw_delay")
	mustClose(t, owner, "owner")
	mustClose(t, joiner, "joiner")
	if held := time.Since(passed); held < delay {
		t.Fatalf("responses released %v after the add returned, hw_delay is %v", held, delay)
	}
	if be.adds != 1 || !p.FastHit(addrs("1.1.1.1"), a) {
		t.Fatalf("adds=%d", be.adds)
	}

	// Settled: a known IP is answered from the pool, with no hold.
	start := time.Now()
	mustClose(t, execAsync(t, r, queryWithA(1)), "pool hit")
	if d := time.Since(start); d >= delay {
		t.Fatalf("pool hit was held for %v", d)
	}
	r.opsWG.Wait()
}

// timeout bounds the API command, not the hold that follows it. A route the
// router confirmed inside timeout still gets its whole hw_delay before the
// response is released, even when the two together exceed timeout.
func TestWaitModeTimeoutDoesNotCutHWDelay(t *testing.T) {
	const addTakes, timeout, delay = 150 * time.Millisecond, 200 * time.Millisecond, 100 * time.Millisecond
	be := &slowBackend{fakeBackend: newFake(), delay: addTakes}
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	r := newWaitRouterOS(p, a, timeout)

	start := time.Now()
	if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < addTakes+delay {
		t.Fatalf("response released after %v: add %v plus hw_delay %v not waited out", took, addTakes, delay)
	}
	if !p.FastHit(addrs("1.1.1.1"), a) {
		t.Fatal("response released before the route settled")
	}
	r.opsWG.Wait()
}

// The hold stays bounded when the router never answers: timeout plus
// hw_delay, then the response goes out.
func TestWaitModeHWDelayStillTimesOut(t *testing.T) {
	const timeout, delay = 30 * time.Millisecond, 40 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	r := newWaitRouterOS(p, a, timeout)

	start := time.Now()
	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32") // and never let through while the query waits
	mustClose(t, owner, "owner after timeout")
	if took := time.Since(start); took < timeout+delay {
		t.Fatalf("owner returned after %v, before timeout %v plus hw_delay %v", took, timeout, delay)
	}
	be.pass(1)
	r.opsWG.Wait()
	if be.adds != 1 || !p.FastHit(addrs("1.1.1.1"), a) || len(p.flights) != 0 {
		t.Fatalf("adds=%d flights=%d", be.adds, len(p.flights))
	}
}

// Flush and Close wait for Apply, and Apply lasts until its routes have
// settled. So neither runs with a route still inside hw_delay, and the
// queries held by it are released as usual.
func TestFlushAndCloseWaitForHWDelay(t *testing.T) {
	const delay = 120 * time.Millisecond
	be := newGate()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32")
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)
	flushed := make(chan struct{})
	go func() {
		r.flush()
		close(flushed)
	}()
	mustBlock(t, flushed, "flush inside hw_delay")
	mustClose(t, owner, "owner")
	mustClose(t, flushed, "flush")
	if be.count() != 0 || p.Stats().Dynamic != 0 || len(p.flights) != 0 {
		t.Fatalf("after flush: routes=%d pool=%+v flights=%d", be.count(), p.Stats(), len(p.flights))
	}

	owner = execAsync(t, r, queryWithA(2))
	be.awaitAdd(t, "1.1.1.2/32")
	be.pass(1)
	waitRoutes(t, be.fakeBackend, 1)
	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	mustBlock(t, closed, "Close inside hw_delay")
	mustClose(t, owner, "owner")
	mustClose(t, closed, "Close")
	if st := p.Stats(); st.Inflight != 0 || st.Synced != 1 || len(p.flights) != 0 {
		t.Fatalf("after close: pool=%+v flights=%d", st, len(p.flights))
	}
}

// wait:false holds no response, so hw_delay must not hold its worker either.
// The pool is built with the delay Init derives for wait:false from the
// default hw_delay.
func TestAsyncModeWorkerIsNotHeld(t *testing.T) {
	if d := effectiveHWDelay(defaultHWDelay, true); d != defaultHWDelay {
		t.Fatalf("wait:true got hw_delay %v", d)
	}
	f := newFake()
	p, a, _ := newDelayPool(t, f, 1000, false, effectiveHWDelay(defaultHWDelay, false))
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()),
		pool: p, defGw: a, wait: false, timeout: 5 * time.Second, onExit: "keep",
		queue: make(chan func(), 256), queueSlots: make(chan struct{}, 256),
	}
	r.workerWG.Add(1)
	go r.worker()
	start := time.Now()
	for i := 1; i <= 200; i++ {
		if err := r.Exec(context.Background(), queryWithA(byte(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// 200 routes held one after the other for the default hw_delay would
	// take 20 seconds.
	if took := time.Since(start); took > 5*time.Second || f.adds != 200 {
		t.Fatalf("200 async routes took %v, adds=%d", took, f.adds)
	}
}

func TestAsyncModeDoesNotWaitForInflight(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := &RouterOS{
		logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()),
		pool: p, defGw: a, wait: false, timeout: 5 * time.Second, onExit: "keep",
		queue: make(chan func(), 4), queueSlots: make(chan struct{}, 4),
	}
	r.workerWG.Add(1)
	go r.worker()

	mustClose(t, execAsync(t, r, queryWithA(1)), "first async query")
	be.awaitAdd(t, "1.1.1.1/32") // the worker is now blocked in the add
	mustClose(t, execAsync(t, r, queryWithA(1)), "async query for an inflight ip")
	be.pass(1)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if be.adds != 1 || len(p.flights) != 0 {
		t.Fatalf("adds=%d flights=%d", be.adds, len(p.flights))
	}
}

// Queries waiting on someone else's flight hold no lock and are not counted
// as operations, so Flush and Close only wait for the owner's Apply.
func TestFlushAndCloseWithOwnerAndJoinerBlocked(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)

	owner := execAsync(t, r, queryWithA(1))
	be.awaitAdd(t, "1.1.1.1/32")
	joiner := execAsync(t, r, queryWithA(1))
	mustBlock(t, joiner, "joiner")
	flushed := make(chan struct{})
	go func() {
		r.flush()
		close(flushed)
	}()
	mustBlock(t, flushed, "flush with an add in flight")
	be.pass(1)
	mustClose(t, owner, "owner")
	mustClose(t, joiner, "joiner")
	mustClose(t, flushed, "flush")
	if be.count() != 0 || p.Stats().Dynamic != 0 || len(p.flights) != 0 {
		t.Fatalf("after flush: routes=%d pool=%+v flights=%d", be.count(), p.Stats(), len(p.flights))
	}

	owner = execAsync(t, r, queryWithA(2))
	be.awaitAdd(t, "1.1.1.2/32")
	joiner = execAsync(t, r, queryWithA(2))
	mustBlock(t, joiner, "joiner")
	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	mustBlock(t, closed, "Close with an add in flight")
	be.pass(1)
	mustClose(t, owner, "owner")
	mustClose(t, joiner, "joiner")
	mustClose(t, closed, "Close")
	if len(p.flights) != 0 {
		t.Fatalf("flights=%d after close", len(p.flights))
	}
}

// slowBackend widens the window in which a route is in flight.
type slowBackend struct {
	*fakeBackend
	delay time.Duration
}

func (b *slowBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	time.Sleep(b.delay)
	return b.fakeBackend.AddRoute(dst, gw)
}

func (b *slowBackend) SetRoute(id uint32, gw netip.Addr) error {
	time.Sleep(b.delay)
	return b.fakeBackend.SetRoute(id, gw)
}

// stampBackend is a slowBackend that remembers when the router accepted the
// add of each address.
type stampBackend struct {
	slowBackend
	accepted sync.Map // netip.Addr -> time.Time
}

func (b *stampBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	id, err := b.slowBackend.AddRoute(dst, gw)
	if err == nil {
		b.accepted.Store(dst.Addr(), time.Now())
	}
	return id, err
}

// The property both fixes are about, under contention: whenever Exec returns,
// every IP of its answer has its route installed, and the router accepted
// that route at least hw_delay ago. Answers overlap, arrive in different
// record orders and race for ownership of the same addresses.
func TestWaitModeRouteInPlaceWhenExecReturns(t *testing.T) {
	for _, delay := range []time.Duration{0, 2 * time.Millisecond} {
		t.Run("hw_delay="+delay.String(), func(t *testing.T) {
			be := &stampBackend{slowBackend: slowBackend{fakeBackend: newFake(), delay: 50 * time.Microsecond}}
			p, a, _ := newDelayPool(t, be, 10000, false, delay)
			p.finishStatic()
			r := newWaitRouterOS(p, a, 30*time.Second)

			const workers, rounds = 16, 300
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					for i := 0; i < rounds; i++ {
						want := contendedAnswer(w, i, 0)
						start := time.Now()
						if err := r.Exec(context.Background(), queryWithAddrs(want)); err != nil {
							t.Errorf("Exec: %v", err)
							return
						}
						returned := time.Now()
						if d := returned.Sub(start); d > 10*time.Second {
							t.Errorf("Exec held for %v: a wake-up was lost", d)
							return
						}
						if !p.FastHit(want, a) {
							t.Errorf("Exec returned before every route of %v was installed", want)
							return
						}
						for _, ip := range want {
							at, ok := be.accepted.Load(ip)
							if !ok {
								t.Errorf("Exec returned without a route for %v", ip)
								return
							}
							if age := returned.Sub(at.(time.Time)); age < delay {
								t.Errorf("Exec returned %v after the router accepted %v, hw_delay is %v", age, ip, delay)
								return
							}
						}
					}
				}(w)
			}
			wg.Wait()
			r.opsWG.Wait()
			st := p.Stats()
			if st.Inflight != 0 || st.Offline != 0 || len(p.flights) != 0 {
				t.Fatalf("stats=%+v flights=%d", st, len(p.flights))
			}
			// One add per distinct address: joining never duplicates a route.
			if be.adds != st.Dynamic || be.count() != st.Dynamic {
				t.Fatalf("adds=%d routes=%d pool=%d", be.adds, be.count(), st.Dynamic)
			}
		})
	}
}

// Same contention with everything that can go wrong at once: adds and sets
// failing by trap or transport, two gateways replacing each other, and Flush
// running in between, without and with hw_delay. Nothing here asserts on
// routes; it asserts that no query is ever left waiting on a channel nobody
// closes, and that the server does not panic.
func TestWaitModeNoLostWakeupUnderFailuresAndFlush(t *testing.T) {
	for _, delay := range []time.Duration{0, 500 * time.Microsecond} {
		t.Run("hw_delay="+delay.String(), func(t *testing.T) {
			be := &slowBackend{fakeBackend: newFake(), delay: 20 * time.Microsecond}
			p, a, b := newDelayPool(t, be, 24, true, delay) // small cap: eviction runs too
			p.finishStatic()
			r := newWaitRouterOS(p, a, 30*time.Second)
			viaB := &gwExec{r: r, gw: b}

			stop := make(chan struct{})
			var chaos sync.WaitGroup
			chaos.Add(1)
			go func() {
				defer chaos.Done()
				errs := []error{nil, deviceErr("failure: nope"), nil, errors.New("transport"), nil, deviceErr("no such item")}
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					case <-time.After(300 * time.Microsecond):
					}
					be.mu.Lock()
					be.addErr = errs[i%len(errs)]
					be.setErr = errs[(i+3)%len(errs)]
					be.mu.Unlock()
					if i%7 == 0 {
						r.flush()
					}
				}
			}()

			const workers, rounds, space = 16, 300, 48
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					var ex sequence.Executable = r
					if w%3 == 0 {
						ex = viaB
					}
					for i := 0; i < rounds; i++ {
						start := time.Now()
						if err := ex.Exec(context.Background(), queryWithAddrs(contendedAnswer(w, i, space))); err != nil {
							t.Errorf("Exec: %v", err)
							return
						}
						if d := time.Since(start); d > 10*time.Second {
							t.Errorf("Exec held for %v: a wake-up was lost", d)
							return
						}
					}
				}(w)
			}
			wg.Wait()
			close(stop)
			chaos.Wait()
			r.opsWG.Wait()
			if st := p.Stats(); st.Inflight != 0 || len(p.flights) != 0 {
				t.Fatalf("stats=%+v flights=%d", st, len(p.flights))
			}
		})
	}
}

func TestRouterOSAPIAuthorization(t *testing.T) {
	newRouter := func(token string) *RouterOS {
		f := newFake()
		p, _, _ := newTestPool(t, f, 100, false)
		p.finishStatic()
		return &RouterOS{
			logger:   zap.NewNop(),
			cl:       newClient(clientConfig{}, zap.NewNop()),
			pool:     p,
			wait:     true,
			apiToken: token,
		}
	}
	request := func(r *RouterOS, method, path, remote, token, confirm string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = remote
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if confirm != "" {
			req.Header.Set("X-Mosdns-Confirm", confirm)
		}
		rr := httptest.NewRecorder()
		r.api().ServeHTTP(rr, req)
		return rr
	}
	requestAuth := func(r *RouterOS, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/routes", nil)
		req.RemoteAddr = "192.0.2.10:1234"
		req.Header.Set("Authorization", auth)
		rr := httptest.NewRecorder()
		r.api().ServeHTTP(rr, req)
		return rr
	}

	r := newRouter("")
	if rr := request(r, http.MethodGet, "/routes", "192.0.2.10:1234", "", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("remote request without token status=%d", rr.Code)
	}
	if rr := request(r, http.MethodGet, "/routes", "127.0.0.1:1234", "", ""); rr.Code != http.StatusOK {
		t.Fatalf("loopback request status=%d", rr.Code)
	}
	if rr := request(r, http.MethodPost, "/flush", "127.0.0.1:1234", "", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("unconfirmed flush status=%d", rr.Code)
	}
	if rr := request(r, http.MethodPost, "/flush", "127.0.0.1:1234", "", "flush"); rr.Code != http.StatusOK {
		t.Fatalf("confirmed flush status=%d body=%s", rr.Code, rr.Body.String())
	}

	r = newRouter("secret")
	if rr := request(r, http.MethodGet, "/routes", "192.0.2.10:1234", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status=%d", rr.Code)
	}
	if rr := request(r, http.MethodGet, "/routes", "192.0.2.10:1234", "wrong", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status=%d", rr.Code)
	}
	if rr := request(r, http.MethodGet, "/routes", "192.0.2.10:1234", "secret", ""); rr.Code != http.StatusOK {
		t.Fatalf("valid bearer status=%d", rr.Code)
	}
	if rr := requestAuth(r, "bearer   secret"); rr.Code != http.StatusOK {
		t.Fatalf("case-insensitive bearer status=%d", rr.Code)
	}
}
