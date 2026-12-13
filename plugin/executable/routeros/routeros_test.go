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
	"sync/atomic"
	"testing"
	"time"

	"github.com/IrineSistiana/mosdns/v5/coremain"
	"github.com/IrineSistiana/mosdns/v5/pkg/query_context"
	"github.com/IrineSistiana/mosdns/v5/pkg/utils"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence"
	"github.com/miekg/dns"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
		pool: p, defGw: a, wait: false, waitTimeout: time.Second, onExit: "keep",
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
	r := &RouterOS{logger: zap.NewNop(), pool: p, defGw: a, wait: true, waitTimeout: time.Second}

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
		logger: zap.NewNop(), pool: p, defGw: a, wait: false, waitTimeout: time.Second,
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
		defGw: a, wait: true, waitTimeout: 5 * time.Millisecond, onExit: "clean",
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
		logger: zap.NewNop(), pool: p, defGw: a, wait: true, waitTimeout: 5 * time.Millisecond,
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
		defGw: gw, wait: true, waitTimeout: timeout, hwDelay: p.hwDelay, onExit: "keep",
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
		pool: p, defGw: a, wait: false, waitTimeout: 5 * time.Second, onExit: "keep",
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
		pool: p, defGw: a, wait: false, waitTimeout: 5 * time.Second, onExit: "keep",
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

// heldListBackend keeps a reconciliation inside its list command until
// release is closed, as a slow router or a long repair would.
type heldListBackend struct {
	*fakeBackend
	entered chan struct{}
	release chan struct{}
}

func newHeldList() *heldListBackend {
	return &heldListBackend{fakeBackend: newFake(), entered: make(chan struct{}, 8), release: make(chan struct{})}
}

func (b *heldListBackend) ListRoutes() ([]remoteRoute, error) {
	b.entered <- struct{}{}
	<-b.release
	return b.fakeBackend.ListRoutes()
}

// startSync runs a reconciliation the way a reconnect does and returns once
// it holds the pool.
func (b *heldListBackend) startSync(p *pool) chan struct{} {
	done := make(chan struct{})
	go func() {
		p.Sync(syncClean)
		close(done)
	}()
	<-b.entered
	return done
}

// Review finding 2: a reconciliation takes as long as the routes it has to
// put back. A query with a new address that arrives meanwhile is held for
// timeout + hw_delay like any other, not for the length of the
// reconciliation, and holds no lock while it waits. Its route is written
// when the reconciliation is over. Pool hits are not affected at all.
func TestWaitModeAnswersWhileSyncRuns(t *testing.T) {
	const limit = 80 * time.Millisecond
	be := newHeldList()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, limit)
	learn(p, a, "1.1.1.200")
	syncDone := be.startSync(p)

	start := time.Now()
	if err := r.Exec(context.Background(), queryWithA(200)); err != nil {
		t.Fatal(err)
	}
	// The reconciliation does not end until this test lets it, so any wait
	// for it would show as a hang, not as a few milliseconds.
	if took := time.Since(start); took >= time.Second {
		t.Fatalf("pool hit held for %v by the reconciliation", took)
	}

	start = time.Now()
	held := execAsync(t, r, queryWithA(7)) // new address
	mustBlock(t, held, "query with a new address inside the wait limit")
	// While it waits, Flush and Close must be able to take the lifecycle
	// lock, and other queries to pass.
	if !r.lifeMu.TryLock() {
		t.Fatal("a query waiting for the reconciliation holds the lifecycle lock")
	}
	r.lifeMu.Unlock()
	mustClose(t, held, "query with a new address")
	if took := time.Since(start); took < limit || took > limit+time.Second {
		t.Fatalf("answered after %v, the wait limit is %v", took, limit)
	}
	select {
	case <-syncDone:
		t.Fatal("the reconciliation ended on its own: the test proves nothing")
	default:
	}
	// The route was not written across the reconciliation.
	if be.adds != 1 || p.Stats().Dynamic != 1 {
		t.Fatalf("during the reconciliation: adds=%d pool=%+v", be.adds, p.Stats())
	}

	close(be.release)
	mustClose(t, syncDone, "reconciliation")
	r.opsWG.Wait()
	if _, ok := be.find("1.1.1.7/32"); !ok || !p.FastHit(addrs("1.1.1.7"), a) || be.adds != 2 {
		t.Fatalf("route not written after the reconciliation: adds=%d pool=%+v", be.adds, p.Stats())
	}
	if len(p.flights) != 0 {
		t.Fatalf("flights=%d", len(p.flights))
	}
}

// A reconciliation that is over inside the wait limit costs the query its
// length and nothing else: the route is written afterwards and the response
// waits for it, hw_delay included, as if the reconciliation had not been
// there.
func TestWaitModeWaitsOutShortSync(t *testing.T) {
	const syncTakes, delay = 100 * time.Millisecond, 40 * time.Millisecond
	be := newHeldList()
	p, a, _ := newDelayPool(t, be, 100, false, delay)
	p.finishStatic()
	r := newWaitRouterOS(p, a, 5*time.Second)
	syncDone := be.startSync(p)

	start := time.Now()
	first := execAsync(t, r, queryWithAs(1, 2))
	second := execAsync(t, r, queryWithA(2)) // the same address from another query
	mustBlock(t, first, "query behind the reconciliation")
	time.AfterFunc(syncTakes-20*time.Millisecond, func() { close(be.release) })
	mustClose(t, first, "first query")
	mustClose(t, second, "second query")
	if took := time.Since(start); took < syncTakes+delay {
		t.Fatalf("answered after %v: reconciliation %v plus hw_delay %v not waited out", took, syncTakes, delay)
	}
	if !p.FastHit(addrs("1.1.1.1", "1.1.1.2"), a) {
		t.Fatal("answered before the routes had settled")
	}
	mustClose(t, syncDone, "reconciliation")
	r.opsWG.Wait()
	if be.adds != 2 || be.count() != 2 || len(p.flights) != 0 {
		t.Fatalf("adds=%d routes=%d flights=%d", be.adds, be.count(), len(p.flights))
	}
}

// Review finding 2b: the query's own context ends the hold, in both places
// a response waits. The answer is returned, not an error, and the route is
// still written.
func TestWaitModeHonoursQueryContext(t *testing.T) {
	const deadline = 50 * time.Millisecond
	check := func(t *testing.T, r *RouterOS, qc *query_context.Context) {
		t.Helper()
		start := time.Now() // before the context: its deadline is counted from here at the earliest
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		if err := r.Exec(ctx, qc); err != nil {
			t.Fatalf("Exec returned %v for a query that has its answer", err)
		}
		if took := time.Since(start); took < deadline || took > deadline+time.Second {
			t.Fatalf("Exec returned after %v, the query's deadline is %v", took, deadline)
		}
		if qc.R() == nil || len(qc.R().Answer) != 1 {
			t.Fatal("the response was touched")
		}
	}

	t.Run("waiting for the route", func(t *testing.T) {
		be := newGate()
		p, a, _ := newTestPool(t, be, 100, false)
		p.finishStatic()
		r := newWaitRouterOS(p, a, 5*time.Second)
		check(t, r, queryWithA(1))
		be.pass(1)
		r.opsWG.Wait()
		if !p.FastHit(addrs("1.1.1.1"), a) || be.count() != 1 {
			t.Fatalf("route not written: %+v", p.Stats())
		}
	})

	t.Run("waiting for the reconciliation", func(t *testing.T) {
		be := newHeldList()
		p, a, _ := newTestPool(t, be, 100, false)
		p.finishStatic()
		r := newWaitRouterOS(p, a, 5*time.Second)
		syncDone := be.startSync(p)
		check(t, r, queryWithA(1))
		close(be.release)
		mustClose(t, syncDone, "reconciliation")
		r.opsWG.Wait()
		if !p.FastHit(addrs("1.1.1.1"), a) || be.count() != 1 {
			t.Fatalf("route not written: %+v", p.Stats())
		}
	})

	// A context that is over before Exec is called (the client has gone):
	// nothing is waited for, the route is written all the same.
	t.Run("already ended", func(t *testing.T) {
		f := newFake()
		p, a, _ := newDelayPool(t, f, 100, false, 30*time.Millisecond)
		p.finishStatic()
		r := newWaitRouterOS(p, a, 5*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.Exec(ctx, queryWithA(1)); err != nil {
			t.Fatal(err)
		}
		r.opsWG.Wait()
		if !p.FastHit(addrs("1.1.1.1"), a) || f.count() != 1 {
			t.Fatalf("route not written: %+v", p.Stats())
		}
	})
}

// Flush and Close with a query's write parked behind a reconciliation: they
// wait for the reconciliation and for that write, then do their work, and
// nothing is left over.
func TestFlushAndCloseBehindSync(t *testing.T) {
	for _, op := range []string{"flush", "close"} {
		t.Run(op, func(t *testing.T) {
			be := newHeldList()
			p, a, _ := newTestPool(t, be, 100, false)
			p.finishStatic()
			r := newWaitRouterOS(p, a, 5*time.Second)
			r.onExit = "clean"
			learn(p, a, "1.1.1.200")
			syncDone := be.startSync(p)

			held := execAsync(t, r, queryWithA(1))
			mustBlock(t, held, "query behind the reconciliation")
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				if op == "flush" {
					r.flush()
				} else {
					_ = r.Close()
				}
			}()
			mustBlock(t, ended, op+" behind the reconciliation")
			// Paused now: a new query is answered at once and writes nothing.
			for end := time.Now().Add(2 * time.Second); ; time.Sleep(200 * time.Microsecond) {
				r.lifeMu.RLock()
				paused := r.paused
				r.lifeMu.RUnlock()
				if paused {
					break
				}
				if time.Now().After(end) {
					t.Fatal(op + " never paused the plugin")
				}
			}
			mustClose(t, execAsync(t, r, queryWithA(2)), "query while paused")

			// Flush and Close list the routes again when their turn comes;
			// entered is buffered and release stays closed, so that passes.
			close(be.release)
			mustClose(t, syncDone, "reconciliation")
			mustClose(t, held, "query behind the reconciliation")
			mustClose(t, ended, op)
			if be.count() != 0 || len(p.flights) != 0 {
				t.Fatalf("after %s: routes=%d flights=%d", op, be.count(), len(p.flights))
			}
			if st := p.Stats(); st.Inflight != 0 || (op == "flush" && st.Dynamic != 0) {
				t.Fatalf("after %s: pool=%+v", op, st)
			}
			if _, ok := be.find("1.1.1.2/32"); ok || be.adds != 2 {
				t.Fatalf("after %s: adds=%d, the paused query wrote a route", op, be.adds)
			}
		})
	}
}

// The transaction barrier under contention: reconciliations keep running
// while overlapping answers are written, so queries take both ways into the
// pool all the time. No route may be written across a snapshot (it would
// show as a duplicate or a re-add), no query may be left waiting, and an
// answer released before the limit has its routes in place.
func TestWaitModeSyncBarrierUnderContention(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Millisecond} {
		t.Run("hw_delay="+delay.String(), func(t *testing.T) {
			be := &slowBackend{fakeBackend: newFake(), delay: 50 * time.Microsecond}
			p, a, _ := newDelayPool(t, be, 10000, false, delay)
			p.finishStatic()
			r := newWaitRouterOS(p, a, 30*time.Second)

			stop := make(chan struct{})
			var syncs sync.WaitGroup
			syncs.Add(1)
			go func() {
				defer syncs.Done()
				for {
					select {
					case <-stop:
						return
					case <-time.After(200 * time.Microsecond):
					}
					if res := p.Sync(syncClean); res.Err != "" || res.Added+res.Set+res.Removed != 0 {
						t.Errorf("a reconciliation found the router and the pool apart: %+v", res)
						return
					}
				}
			}()

			const workers, rounds = 16, 200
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
						if d := time.Since(start); d > 10*time.Second {
							t.Errorf("Exec held for %v: a wake-up was lost", d)
							return
						}
						if !p.FastHit(want, a) {
							t.Errorf("Exec returned before every route of %v was installed", want)
							return
						}
					}
				}(w)
			}
			wg.Wait()
			close(stop)
			syncs.Wait()
			r.opsWG.Wait()
			st := p.Stats()
			if st.Inflight != 0 || st.Offline != 0 || len(p.flights) != 0 {
				t.Fatalf("stats=%+v flights=%d", st, len(p.flights))
			}
			if be.adds != st.Dynamic || be.count() != st.Dynamic {
				t.Fatalf("adds=%d routes=%d pool=%d", be.adds, be.count(), st.Dynamic)
			}
		})
	}
}

// newServedRouterOS wires a plugin instance to an apiServer through the real
// client, the way Init does, and returns what it logs at warn and above.
//
// timeout is the router's side (the client's), waitTimeout the DNS client's.
func newServedRouterOS(t *testing.T, s *apiServer, timeout, waitTimeout, hwDelay time.Duration) (*RouterOS, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.WarnLevel)
	l := zap.New(core)
	cl := newClient(clientConfig{address: s.addr(), username: "u", timeout: timeout, comment: "test"}, l)
	p := newPool(cl, l, poolConfig{maxDyn: 40000, hwDelay: hwDelay})
	gi, _ := p.gateway(gwA)
	p.finishStatic()
	r := &RouterOS{
		logger: l, cl: cl, pool: p, defGw: gi, wait: true, waitTimeout: waitTimeout, hwDelay: hwDelay,
		onExit: "keep", startMode: syncClean,
	}
	cl.onReconnect = r.scheduleConnected
	if err := cl.Connect(); err != nil {
		t.Fatal(err)
	}
	if res := r.onConnected(); res.Err != "" {
		t.Fatalf("initial sync: %+v", res)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, logs
}

func logCount(logs *observer.ObservedLogs, substr string) int {
	n := 0
	for _, e := range logs.All() {
		if strings.Contains(e.Message, substr) {
			n++
		}
	}
	return n
}

// Review finding 1, end to end: a burst of new addresses that RouterOS needs
// longer than timeout to commit. The responses are still released at
// timeout + hw_delay, which is what the option promises, but the connection
// stays up and every route is written by the command that was issued for
// it: no reconnect, no failed add, no reconciliation.
func TestWaitModeBurstQueuedPastTimeoutKeepsConnection(t *testing.T) {
	const (
		commit  = 10 * time.Millisecond
		timeout = 300 * time.Millisecond
		burst   = 80 // about 800 ms of commits
	)
	s := newAPIServer(t, commit)
	r, logs := newServedRouterOS(t, s, timeout, timeout, 0)

	var wg sync.WaitGroup
	var slowest, late atomic.Int64
	start := time.Now()
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			t0 := time.Now()
			if err := r.Exec(context.Background(), queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{10, 1, 0, byte(i)})})); err != nil {
				t.Errorf("Exec: %v", err)
			}
			took := time.Since(t0)
			if took >= timeout {
				late.Add(1)
			}
			for {
				old := slowest.Load()
				if int64(took) <= old || slowest.CompareAndSwap(old, int64(took)) {
					break
				}
			}
		}(i)
	}
	wg.Wait()
	// The limit of the DNS wait is unchanged.
	if d := time.Duration(slowest.Load()); d > timeout+time.Second {
		t.Fatalf("a response was held for %v, the limit is %v", d, timeout)
	}
	if late.Load() == 0 {
		t.Fatalf("no response reached the wait limit: the burst did not queue past the timeout, the test proves nothing")
	}
	r.opsWG.Wait() // every add has been answered
	if took := time.Since(start); took < 2*timeout {
		t.Fatalf("the burst was committed in %v, not past the timeout %v", took, timeout)
	}
	conns, adds, routes := s.state()
	st := r.pool.Stats()
	if conns != 1 || !r.cl.Connected() {
		t.Fatalf("the connection was replaced: opened %d, connected=%v", conns, r.cl.Connected())
	}
	if adds != burst || routes != burst || st.Synced != burst || st.Offline != 0 {
		t.Fatalf("adds=%d routes=%d pool=%+v", adds, routes, st)
	}
	if n := logCount(logs, "add route failed") + logCount(logs, "connection lost") + logCount(logs, "sync"); n != 0 {
		t.Fatalf("unexpected log entries: %+v", logs.All())
	}
}

// Findings 1 to 3 together, with a router that really stops answering in
// the middle of a burst. It has carried out some of the adds whose replies
// never arrive. What must happen: the connection is given up once the router
// has been silent for timeout, the adds in flight fail (none is taken for
// confirmed), the client reconnects, and the reconciliation finds out which
// routes exist: every address ends with exactly one route, none is added
// twice. A query with a new address that arrives during the reconciliation
// is not held past the limit.
func TestSilentRouterMidBurstRecovers(t *testing.T) {
	const (
		commit  = 10 * time.Millisecond
		timeout = 300 * time.Millisecond
		burst   = 40
	)
	s := newAPIServer(t, commit)
	r, logs := newServedRouterOS(t, s, timeout, timeout, 0)

	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = r.Exec(context.Background(), queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{10, 6, 0, byte(i)})}))
		}(i)
	}
	time.Sleep(15 * commit) // some adds are answered
	s.mute()                // the rest are carried out, their replies are lost
	wg.Wait()

	// The connection goes: timeout after the last data, not before.
	for end := time.Now().Add(5 * time.Second); r.cl.Connected(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the connection of a silent router was never given up")
		}
	}
	r.opsWG.Wait() // every add of the burst has returned
	st := r.pool.Stats()
	if st.Synced == 0 || st.Offline == 0 || st.Synced+st.Offline != burst || st.Inflight != 0 {
		t.Fatalf("after the connection was given up: %+v, want part of the burst synced and the rest offline", st)
	}
	if _, adds, _ := s.state(); adds <= st.Synced {
		t.Fatalf("router carried out %d adds, %d were confirmed: the test needs adds whose reply was lost", adds, st.Synced)
	}

	// Reconnect (1 s backoff) and reconciliation.
	fresh := netip.AddrFrom4([4]byte{10, 6, 1, 1})
	var asked bool
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		st = r.pool.Stats()
		if r.cl.Connected() && !asked {
			// Right after the reconnect, while the reconciliation is at work
			// or about to be: a new address must not be held past the limit.
			asked = true
			start := time.Now()
			if err := r.Exec(context.Background(), queryWithAddrs([]netip.Addr{fresh})); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > timeout+time.Second {
				t.Fatalf("a query during the reconciliation was held for %v, the limit is %v", took, timeout)
			}
		}
		if asked && r.cl.Connected() && st.Synced == burst+1 && st.Offline == 0 && st.Inflight == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("not recovered: connected=%v pool=%+v", r.cl.Connected(), st)
		}
	}
	r.opsWG.Wait()
	conns, adds, routes := s.state()
	if conns != 2 {
		t.Fatalf("%d connections opened, want the first and one reconnect", conns)
	}
	if dup := s.duplicates(); len(dup) != 0 || routes != burst+1 || adds != burst+1 {
		t.Fatalf("router has %d routes after %d adds for %d addresses; duplicates: %v", routes, adds, burst+1, dup)
	}
	if n := logCount(logs, "connection lost"); n != 1 {
		t.Fatalf("'connection lost' logged %d times", n)
	}
}

// timeout and wait_timeout are two options because they answer two
// questions: when the router counts as dead, and how long a DNS client waits
// for its routes. Each can be set without moving the other.
func TestWaitTimeoutIsIndependentOfRouterTimeout(t *testing.T) {
	// A short wait with a patient client: the response goes out at
	// wait_timeout, long before the router has answered and long before the
	// router's timeout. The connection stays and the route is written.
	t.Run("short wait, long router timeout", func(t *testing.T) {
		const commit, timeout, wait = 400 * time.Millisecond, 5 * time.Second, 50 * time.Millisecond
		s := newAPIServer(t, commit)
		r, logs := newServedRouterOS(t, s, timeout, wait, 0)
		start := time.Now()
		if err := r.Exec(context.Background(), queryWithA(1)); err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		if _, adds, _ := s.state(); took < wait || adds != 0 {
			t.Fatalf("response released after %v with %d adds committed: want it at wait_timeout %v, before the router's reply", took, adds, wait)
		}
		r.opsWG.Wait()
		if conns, _, routes := s.state(); conns != 1 || routes != 1 || !r.pool.FastHit(addrs("1.1.1.1"), r.defGw) || !r.cl.Connected() {
			t.Fatalf("conns=%d routes=%d pool=%+v", conns, routes, r.pool.Stats())
		}
		if logCount(logs, "within wait_timeout") != 1 || logCount(logs, "connection lost") != 0 {
			t.Fatalf("logs: %+v", logs.All())
		}
	})

	// A long wait with a quick router timeout: the adds queue for several
	// times the router's timeout, which is not silence, and every response
	// waits until its route is in place.
	t.Run("long wait, short router timeout", func(t *testing.T) {
		const commit, timeout, wait, burst = 15 * time.Millisecond, 150 * time.Millisecond, 4 * time.Second, 40
		s := newAPIServer(t, commit)
		r, logs := newServedRouterOS(t, s, timeout, wait, 0)
		var wg sync.WaitGroup
		start := time.Now()
		for i := 0; i < burst; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				ip := []netip.Addr{netip.AddrFrom4([4]byte{10, 7, 0, byte(i)})}
				if err := r.Exec(context.Background(), queryWithAddrs(ip)); err != nil {
					t.Errorf("Exec: %v", err)
				}
				if !r.pool.FastHit(ip, r.defGw) {
					t.Errorf("response for %v released before its route was confirmed", ip[0])
				}
			}(i)
		}
		wg.Wait()
		if took := time.Since(start); took < 3*timeout {
			t.Fatalf("the burst took %v, not several times the router timeout %v: the test proves nothing", took, timeout)
		}
		if conns, adds, routes := s.state(); conns != 1 || adds != burst || routes != burst {
			t.Fatalf("conns=%d adds=%d routes=%d", conns, adds, routes)
		}
		if n := logCount(logs, "wait_timeout") + logCount(logs, "connection lost") + logCount(logs, "add route failed"); n != 0 {
			t.Fatalf("logs: %+v", logs.All())
		}
	})
}

// Init, from the configuration as the loader hands it over to a plugin that
// is connected and has done its first reconciliation: every option reaches
// the part it is for.
func TestInitWiresConfiguration(t *testing.T) {
	initWith := func(t *testing.T, s *apiServer, opts map[string]any) (*RouterOS, error) {
		t.Helper()
		raw := map[string]any{"address": s.addr(), "username": "u", "gateway": gwA.String()}
		for k, v := range opts {
			raw[k] = v
		}
		a := new(Args)
		if err := utils.WeakDecode(raw, a); err != nil {
			t.Fatal(err)
		}
		v, err := Init(coremain.NewBP("ros", coremain.NewTestMosdnsWithPlugins(nil)), a)
		if err != nil {
			return nil, err
		}
		r := v.(*RouterOS)
		t.Cleanup(func() { _ = r.Close() })
		return r, nil
	}

	t.Run("defaults", func(t *testing.T) {
		r, err := initWith(t, newAPIServer(t, 0), nil)
		if err != nil {
			t.Fatal(err)
		}
		if c := r.cl.cfg; c.timeout != defaultTimeout || c.commandTimeout != defaultCommandTimeout ||
			c.removeTimePerRoute != defaultRemoveTimePerRoute || c.comment != "mosdns:ros" {
			t.Fatalf("client: %+v", c)
		}
		if !r.wait || r.waitTimeout != defaultWaitTimeout || r.hwDelay != defaultHWDelay || r.pool.hwDelay != defaultHWDelay {
			t.Fatalf("wait=%v wait_timeout=%v hw_delay=%v/%v", r.wait, r.waitTimeout, r.hwDelay, r.pool.hwDelay)
		}
		if len(r.pool.exclude) != len(defaultExclude) || r.pool.maxDyn != defaultMaxDyn {
			t.Fatalf("exclude=%v max_routes=%d", r.pool.exclude, r.pool.maxDyn)
		}
		if !r.cl.Connected() || !r.firstSynced {
			t.Fatalf("connected=%v first sync done=%v", r.cl.Connected(), r.firstSynced)
		}
	})

	// Every duration different, so that none can stand in for another.
	t.Run("every option set", func(t *testing.T) {
		r, err := initWith(t, newAPIServer(t, 0), map[string]any{
			"timeout": "3s", "command_timeout": "7m", "remove_timeout_per_route": "60ms", "wait_timeout": "900ms", "hw_delay": "40ms",
			"exclude": []any{"100.64.0.0/10"}, "max_routes": 123, "comment": "x",
		})
		if err != nil {
			t.Fatal(err)
		}
		if c := r.cl.cfg; c.timeout != 3*time.Second || c.commandTimeout != 7*time.Minute || c.removeTimePerRoute != 60*time.Millisecond || c.comment != "x" {
			t.Fatalf("client: %+v", c)
		}
		if r.waitTimeout != 900*time.Millisecond || r.hwDelay != 40*time.Millisecond || r.pool.hwDelay != 40*time.Millisecond {
			t.Fatalf("wait_timeout=%v hw_delay=%v/%v", r.waitTimeout, r.hwDelay, r.pool.hwDelay)
		}
		if len(r.pool.exclude) != 1 || r.pool.exclude[0] != netip.MustParsePrefix("100.64.0.0/10") || r.pool.maxDyn != 123 {
			t.Fatalf("exclude=%v max_routes=%d", r.pool.exclude, r.pool.maxDyn)
		}
	})

	t.Run("wait false, nothing excluded", func(t *testing.T) {
		r, err := initWith(t, newAPIServer(t, 0), map[string]any{"wait": false, "exclude": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		if r.wait || r.hwDelay != 0 || r.pool.hwDelay != 0 || len(r.pool.exclude) != 0 {
			t.Fatalf("wait=%v hw_delay=%v/%v exclude=%v", r.wait, r.hwDelay, r.pool.hwDelay, r.pool.exclude)
		}
	})

	// Refused before anything is dialled.
	for name, opts := range map[string]map[string]any{
		"hold of the whole query time":  {"wait_timeout": "4950ms", "hw_delay": "50ms"},
		"command_timeout below timeout": {"timeout": "30s", "command_timeout": "10s"},
		"bad exclude":                   {"exclude": []any{"lan"}},
		"bad wait_timeout":              {"wait_timeout": "soon"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAPIServer(t, 0)
			if r, err := initWith(t, s, opts); err == nil {
				t.Fatalf("accepted: %+v", r.cl.cfg)
			}
			if conns, _, _ := s.state(); conns != 0 {
				t.Fatal("the router was dialled for a configuration that is refused")
			}
		})
	}
}

func TestParseTiming(t *testing.T) {
	args := func(timeout, waitTimeout, hwDelay string) *Args {
		return &Args{Timeout: timeout, WaitTimeout: waitTimeout, HWDelay: hwDelay}
	}
	// tm is a timing with the default command_timeout.
	tm := func(timeout, waitTimeout, hwDelay time.Duration) timing {
		return timing{
			timeout: timeout, commandTimeout: defaultCommandTimeout, removeTimePerRoute: defaultRemoveTimePerRoute,
			waitTimeout: waitTimeout, hwDelay: hwDelay,
		}
	}
	ms := time.Millisecond
	for _, tc := range []struct {
		name string
		a    *Args
		wait bool
		want timing
		warn string // part of the one warning expected, "" for none
	}{
		{"defaults", args("", "", ""), true, tm(defaultTimeout, defaultWaitTimeout, defaultHWDelay), ""},
		{"all three set", args("7s", "800ms", "50ms"), true, tm(7*time.Second, 800*ms, 50*ms), ""},
		// The two timeouts do not follow each other.
		{"wait_timeout alone", args("", "300ms", ""), true, tm(defaultTimeout, 300*ms, defaultHWDelay), ""},
		{"timeout written with its default", args("2s", "", ""), true, tm(2*time.Second, defaultWaitTimeout, defaultHWDelay), ""},
		// Before the split this configuration held responses for 4s.
		{"timeout alone", args("4s", "", ""), true, tm(4*time.Second, defaultWaitTimeout, defaultHWDelay), "no longer limits"},
		{"timeout alone, 10s is fine for a router", args("10s", "", ""), true, tm(10*time.Second, defaultWaitTimeout, defaultHWDelay), "no longer limits"},
		{"just below the query time", args("", "4800ms", "199ms"), true, tm(defaultTimeout, 4800*ms, 199*ms), ""},
		{"hw_delay off", args("", "4999ms", "0"), true, tm(defaultTimeout, 4999*ms, 0), ""},
		// wait:false holds nothing: no hold to check, and options that only
		// concern the hold are pointed out when written.
		{"wait false", args("", "", ""), false, tm(defaultTimeout, defaultWaitTimeout, 0), ""},
		{"wait false, timeout alone", args("4s", "", ""), false, tm(4*time.Second, defaultWaitTimeout, 0), ""},
		{"wait false, wait_timeout written", args("", "1s", ""), false, tm(defaultTimeout, time.Second, 0), "wait_timeout 1s is ignored"},
		{"wait false, hw_delay written", args("", "", "150ms"), false, tm(defaultTimeout, defaultWaitTimeout, 0), "hw_delay 150ms is ignored"},
		{"wait false, hw_delay 0 written", args("", "", "0"), false, tm(defaultTimeout, defaultWaitTimeout, 0), ""},
		{"wait false, long hold is nobody's hold", args("", "4s", "0"), false, tm(defaultTimeout, 4*time.Second, 0), "wait_timeout 4s is ignored"},
	} {
		got, warnings, err := parseTiming(tc.a, tc.wait)
		if err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
			continue
		}
		switch {
		case tc.warn == "" && len(warnings) != 0:
			t.Errorf("%s: unexpected warnings %q", tc.name, warnings)
		case tc.warn != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warn)):
			t.Errorf("%s: warnings %q, want one with %q", tc.name, warnings, tc.warn)
		}
	}
	for _, tc := range []struct {
		name string
		a    *Args
		wait bool
	}{
		{"timeout without unit", args("2", "", ""), true},
		{"timeout zero", args("0s", "", ""), true},
		{"timeout negative", args("-1s", "", ""), true},
		{"wait_timeout without unit", args("", "2", ""), true},
		{"wait_timeout zero", args("", "0", ""), true},
		{"wait_timeout negative", args("", "-1s", ""), true},
		{"wait_timeout of the query time", args("", "5s", "0"), true},
		{"wait_timeout beyond the query time", args("", "1m", ""), true},
		{"hw_delay beyond the query time", args("", "", "5s"), true},
		{"hold of exactly the query time", args("", "4900ms", "100ms"), true},
		{"hold beyond the query time, wait_timeout by default", args("", "", "3s"), true},
		// A value that is wrong on its own is wrong whatever wait is.
		{"wait false, bad wait_timeout", args("", "5s", ""), false},
		{"wait false, bad hw_delay", args("", "", "abc"), false},
		{"command_timeout without unit", &Args{CommandTimeout: "600"}, true},
		{"command_timeout zero", &Args{CommandTimeout: "0s"}, true},
		{"command_timeout negative", &Args{CommandTimeout: "-10m"}, true},
		// It includes the time one command is allowed, so it cannot be less.
		{"command_timeout below timeout", &Args{Timeout: "5s", CommandTimeout: "4s", WaitTimeout: "2s"}, true},
		{"command_timeout below the default timeout", &Args{CommandTimeout: "1s"}, false},
		{"remove_timeout_per_route without unit", &Args{RemoveTimeoutPerRoute: "200"}, true},
		{"remove_timeout_per_route zero", &Args{RemoveTimeoutPerRoute: "0"}, true},
		{"remove_timeout_per_route negative", &Args{RemoveTimeoutPerRoute: "-1ms"}, false},
	} {
		if got, _, err := parseTiming(tc.a, tc.wait); err == nil {
			t.Errorf("%s: accepted as %+v", tc.name, got)
		}
	}
	for in, want := range map[string]time.Duration{"": defaultCommandTimeout, "30m": 30 * time.Minute, "90s": 90 * time.Second, "2s": 2 * time.Second} {
		if got, warnings, err := parseTiming(&Args{CommandTimeout: in}, true); err != nil || len(warnings) != 0 || got.commandTimeout != want {
			t.Errorf("command_timeout %q: %+v, %q, %v; want %v", in, got, warnings, err, want)
		}
	}
	for in, want := range map[string]time.Duration{"": defaultRemoveTimePerRoute, "50ms": 50 * ms, "1s": time.Second} {
		if got, warnings, err := parseTiming(&Args{RemoveTimeoutPerRoute: in}, true); err != nil || len(warnings) != 0 || got.removeTimePerRoute != want {
			t.Errorf("remove_timeout_per_route %q: %+v, %q, %v; want %v", in, got, warnings, err, want)
		}
	}
	if defaultWaitTimeout+defaultHWDelay >= mosdnsQueryTimeout || defaultTimeout <= 0 || defaultCommandTimeout < defaultTimeout {
		t.Fatal("defaults")
	}
	// As the configuration loader hands it over.
	var a Args
	raw := map[string]any{
		"address": "192.168.88.1", "username": "u", "gateway": "192.168.88.254",
		"timeout": "3s", "wait_timeout": "1500ms", "command_timeout": "20m", "remove_timeout_per_route": "350ms",
	}
	if err := utils.WeakDecode(raw, &a); err != nil {
		t.Fatal(err)
	}
	want := timing{timeout: 3 * time.Second, commandTimeout: 20 * time.Minute, removeTimePerRoute: 350 * ms, waitTimeout: 1500 * ms, hwDelay: defaultHWDelay}
	if got, warnings, err := parseTiming(&a, true); err != nil || len(warnings) != 0 || got != want {
		t.Fatalf("decoded: %+v, %q, %v", got, warnings, err)
	}
}

// A route the reconciliation writes is as new to the switch chip as one a
// query writes, so it is held the same way: until hw_delay after the router
// confirmed it the entry is not a pool hit, and the reconciliation does not
// end before its last route has settled. A query that asks for such an
// address meanwhile waits and is answered when the route is in place.
// confirmedBackend remembers when the router last confirmed a write.
type confirmedBackend struct {
	*fakeBackend
	at atomic.Int64 // UnixNano, taken after the write returned; 0 before the first
}

func (b *confirmedBackend) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	id, err := b.fakeBackend.AddRoute(dst, gw)
	if err == nil {
		b.at.Store(time.Now().UnixNano())
	}
	return id, err
}

func (b *confirmedBackend) SetRoute(id uint32, gw netip.Addr) error {
	err := b.fakeBackend.SetRoute(id, gw)
	if err == nil {
		b.at.Store(time.Now().UnixNano())
	}
	return err
}

func TestSyncHoldsItsRoutesForHWDelay(t *testing.T) {
	const delay = 150 * time.Millisecond
	type kind struct {
		name  string
		setup func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) // leaves 1.1.1.1 for the sync to repair
		held  bool
	}
	for _, k := range []kind{
		{"add of a route learned offline", func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) {
			f.mu.Lock()
			f.connected = false
			f.mu.Unlock()
			learn(p, a, "1.1.1.1")
			f.mu.Lock()
			f.connected = true
			f.mu.Unlock()
		}, true},
		{"set of a route with the wrong gateway", func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) {
			p.hwDelay = 0
			learn(p, a, "1.1.1.1")
			p.hwDelay = delay
			f.mu.Lock()
			for id, r := range f.routes {
				r.gw = gwB
				f.routes[id] = r
			}
			f.mu.Unlock()
		}, true},
		// A route that is there and right was in the chip long ago.
		{"route already in place", func(t *testing.T, p *pool, f *fakeBackend, a, b uint8) {
			p.hwDelay = 0
			learn(p, a, "1.1.1.1")
			p.hwDelay = delay
		}, false},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFake()
			be := &confirmedBackend{fakeBackend: f}
			p, a, b := newDelayPool(t, be, 100, false, delay)
			p.finishStatic()
			k.setup(t, p, f, a, b)
			be.at.Store(0)
			r := newWaitRouterOS(p, a, 5*time.Second)

			start := time.Now()
			synced := make(chan syncResult, 1)
			go func() { synced <- p.Sync(syncClean) }()
			if !k.held {
				select {
				case res := <-synced:
					if res.Err != "" || time.Since(start) >= delay {
						t.Fatalf("sync with nothing to write: %+v after %v", res, time.Since(start))
					}
				case <-time.After(2 * time.Second):
					t.Fatal("sync did not return")
				}
				return
			}
			// The router has confirmed the route, the hold is running.
			for end := time.Now().Add(2 * time.Second); be.at.Load() == 0; time.Sleep(200 * time.Microsecond) {
				if time.Now().After(end) {
					t.Fatal("the sync never wrote the route")
				}
			}
			confirmed := time.Unix(0, be.at.Load())
			if p.FastHit(addrs("1.1.1.1"), a) {
				t.Fatal("pool hit for a route the router confirmed a moment ago")
			}
			asked := execAsync(t, r, queryWithA(1))
			mustBlock(t, asked, "query for a route inside the sync's hold")
			select {
			case <-synced:
				t.Fatalf("sync returned %v after the router confirmed its route, hw_delay is %v", time.Since(confirmed), delay)
			default:
			}
			mustClose(t, asked, "query")
			if d := time.Since(confirmed); d < delay {
				t.Fatalf("query answered %v after the router confirmed the route, hw_delay is %v", d, delay)
			}
			select {
			case res := <-synced:
				if d := time.Since(confirmed); res.Err != "" || d < delay {
					t.Fatalf("sync: %+v, returned %v after the router confirmed its route", res, d)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("sync did not return")
			}
			r.opsWG.Wait()
			if st := p.Stats(); st.Synced != 1 || st.Inflight != 0 || len(p.flights) != 0 || f.count() != 1 || !p.FastHit(addrs("1.1.1.1"), a) {
				t.Fatalf("pool=%+v flights=%d routes=%d", st, len(p.flights), f.count())
			}
		})
	}
}

// An address covered by a static route needs nothing written, so its answer
// has nothing to wait for: not for a route, and not for a reconciliation.
func TestStaticCoveredAnswerIsNotHeldBySync(t *testing.T) {
	for _, wait := range []bool{true, false} {
		t.Run(map[bool]string{true: "wait", false: "async"}[wait], func(t *testing.T) {
			be := newHeldList()
			p, a, b := newTestPool(t, be, 100, false)
			if err := p.addStatic(netip.MustParsePrefix("10.0.0.0/8"), gwA); err != nil {
				t.Fatal(err)
			}
			p.finishStatic()
			learn(p, a, "1.1.1.200")
			r := newWaitRouterOS(p, a, 5*time.Second)
			r.wait = wait
			r.queue, r.queueSlots = make(chan func(), 4), make(chan struct{}, 4)
			syncDone := be.startSync(p)

			covered := netip.MustParseAddr("10.1.2.3")
			for _, ex := range []sequence.Executable{r, &gwExec{r: r, gw: b}} { // same gateway, and another one
				mustClose(t, execAsync(t, ex, queryWithAddrs([]netip.Addr{covered})), "answer covered by a static route")
			}
			// With an address that is in the pool: still nothing to do.
			mustClose(t, execAsync(t, r, queryWithAddrs([]netip.Addr{covered, netip.MustParseAddr("1.1.1.200")})), "covered and known")
			if len(r.queueSlots) != 0 || len(r.queue) != 0 {
				t.Fatal("an answer with nothing to write took a queue slot")
			}
			close(be.release)
			mustClose(t, syncDone, "reconciliation")
			r.opsWG.Wait()
			if st := p.Stats(); st.Dynamic != 1 || be.adds != 2 { // 1.1.1.200 and the static route
				t.Fatalf("pool=%+v adds=%d", st, be.adds)
			}
		})
	}
}

// Review finding 4: an answer address that must not become a host route gets
// none. The query does not fail and the response is not changed; the other
// addresses of the same answer get their routes as usual.
func TestExecWritesNoRouteForUnroutableAnswers(t *testing.T) {
	reserved := addrs("0.0.0.0", "127.0.0.1", "169.254.1.1", "224.0.0.251", "255.255.255.255")
	lan := []netip.Addr{gwA, netip.MustParseAddr("192.168.88.1"), netip.MustParseAddr("192.168.1.50")}
	// exclude as the option: nil is "not written".
	newPlugin := func(t *testing.T, wait bool, exclude []string) (*RouterOS, *fakeBackend, *observer.ObservedLogs) {
		t.Helper()
		core, logs := observer.New(zapcore.WarnLevel)
		l := zap.New(core)
		ex, err := parseExclude(l, exclude)
		if err != nil {
			t.Fatal(err)
		}
		f := newFake()
		p := newPool(f, l, poolConfig{maxDyn: 100, exclude: ex})
		a, _ := p.gateway(gwA)
		p.finishStatic()
		r := &RouterOS{
			logger: l, cl: newClient(clientConfig{}, zap.NewNop()), pool: p, defGw: a,
			wait: wait, waitTimeout: time.Second, onExit: "keep",
			queue: make(chan func(), 8), queueSlots: make(chan struct{}, 8),
		}
		if !wait {
			r.workerWG.Add(1)
			go r.worker()
			t.Cleanup(func() { _ = r.Close() })
		}
		return r, f, logs
	}
	exec := func(t *testing.T, r *RouterOS, as []netip.Addr) {
		t.Helper()
		qc := queryWithAddrs(as)
		if err := r.Exec(context.Background(), qc); err != nil {
			t.Fatalf("Exec failed the query: %v", err)
		}
		if len(qc.R().Answer) != len(as) {
			t.Fatalf("the response was changed: %d of %d records left", len(qc.R().Answer), len(as))
		}
	}

	t.Run("reserved addresses", func(t *testing.T) {
		r, f, logs := newPlugin(t, true, nil)
		exec(t, r, reserved)
		for _, ip := range reserved {
			exec(t, r, []netip.Addr{ip})
		}
		r.opsWG.Wait()
		if f.adds != 0 || f.count() != 0 || r.pool.Stats().Dynamic != 0 {
			t.Fatalf("adds=%d routes=%d pool=%+v", f.adds, f.count(), r.pool.Stats())
		}
		// Said once, not once per query.
		if n := logCount(logs, "no route written"); n != 1 {
			t.Fatalf("%d warnings: %+v", n, logs.All())
		}
		if e := logs.All()[0].ContextMap(); e["reason"] != dropReserved || e["qname"] != "example.com." {
			t.Fatalf("warning fields: %+v", e)
		}
	})

	t.Run("the rest of the answer is routed", func(t *testing.T) {
		r, f, _ := newPlugin(t, true, nil)
		mixed := append(addrs("0.0.0.0", "1.1.1.1"), append(reserved, addrs("1.1.1.2")...)...)
		exec(t, r, mixed)
		r.opsWG.Wait()
		if f.adds != 2 || !r.pool.FastHit(addrs("1.1.1.1", "1.1.1.2"), r.defGw) {
			t.Fatalf("adds=%d pool=%+v", f.adds, r.pool.Stats())
		}
		for _, ip := range reserved {
			if _, ok := f.find(ip.String() + "/32"); ok {
				t.Fatalf("route written for %s", ip)
			}
		}
		// Asked again, the answer is served from the pool: nothing is in
		// flight and nothing is sent to the router.
		exec(t, r, mixed)
		r.opsWG.Wait()
		if f.adds != 2 || f.sets != 0 {
			t.Fatalf("second query: adds=%d sets=%d", f.adds, f.sets)
		}
	})

	// Not written: the private networks are excluded, which covers the
	// gateway and the router of an ordinary LAN.
	t.Run("exclude by default", func(t *testing.T) {
		r, f, logs := newPlugin(t, true, nil)
		exec(t, r, append(append([]netip.Addr{}, lan...), addrs("10.1.2.3", "172.16.0.1", "172.31.255.254", "1.1.1.1", "172.32.0.1")...))
		r.opsWG.Wait()
		if f.adds != 2 || !r.pool.FastHit(addrs("1.1.1.1", "172.32.0.1"), r.defGw) {
			t.Fatalf("adds=%d pool=%+v", f.adds, r.pool.Stats())
		}
		if n := logCount(logs, "no route written"); n != 1 || logs.All()[0].ContextMap()["reason"] != dropExcluded {
			t.Fatalf("warnings: %+v", logs.All())
		}
	})

	// Private addresses, the gateway and the router are valid destinations
	// for somebody: an empty list excludes nothing.
	t.Run("empty exclude list", func(t *testing.T) {
		r, f, logs := newPlugin(t, true, []string{})
		exec(t, r, lan)
		r.opsWG.Wait()
		if f.adds != len(lan) || logCount(logs, "no route written") != 0 {
			t.Fatalf("adds=%d logs=%+v", f.adds, logs.All())
		}
	})

	// A list of one's own replaces the default, it is not added to it.
	t.Run("exclude list", func(t *testing.T) {
		r, f, logs := newPlugin(t, true, []string{"192.168.0.0/16", "10.9.9.9"})
		exec(t, r, append(append([]netip.Addr{}, lan...), addrs("10.9.9.9", "10.9.9.8", "1.1.1.1")...))
		r.opsWG.Wait()
		if f.adds != 2 || !r.pool.FastHit(addrs("10.9.9.8", "1.1.1.1"), r.defGw) {
			t.Fatalf("adds=%d pool=%+v", f.adds, r.pool.Stats())
		}
		if n := logCount(logs, "no route written"); n != 1 || logs.All()[0].ContextMap()["reason"] != dropExcluded {
			t.Fatalf("warnings: %+v", logs.All())
		}
	})

	// wait:false goes through the same filter, before it takes a queue slot.
	t.Run("wait false", func(t *testing.T) {
		r, f, _ := newPlugin(t, false, []string{"192.168.0.0/16"})
		exec(t, r, append(append([]netip.Addr{}, reserved...), lan...))
		if len(r.queueSlots) != 0 {
			t.Fatal("an answer with nothing to route took a queue slot")
		}
		exec(t, r, append(reserved, addrs("1.1.1.1")...))
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if f.adds != 1 {
			t.Fatalf("adds=%d", f.adds)
		}
		if _, ok := f.find("1.1.1.1/32"); !ok {
			t.Fatal("the routable address got no route")
		}
	})
}

func TestParseExclude(t *testing.T) {
	got, err := parseExclude(zap.NewNop(), []string{"192.168.0.0/16", " 10.0.0.1 ", "172.16.5.4/12", "fc00::/7", "::1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.168.0.0/16", "10.0.0.1/32", "172.16.0.0/12"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i, w := range want {
		if got[i] != netip.MustParsePrefix(w) {
			t.Fatalf("#%d got %v want %v", i, got[i], w)
		}
	}
	// Not written: the default. Written empty: nothing.
	def, err := parseExclude(zap.NewNop(), nil)
	if err != nil || len(def) != 3 {
		t.Fatalf("default: %v, %v", def, err)
	}
	for i, w := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		if def[i] != netip.MustParsePrefix(w) {
			t.Fatalf("default #%d is %v, want %v", i, def[i], w)
		}
	}
	if got, err := parseExclude(zap.NewNop(), []string{}); err != nil || len(got) != 0 {
		t.Fatalf("empty list: %v, %v", got, err)
	}
	for _, bad := range []string{"", "lan", "192.168.0.0/33", "192.168.0", "192.168.0.0/16,10.0.0.0/8"} {
		if got, err := parseExclude(zap.NewNop(), []string{bad}); err == nil {
			t.Errorf("%q accepted as %v", bad, got)
		}
	}
	// As the configuration loader hands it over.
	var a Args
	raw := map[string]any{"address": "192.168.88.1", "username": "u", "gateway": "192.168.88.254", "exclude": []any{"10.0.0.0/8", "192.168.88.1"}}
	if err := utils.WeakDecode(raw, &a); err != nil {
		t.Fatal(err)
	}
	if got, err := parseExclude(zap.NewNop(), a.Exclude); err != nil || len(got) != 2 {
		t.Fatalf("decoded %q -> %v, %v", a.Exclude, got, err)
	}
	// "exclude: []" in the configuration must arrive as an empty list, not
	// as an option that was not written; and the other way round.
	for _, tc := range []struct {
		raw  map[string]any
		want int
	}{
		{map[string]any{"exclude": []any{}}, 0},
		{map[string]any{}, 3},
		{map[string]any{"exclude": nil}, 3},
	} {
		var a Args
		if err := utils.WeakDecode(tc.raw, &a); err != nil {
			t.Fatal(err)
		}
		if got, err := parseExclude(zap.NewNop(), a.Exclude); err != nil || len(got) != tc.want {
			t.Errorf("%v decoded to %#v -> %d networks, %v; want %d", tc.raw, a.Exclude, len(got), err, tc.want)
		}
	}
}

// Exec on an answer whose routes are all in the pool: what every repeated
// query costs.
func benchmarkExecHit(b *testing.B, n int) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	ips := make([]netip.Addr, n)
	for i := range ips {
		ips[i] = netip.AddrFrom4([4]byte{1, 1, 1, byte(i + 1)})
	}
	acts, rm := p.Learn(ips, a)
	p.Apply(acts, rm)
	r := &RouterOS{logger: zap.NewNop(), pool: p, defGw: a, wait: true, waitTimeout: time.Second}
	qc := queryWithAddrs(ips)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.Exec(ctx, qc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecHit1(b *testing.B) { benchmarkExecHit(b, 1) }
func BenchmarkExecHit4(b *testing.B) { benchmarkExecHit(b, 4) }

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
