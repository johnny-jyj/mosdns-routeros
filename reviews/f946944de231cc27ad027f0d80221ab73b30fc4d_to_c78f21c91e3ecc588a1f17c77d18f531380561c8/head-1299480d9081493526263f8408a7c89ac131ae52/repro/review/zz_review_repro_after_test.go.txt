package routeros

// Reproductions for the code review of 2026-12-13 (HEAD c78f21c).
//
// This copy is for the code after the fix. It differs from
// zz_review_repro_test.go in one word: the field RouterOS.timeout was renamed
// to waitTimeout when timeout and wait_timeout were separated. Every test
// that reproduces a defect is expected to FAIL here.
//
// This file is NOT part of the repository. It is compiled into the routeros
// package with a go build overlay, so the work tree stays untouched:
//
//	notes/repro/code-review/run.sh
//
// Every test here PASSES when it observes the behaviour the report describes,
// and prints the numbers with t.Log.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-routeros/routeros/v3/proto"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// ---------------------------------------------------------------------------
// A fake RouterOS API server on 127.0.0.1. Like the real device it handles
// the commands of one connection one after the other; every /ip/route/add
// takes addDelay (README: "RouterOS 每秒只提交约 55 条", about 22 ms each).
// ---------------------------------------------------------------------------

type fakeROS struct {
	ln       net.Listener
	addDelay time.Duration

	mu     sync.Mutex
	nextID uint32
	routes map[uint32][2]string // id -> dst, gateway
	conns  int
	adds   int

	// printRe > 0: answer /ip/route/print with that many !re and never !done.
	printRe int
	// silent commands never get a reply.
	silent map[string]bool
}

func newFakeROS(t *testing.T, addDelay time.Duration) *fakeROS {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeROS{ln: ln, addDelay: addDelay, nextID: 1, routes: map[uint32][2]string{}, silent: map[string]bool{}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns++
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeROS) addr() string { return s.ln.Addr().String() }

func (s *fakeROS) serve(c net.Conn) {
	defer c.Close()
	r := &cmdReader{br: bufio.NewReader(c)}
	w := proto.NewWriter(c)
	reply := func(tag string, words ...string) bool {
		w.BeginSentence()
		for _, x := range words {
			w.WriteWord(x)
		}
		if tag != "" {
			w.WriteWord(".tag=" + tag)
		}
		return w.EndSentence() == nil
	}
	for {
		sen, err := r.ReadSentence()
		if err != nil {
			return
		}
		s.mu.Lock()
		silent := s.silent[sen.Word]
		printRe := s.printRe
		s.mu.Unlock()
		if silent {
			continue
		}
		switch sen.Word {
		case "/login":
			if !reply(sen.Tag, "!done") {
				return
			}
		case "/ip/route/add":
			time.Sleep(s.addDelay)
			s.mu.Lock()
			id := s.nextID
			s.nextID++
			s.routes[id] = [2]string{sen.Map["dst-address"], sen.Map["gateway"]}
			s.adds++
			s.mu.Unlock()
			if !reply(sen.Tag, "!done", fmt.Sprintf("=ret=*%X", id)) {
				return
			}
		case "/ip/route/print":
			s.mu.Lock()
			type row struct {
				id  uint32
				dst string
				gw  string
			}
			var rows []row
			for id, v := range s.routes {
				rows = append(rows, row{id, v[0], v[1]})
			}
			s.mu.Unlock()
			for i, x := range rows {
				if printRe > 0 && i >= printRe {
					break
				}
				if !reply(sen.Tag, "!re", fmt.Sprintf("=.id=*%X", x.id), "=dst-address="+x.dst,
					"=gateway="+x.gw, "=routing-table=main", "=distance=1") {
					return
				}
			}
			if printRe > 0 {
				continue // never !done
			}
			if !reply(sen.Tag, "!done") {
				return
			}
		case "/ip/route/remove":
			s.mu.Lock()
			for _, x := range strings.Split(sen.Map["numbers"], ",") {
				if id, err := parseID(x); err == nil {
					delete(s.routes, id)
				}
			}
			s.mu.Unlock()
			if !reply(sen.Tag, "!done") {
				return
			}
		default: // set and everything else
			if !reply(sen.Tag, "!done") {
				return
			}
		}
	}
}

// cmdReader reads command sentences. proto.Reader only accepts the words of
// replies (it rejects query words such as "?comment=x").
type cmdReader struct{ br *bufio.Reader }

func (r *cmdReader) word() (string, error) {
	b, err := r.br.ReadByte()
	if err != nil {
		return "", err
	}
	n := int(b)
	extra := 0
	switch {
	case b&0x80 == 0:
	case b&0xC0 == 0x80:
		n, extra = int(b&^0xC0), 1
	case b&0xE0 == 0xC0:
		n, extra = int(b&^0xE0), 2
	case b&0xF0 == 0xE0:
		n, extra = int(b&^0xF0), 3
	default:
		n, extra = 0, 4
	}
	for i := 0; i < extra; i++ {
		x, err := r.br.ReadByte()
		if err != nil {
			return "", err
		}
		n = n<<8 | int(x)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r.br, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func (r *cmdReader) ReadSentence() (*proto.Sentence, error) {
	sen := proto.NewSentence()
	for {
		w, err := r.word()
		if err != nil {
			return nil, err
		}
		switch {
		case w == "":
			return sen, nil
		case sen.Word == "":
			sen.Word = w
		case strings.HasPrefix(w, ".tag="):
			sen.Tag = w[5:]
		case strings.HasPrefix(w, "="):
			k, v, _ := strings.Cut(w[1:], "=")
			sen.Map[k] = v
		}
	}
}

func (s *fakeROS) snapshot() (conns, adds, routes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns, s.adds, len(s.routes)
}

// newRealRouterOS wires a RouterOS plugin instance to the fake server through
// the real client, the way Init does.
func newRealRouterOS(t *testing.T, s *fakeROS, timeout, hwDelay time.Duration) (*RouterOS, *observer.ObservedLogs) {
	t.Helper()
	return newRealRouterOSSplit(t, s, timeout, timeout, hwDelay)
}

// newRealRouterOSSplit lets the command watchdog (cmdTimeout) differ from the
// limit of the DNS wait (waitTimeout). The plugin has one option for both.
func newRealRouterOSSplit(t *testing.T, s *fakeROS, cmdTimeout, waitTimeout, hwDelay time.Duration) (*RouterOS, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.WarnLevel)
	l := zap.New(core)
	cl := newClient(clientConfig{address: s.addr(), username: "u", timeout: cmdTimeout, comment: "review"}, l)
	p := newPool(cl, l, poolConfig{maxDyn: 40000, hwDelay: hwDelay})
	gi, _ := p.gateway(gwA)
	p.finishStatic()
	r := &RouterOS{
		logger: l, cl: cl, pool: p, defGw: gi, wait: true, waitTimeout: waitTimeout, hwDelay: hwDelay,
		onExit: "keep", startMode: syncClean,
		queue: make(chan func(), asyncQueueSize), queueSlots: make(chan struct{}, asyncQueueSize),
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

func countLogs(logs *observer.ObservedLogs, substr string) int {
	n := 0
	for _, e := range logs.All() {
		if strings.Contains(e.Message, substr) {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// F1. A cold burst larger than timeout/commit-time tears the API connection
// down. wait:true sends one add per query concurrently; RouterOS commits them
// one by one; the per-command watchdog (timeout, default 2s) counts the time
// a command spends queueing behind the others and then closes the whole
// connection.
// ---------------------------------------------------------------------------

func TestReviewF1_BurstBeyondTimeoutKillsConnection(t *testing.T) {
	const (
		commit  = 22 * time.Millisecond // measured on the CRS504 (README)
		timeout = 2 * time.Second       // default
		burst   = 150                   // 150 * 22ms = 3.3s > 2s
	)
	s := newFakeROS(t, commit)
	r, logs := newRealRouterOS(t, s, timeout, 0)

	var wg sync.WaitGroup
	var late atomic.Int32
	start := time.Now()
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			qc := queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)})})
			t0 := time.Now()
			_ = r.Exec(context.Background(), qc)
			if time.Since(t0) >= timeout {
				late.Add(1)
			}
		}(i)
	}
	wg.Wait()
	burstTook := time.Since(start)

	// Give the reconnect (1s backoff) and its reconciliation time to finish.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st := r.pool.Stats()
		if r.cl.Connected() && st.Synced == burst {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	healed := time.Since(start)
	conns, adds, routes := s.snapshot()
	st := r.pool.Stats()
	t.Logf("burst=%d commit=%v timeout=%v", burst, commit, timeout)
	t.Logf("burst answered after %v; %d of %d answers were released by the wait timeout (route not confirmed)",
		burstTook.Round(time.Millisecond), late.Load(), burst)
	t.Logf("API connections opened: %d (1 = no reconnect)", conns)
	t.Logf("log: 'connection lost' x%d, 'add route failed' x%d, 'did not confirm route within timeout' x%d",
		countLogs(logs, "connection lost"), countLogs(logs, "add route failed"), countLogs(logs, "did not confirm"))
	reasons := map[string]int{}
	for _, e := range logs.All() {
		if e.Message == "add route failed" {
			reasons[fmt.Sprint(e.ContextMap()["error"])]++
		}
	}
	for reason, n := range reasons {
		t.Logf("  add route failed x%d: %s", n, reason)
	}
	t.Logf("pool settled after %v: synced=%d offline=%d inflight=%d; router routes=%d, adds seen by router=%d",
		healed.Round(time.Millisecond), st.Synced, st.Offline, st.Inflight, routes, adds)
	if conns < 2 {
		t.Fatalf("expected the burst to kill the connection; conns=%d", conns)
	}
}

// What the same burst looks like when queueing does not trip the watchdog:
// the DNS wait limit stays at 2s, the command watchdog is set far above the
// queueing time. This is not a fix, only the two roles of `timeout` pulled
// apart to see which part of F1 is the wait limit and which is the teardown.
func TestReviewF1_SameBurstWithoutTeardown(t *testing.T) {
	const (
		commit      = 22 * time.Millisecond
		waitTimeout = 2 * time.Second
		burst       = 150
	)
	s := newFakeROS(t, commit)
	r, logs := newRealRouterOSSplit(t, s, 30*time.Second, waitTimeout, 0)

	var wg sync.WaitGroup
	var late atomic.Int32
	start := time.Now()
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			qc := queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{10, 4, byte(i >> 8), byte(i)})})
			t0 := time.Now()
			_ = r.Exec(context.Background(), qc)
			if time.Since(t0) >= waitTimeout {
				late.Add(1)
			}
		}(i)
	}
	wg.Wait()
	burstTook := time.Since(start)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && r.pool.Stats().Synced != burst {
		time.Sleep(20 * time.Millisecond)
	}
	settled := time.Since(start)
	conns, _, routes := s.snapshot()
	t.Logf("burst answered after %v; %d of %d answers were released by the wait timeout (route not confirmed)",
		burstTook.Round(time.Millisecond), late.Load(), burst)
	t.Logf("API connections opened: %d; 'connection lost' x%d, 'add route failed' x%d",
		conns, countLogs(logs, "connection lost"), countLogs(logs, "add route failed"))
	t.Logf("all %d routes on the router and synced after %v", routes, settled.Round(time.Millisecond))
	if conns != 1 || routes != burst {
		t.Fatalf("conns=%d routes=%d", conns, routes)
	}
}

// Control: the same burst when it fits into the timeout.
func TestReviewF1_Control_BurstWithinTimeout(t *testing.T) {
	s := newFakeROS(t, 22*time.Millisecond)
	r, logs := newRealRouterOS(t, s, 2*time.Second, 0)
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = r.Exec(context.Background(), queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{10, 2, 0, byte(i)})}))
		}(i)
	}
	wg.Wait()
	conns, _, routes := s.snapshot()
	t.Logf("burst=60: connections=%d routes=%d synced=%d 'connection lost' x%d",
		conns, routes, r.pool.Stats().Synced, countLogs(logs, "connection lost"))
	if conns != 1 || routes != 60 {
		t.Fatalf("control failed: conns=%d routes=%d", conns, routes)
	}
}

// ---------------------------------------------------------------------------
// F2. wait:true: a query with a new IP blocks on pool.opMu for as long as a
// reconciliation runs. That wait is before the timeout+hw_delay timer and
// ignores the query's context.
// ---------------------------------------------------------------------------

type slowListBackend struct {
	*fakeBackend
	entered chan struct{}
	release chan struct{}
}

func (b *slowListBackend) ListRoutes() ([]remoteRoute, error) {
	b.entered <- struct{}{}
	<-b.release
	return b.fakeBackend.ListRoutes()
}

func TestReviewF2_SyncBlocksColdQueriesPastTimeoutAndContext(t *testing.T) {
	be := &slowListBackend{fakeBackend: newFake(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	const waitLimit = 50 * time.Millisecond
	r := newWaitRouterOS(p, a, waitLimit) // timeout 50ms, hw_delay 0

	// A route that is already synced: its queries must not be affected.
	learn(p, a, "1.1.1.200")

	syncDone := make(chan struct{})
	go func() { p.Sync(syncClean); close(syncDone) }() // what a reconnect does
	<-be.entered

	const syncTakes = 1500 * time.Millisecond
	time.AfterFunc(syncTakes, func() { close(be.release) })

	hot := time.Now()
	_ = r.Exec(context.Background(), queryWithA(200))
	t.Logf("pool hit during the sync: answered in %v", time.Since(hot).Round(time.Microsecond))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond) // the query's own deadline
	defer cancel()
	t0 := time.Now()
	_ = r.Exec(ctx, queryWithA(7)) // new IP
	took := time.Since(t0)
	<-syncDone
	t.Logf("new IP during the sync: answered after %v (wait limit timeout+hw_delay = %v, query deadline = 100ms, sync took %v)",
		took.Round(time.Millisecond), waitLimit, syncTakes)
	if took < syncTakes-200*time.Millisecond {
		t.Fatalf("query was not held by the sync: %v", took)
	}
}

// F2b. The wait for the route itself also ignores the query's context.
func TestReviewF2b_WaitIgnoresQueryContext(t *testing.T) {
	be := newGate()
	p, a, _ := newTestPool(t, be, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	err := r.Exec(ctx, queryWithA(1))
	took := time.Since(t0)
	be.pass(1)
	t.Logf("query context expired after 50ms; Exec returned after %v with err=%v", took.Round(time.Millisecond), err)
	if took < 900*time.Millisecond {
		t.Fatalf("Exec honoured the context: %v", took)
	}
}

// ---------------------------------------------------------------------------
// F3. Commands in flight on a connection that the client closes itself (the
// watchdog of another command, or Close) come back with err == nil and an
// incomplete reply. SetRoute and RemoveRoutes report success; ListRoutes
// returns a truncated list as if it were complete.
// ---------------------------------------------------------------------------

func TestReviewF3_LocalCloseTurnsInflightCommandsIntoSuccess(t *testing.T) {
	s := newFakeROS(t, 0)
	l := zap.NewNop()
	cl := newClient(clientConfig{address: s.addr(), username: "u", timeout: 300 * time.Millisecond, comment: "review"}, l)
	if err := cl.Connect(); err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	// Ten routes on the router.
	for i := 0; i < 10; i++ {
		if _, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 3, 0, byte(i)}), 32), gwA); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	s.printRe = 3 // the list stalls after 3 of 10 rows
	s.silent["/ip/route/remove"] = true
	s.silent["/ip/route/set"] = true
	s.silent["/hang"] = true
	s.mu.Unlock()

	type listRes struct {
		n   int
		err error
	}
	listC := make(chan listRes, 1)
	rmC := make(chan error, 1)
	setC := make(chan error, 1)
	go func() { rs, err := cl.ListRoutes(); listC <- listRes{len(rs), err} }() // 30s bulk timeout
	go func() { rmC <- cl.RemoveRoutes([]uint32{1, 2, 3}) }()                  // 30s bulk timeout
	time.Sleep(100 * time.Millisecond)
	go func() { _, err := cl.run("/hang"); _ = err }() // times out at +300ms and invalidates the connection
	time.Sleep(100 * time.Millisecond)
	go func() { setC <- cl.SetRoute(4, gwB) }() // its own deadline is 100ms later than /hang's

	lr := <-listC
	rmErr := <-rmC
	setErr := <-setC
	_, _, routes := s.snapshot()
	t.Logf("router has 10 routes; none was removed or changed (routes on router: %d)", routes)
	t.Logf("ListRoutes   -> %d routes, err=%v", lr.n, lr.err)
	t.Logf("RemoveRoutes -> err=%v", rmErr)
	t.Logf("SetRoute     -> err=%v", setErr)
	if lr.err != nil || lr.n != 3 || rmErr != nil || setErr != nil {
		t.Fatalf("not reproduced")
	}
}

// ---------------------------------------------------------------------------
// F4. Every A record becomes a /32, whatever the address is.
// ---------------------------------------------------------------------------

func TestReviewF4_AnyAnswerAddressBecomesARoute(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	r := newWaitRouterOS(p, a, time.Second)
	bad := []netip.Addr{
		netip.MustParseAddr("0.0.0.0"),
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("169.254.1.1"),
		netip.MustParseAddr("224.0.0.251"),
		netip.MustParseAddr("255.255.255.255"),
		gwA,                                 // the next hop itself
		netip.MustParseAddr("192.168.88.1"), // README example: the router's own address
	}
	_ = r.Exec(context.Background(), queryWithAddrs(bad))
	for _, ip := range bad {
		rt, ok := f.find(ip.String() + "/32")
		t.Logf("answer %-16s -> route installed: %v (via %v)", ip, ok, rt.gw)
		if !ok {
			t.Fatalf("%s was filtered", ip)
		}
	}
}

// ---------------------------------------------------------------------------
// F5. A reconciliation that finds a pool route missing on the router and
// fails to add it back leaves the old .id on the entry.
// ---------------------------------------------------------------------------

func TestReviewF5_StaleIDSurvivesFailedReAdd(t *testing.T) {
	f := newFake()
	p, a, _ := newTestPool(t, f, 100, false)
	p.finishStatic()
	learn(p, a, "1.1.1.1")
	old := p.dyn[0x01010101].id

	f.mu.Lock()
	delete(f.routes, old) // deleted behind our back
	f.addErr = errors.New("write: broken pipe")
	f.mu.Unlock()
	res := p.Sync(syncClean)

	e := p.dyn[0x01010101]
	t.Logf("sync err=%q; entry state=%d (2=offline) id=%d (was %d, route no longer exists)", res.Err, e.state, e.id, old)
	if e.state != stateOffline || e.id != old {
		t.Fatalf("not reproduced")
	}
}
