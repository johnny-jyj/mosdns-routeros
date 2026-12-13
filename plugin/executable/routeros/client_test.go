package routeros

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

	ros "github.com/go-routeros/routeros/v3"
	"github.com/go-routeros/routeros/v3/proto"
	"go.uber.org/zap"
)

// apiServer is a RouterOS API server on 127.0.0.1 for the tests that need
// the real client and a real connection. Like the device it works through
// the commands of a connection one after the other; an /ip/route/add takes
// commit.
type apiServer struct {
	ln     net.Listener
	commit time.Duration

	mu     sync.Mutex
	nextID uint32
	routes map[uint32][2]string // id -> dst-address, gateway
	conns  int
	adds   int
	// listRows > 0: /ip/route/print sends that many rows and then nothing,
	// not even !done.
	listRows int
	// Commands in silent are read and never answered.
	silent map[string]bool
	// Commands in trap are refused with that message.
	trap map[string]string
	// removeTime > 0: an /ip/route/remove takes that long.
	removeTime time.Duration
	// How many routes each /ip/route/remove command named, in order.
	removeSizes []int
	// Connections up to this one (counted from 1) no longer send anything:
	// their commands are still carried out, the replies are lost.
	mutedUpTo int
}

func newAPIServer(t *testing.T, commit time.Duration) *apiServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &apiServer{
		ln: ln, commit: commit, nextID: 1,
		routes: map[uint32][2]string{}, silent: map[string]bool{}, trap: map[string]string{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns++
			n := s.conns
			s.mu.Unlock()
			go s.serve(c, n)
		}
	}()
	return s
}

func (s *apiServer) addr() string { return s.ln.Addr().String() }

func (s *apiServer) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// state returns the number of connections accepted, of adds committed and
// of routes present.
func (s *apiServer) state() (conns, adds, routes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns, s.adds, len(s.routes)
}

// mute makes every connection open now go silent, see mutedUpTo.
func (s *apiServer) mute() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mutedUpTo = s.conns
}

// duplicates returns the destinations the router holds more than one route
// for.
func (s *apiServer) duplicates() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]int{}
	for _, v := range s.routes {
		seen[v[0]]++
	}
	var out []string
	for dst, n := range seen {
		if n > 1 {
			out = append(out, dst)
		}
	}
	return out
}

func (s *apiServer) serve(c net.Conn, n int) {
	defer c.Close()
	r := &sentenceReader{br: bufio.NewReader(c)}
	w := proto.NewWriter(c)
	reply := func(tag string, words ...string) bool {
		s.mu.Lock()
		muted := n <= s.mutedUpTo
		s.mu.Unlock()
		if muted {
			return true
		}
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
		sen, err := r.read()
		if err != nil {
			return
		}
		s.mu.Lock()
		silent := s.silent[sen.Word]
		trap := s.trap[sen.Word]
		listRows := s.listRows
		removeTime := s.removeTime
		s.mu.Unlock()
		if silent {
			continue
		}
		if trap != "" {
			if !reply(sen.Tag, "!trap", "=message="+trap) || !reply(sen.Tag, "!done") {
				return
			}
			continue
		}
		if sen.Word == "/fatal" { // an error that is not a trap
			if !reply(sen.Tag, "!fatal", "=message=test") {
				return
			}
			continue
		}
		ok := true
		switch sen.Word {
		case "/ip/route/add":
			time.Sleep(s.commit)
			s.mu.Lock()
			id := s.nextID
			s.nextID++
			s.routes[id] = [2]string{sen.Map["dst-address"], sen.Map["gateway"]}
			s.adds++
			s.mu.Unlock()
			ok = reply(sen.Tag, "!done", fmt.Sprintf("=ret=*%X", id))
		case "/ip/route/print":
			type row struct {
				id      uint32
				dst, gw string
			}
			var rows []row
			s.mu.Lock()
			for id, v := range s.routes {
				rows = append(rows, row{id, v[0], v[1]})
			}
			s.mu.Unlock()
			for i, x := range rows {
				if listRows > 0 && i >= listRows {
					break
				}
				if !reply(sen.Tag, "!re", fmt.Sprintf("=.id=*%X", x.id), "=dst-address="+x.dst,
					"=gateway="+x.gw, "=routing-table=main", "=distance=1") {
					return
				}
			}
			if listRows == 0 {
				ok = reply(sen.Tag, "!done")
			}
		case "/ip/route/remove":
			// As RouterOS 7.23.8 does it: the ids are taken in order, and
			// the first that does not exist ends the command with a trap.
			// What came before it is removed, what comes after is not.
			time.Sleep(removeTime)
			missing := false
			s.mu.Lock()
			s.removeSizes = append(s.removeSizes, strings.Count(sen.Map["numbers"], ",")+1)
			for _, x := range strings.Split(sen.Map["numbers"], ",") {
				id, err := parseID(x)
				if _, there := s.routes[id]; err != nil || !there {
					missing = true
					break
				}
				delete(s.routes, id)
			}
			s.mu.Unlock()
			if missing {
				ok = reply(sen.Tag, "!trap", "=message=no such item (4)") && reply(sen.Tag, "!done")
			} else {
				ok = reply(sen.Tag, "!done")
			}
		default: // /login, set and anything else
			ok = reply(sen.Tag, "!done")
		}
		if !ok {
			return
		}
	}
}

// sentenceReader reads command sentences. proto.Reader is for replies only:
// it rejects query words such as "?comment=x".
type sentenceReader struct{ br *bufio.Reader }

func (r *sentenceReader) word() (string, error) {
	b, err := r.br.ReadByte()
	if err != nil {
		return "", err
	}
	n, more := int(b), 0
	switch {
	case b&0x80 == 0:
	case b&0xC0 == 0x80:
		n, more = int(b&^0xC0), 1
	case b&0xE0 == 0xC0:
		n, more = int(b&^0xE0), 2
	case b&0xF0 == 0xE0:
		n, more = int(b&^0xF0), 3
	default:
		n, more = 0, 4
	}
	for i := 0; i < more; i++ {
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

func (r *sentenceReader) read() (*proto.Sentence, error) {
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

// dialAPIServer returns a client connected to s.
func dialAPIServer(t *testing.T, s *apiServer, cfg clientConfig) *client {
	t.Helper()
	cfg.address, cfg.username, cfg.comment = s.addr(), "u", "test"
	cl := newClient(cfg, zap.NewNop())
	if err := cl.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

// The watchdog's rule, on its own: the allowance runs from the later of the
// command's start and the last data from the router, and limit ends the
// command whatever arrives.
func TestCmdWatchdogRemaining(t *testing.T) {
	const idle, limit = 2 * time.Second, 10 * time.Second
	sec := func(f float64) int64 { return int64(f * float64(time.Second)) }
	const start = 100 // seconds on the watchdog's clock
	for _, tc := range []struct {
		name     string
		lastRead float64 // 0: nothing received on this connection yet
		now      float64
		want     time.Duration
		err      error
		lent     time.Duration // a longer allowance of another command in flight
	}{
		{"quiet connection, allowance left", 0, start + 1.5, 500 * time.Millisecond, nil, 0},
		{"quiet connection, allowance over", 0, start + 2, 0, errRouterSilent, 0},
		{"data before the command does not count", start - 0.1, start + 2, 0, errRouterSilent, 0},
		{"data after the start extends the allowance", start + 1.9, start + 2, 1900 * time.Millisecond, nil, 0},
		{"queued for many allowances while replies keep coming", start + 7.5, start + 8, 1500 * time.Millisecond, nil, 0},
		{"the router went quiet after answering others", start + 5, start + 7, 0, errRouterSilent, 0},
		{"never more than what is left of the limit", start + 9.5, start + 9.6, 400 * time.Millisecond, nil, 0},
		{"the limit ends it even while data arrives", start + 9.99, start + 10, 0, errCommandOverdue, 0},
		{"a timer that is a little early does not spin", start + 1, start + 2.9999999, time.Millisecond, nil, 0},
		// Behind a command that may take 6 s: its allowance applies.
		{"silent behind a slow command", 0, start + 2, 4 * time.Second, nil, 6 * time.Second},
		{"silent for the slow command's whole allowance", 0, start + 6, 0, errRouterSilent, 6 * time.Second},
		{"data, then silent behind a slow command", start + 1, start + 6.5, 500 * time.Millisecond, nil, 6 * time.Second},
		{"the limit still ends it behind a slow command", start + 5, start + 10, 0, errCommandOverdue, 6 * time.Second},
	} {
		lastRead := new(atomic.Int64)
		lastRead.Store(sec(tc.lastRead))
		w := &cmdWatchdog{lastRead: lastRead, idle: idle, limit: limit, start: sec(start)}
		got, err := w.remaining(sec(tc.now), max(idle, tc.lent))
		if got != tc.want || err != tc.err {
			t.Errorf("%s: remaining=%v err=%v, want %v, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
	for _, err := range []error{errRouterSilent, errCommandOverdue} {
		if !errors.Is(err, context.DeadlineExceeded) || isTrap(err) {
			t.Errorf("%v: not a deadline error", err)
		}
	}
}

// Review finding 1 at the level of the client: commands that queue behind
// each other on the router for longer than timeout are not a dead router.
// Every one of them is answered and the connection stays.
func TestCommandsQueuedPastTimeoutKeepConnection(t *testing.T) {
	const (
		commit  = 10 * time.Millisecond
		timeout = 300 * time.Millisecond
		burst   = 80 // the last add is answered after about 800 ms
	)
	s := newAPIServer(t, commit)
	cl := dialAPIServer(t, s, clientConfig{timeout: timeout})

	errs := make(chan error, burst)
	start := time.Now()
	for i := 0; i < burst; i++ {
		go func(i int) {
			_, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 1, 0, byte(i)}), 32), gwA)
			errs <- err
		}(i)
	}
	for i := 0; i < burst; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("add failed: %v", err)
		}
	}
	if took := time.Since(start); took < 2*timeout {
		t.Fatalf("the burst took %v: it did not queue past the timeout %v, the test proves nothing", took, timeout)
	}
	if conns, adds, routes := s.state(); conns != 1 || adds != burst || routes != burst || !cl.Connected() {
		t.Fatalf("conns=%d adds=%d routes=%d connected=%v", conns, adds, routes, cl.Connected())
	}
}

// The other half of the rule: once the router stops sending, a command is
// given up timeout after the last data, not later, even if it had been kept
// waiting behind others before.
func TestCommandGivenUpTimeoutAfterLastData(t *testing.T) {
	const timeout = 200 * time.Millisecond
	s := newAPIServer(t, 0)
	s.set(func() { s.silent["/hang"] = true })
	cl := dialAPIServer(t, s, clientConfig{timeout: timeout})

	hung := make(chan error, 1)
	start := time.Now()
	go func() { _, err := cl.run("/hang"); hung <- err }()
	// The router goes on answering other commands for three timeouts.
	var lastPing time.Time // when the last ping was issued; its reply came later
	for time.Since(start) < 3*timeout {
		lastPing = time.Now()
		if _, err := cl.run("/ping"); err != nil {
			t.Fatalf("ping: %v", err)
		}
		time.Sleep(timeout / 20)
	}
	select {
	case err := <-hung:
		t.Fatalf("command given up after %v with %v while the router was answering", time.Since(start), err)
	default:
	}
	select {
	case err := <-hung:
		if err != errRouterSilent {
			t.Fatalf("err=%v, want %v", err, errRouterSilent)
		}
		if quiet := time.Since(lastPing); quiet < timeout {
			t.Fatalf("given up %v after the last ping was issued, timeout is %v", quiet, timeout)
		}
	case <-time.After(10 * timeout):
		t.Fatal("command never given up after the router went quiet")
	}
	if cl.Connected() {
		t.Fatal("connection of a silent router still reported connected")
	}
}

// A reply that never comes on a connection that never goes quiet must not
// hold its caller forever: the limit ends it.
func TestCommandGivenUpAtWaitLimit(t *testing.T) {
	const timeout, limit = 200 * time.Millisecond, 600 * time.Millisecond
	s := newAPIServer(t, 0)
	s.set(func() { s.silent["/hang"] = true })
	cl := dialAPIServer(t, s, clientConfig{timeout: timeout, commandTimeout: limit})

	stop := make(chan struct{})
	pinged := make(chan struct{})
	go func() {
		defer close(pinged)
		for {
			select {
			case <-stop:
				return
			case <-time.After(timeout / 20):
			}
			if _, err := cl.run("/ping"); err != nil {
				return // the connection is closed when /hang is given up
			}
		}
	}()
	start := time.Now()
	_, err := cl.run("/hang")
	took := time.Since(start)
	close(stop)
	<-pinged
	if err != errCommandOverdue {
		t.Fatalf("err=%v after %v, want %v", err, took, errCommandOverdue)
	}
	if took < limit || took > 5*limit {
		t.Fatalf("given up after %v, limit is %v", took, limit)
	}
}

// A remove of many routes takes the router longer than timeout and it sends
// nothing meanwhile. Commands issued behind it are behind that remove, not
// behind a dead router: the remove's allowance grows with the routes it
// names and applies to everything in flight with it. Once it is done the
// short allowance is back.
func TestCommandsBehindSlowRemoveKeepConnection(t *testing.T) {
	const timeout = 150 * time.Millisecond
	s := newAPIServer(t, 0)
	s.set(func() { s.removeTime = 4 * timeout }) // one remove command, whatever it names
	cl := dialAPIServer(t, s, clientConfig{timeout: timeout})

	// n routes get n times remove_timeout_per_route, never less than timeout.
	def := &client{cfg: clientConfig{timeout: 2 * time.Second}}
	for n, want := range map[int]time.Duration{1: 2 * time.Second, 10: 2 * time.Second, 11: 2200 * time.Millisecond, removeBatch: 12800 * time.Millisecond} {
		if got := def.removeAllowance(n); got != want {
			t.Fatalf("remove of %d routes gets %v with the defaults, want %v", n, got, want)
		}
	}
	slow := &client{cfg: clientConfig{timeout: 2 * time.Second, removeTimePerRoute: time.Second}}
	if got := slow.removeAllowance(64); got != 64*time.Second {
		t.Fatalf("remove of 64 routes gets %v with remove_timeout_per_route 1s", got)
	}

	ids := make([]uint32, removeBatch) // as many as one eviction removes
	for i := range ids {
		id, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 8, 1, byte(i)}), 32), gwA)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	rmC := make(chan error, 1)
	go func() { rmC <- cl.RemoveRoutes(ids) }()
	time.Sleep(timeout / 3) // the remove is with the router
	start := time.Now()
	if _, err := cl.AddRoute(netip.MustParsePrefix("10.8.0.1/32"), gwA); err != nil {
		t.Fatalf("add behind the remove: %v", err)
	}
	if took := time.Since(start); took < 2*timeout {
		t.Fatalf("the add was answered after %v: it did not wait behind the remove past the timeout %v, the test proves nothing", took, timeout)
	}
	if err := <-rmC; err != nil {
		t.Fatalf("remove: %v", err)
	}
	if conns, _, _ := s.state(); conns != 1 || !cl.Connected() {
		t.Fatalf("conns=%d connected=%v", conns, cl.Connected())
	}
	if d := cl.longestAllowance(); d != 0 {
		t.Fatalf("allowance %v still lent after the remove returned", d)
	}

	// Nothing slow in flight any more: silence counts after timeout again.
	s.set(func() { s.silent["/hang"] = true })
	start = time.Now()
	if _, err := cl.run("/hang"); err != errRouterSilent {
		t.Fatalf("err=%v", err)
	}
	if took := time.Since(start); took > 10*timeout {
		t.Fatalf("silence noticed after %v, timeout is %v", took, timeout)
	}
}

// A removal of many routes goes to the router as commands of at most
// removeBatch routes, so that it answers every second or two instead of
// staying silent for the whole removal.
func TestRemoveRoutesInSmallCommands(t *testing.T) {
	s := newAPIServer(t, 0)
	cl := dialAPIServer(t, s, clientConfig{timeout: time.Second})
	var ids []uint32
	for i := 0; i < 3*removeBatch+8; i++ {
		id, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 9, byte(i >> 8), byte(i)}), 32), gwA)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := cl.RemoveRoutes(ids); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	s.set(func() { sizes = append(sizes, s.removeSizes...) })
	if want := []int{removeBatch, removeBatch, removeBatch, 8}; fmt.Sprint(sizes) != fmt.Sprint(want) {
		t.Fatalf("remove commands named %v routes, want %v", sizes, want)
	}
	if _, _, routes := s.state(); routes != 0 {
		t.Fatalf("%d routes left", routes)
	}
}

// RouterOS ends a remove command at the first id that does not exist and
// leaves the ids after it alone. One route deleted behind our back must not
// keep the rest of its command on the router, and must not count as a
// failure: it is gone, which is what was asked for.
func TestRemoveRoutesWithOneAlreadyGone(t *testing.T) {
	s := newAPIServer(t, 0)
	cl := dialAPIServer(t, s, clientConfig{timeout: time.Second})
	var ids []uint32
	for i := 0; i < removeBatch+10; i++ {
		id, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 9, 2, byte(i)}), 32), gwA)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// Two routes are deleted by somebody else: one inside the first
	// command, one that is a command of its own at the very end.
	s.set(func() {
		delete(s.routes, ids[5])
		delete(s.routes, ids[len(ids)-1])
	})
	gone := ids[len(ids)-1]
	if err := cl.RemoveRoutes(ids[:len(ids)-1]); err != nil {
		t.Fatalf("remove with a route already gone: %v", err)
	}
	if _, _, routes := s.state(); routes != 0 {
		t.Fatalf("%d routes left on the router behind the missing one", routes)
	}
	if err := cl.RemoveRoutes([]uint32{gone}); err != nil {
		t.Fatalf("remove of a single route that is already gone: %v", err)
	}
	if !cl.Connected() {
		t.Fatal("a trap closed the connection")
	}
	// Any other refusal is still an error.
	s.set(func() { s.trap["/ip/route/remove"] = "not enough permissions (9)" })
	if err := cl.RemoveRoutes([]uint32{1, 2}); !isTrap(err) || isNotFoundTrap(err) {
		t.Fatalf("err=%v, want the router's trap", err)
	}
}

// Review finding 3: when this side closes the connection, go-routeros ends
// the commands in flight without an error and with whatever part of the
// reply had arrived. None of them may be taken for answered: a list cut
// short is not the list, and a set or remove that got no reply was not
// confirmed.
func TestLocalCloseFailsCommandsInFlight(t *testing.T) {
	s := newAPIServer(t, 0)
	cl := dialAPIServer(t, s, clientConfig{timeout: 5 * time.Second})
	for i := 0; i < 10; i++ {
		if _, err := cl.AddRoute(netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 3, 0, byte(i)}), 32), gwA); err != nil {
			t.Fatal(err)
		}
	}
	s.set(func() {
		s.listRows = 3 // the list stalls after 3 of 10 rows
		s.silent["/ip/route/remove"] = true
		s.silent["/ip/route/set"] = true
	})

	type listed struct {
		routes []remoteRoute
		err    error
	}
	listC := make(chan listed, 1)
	rmC := make(chan error, 1)
	setC := make(chan error, 1)
	go func() { rs, err := cl.ListRoutes(); listC <- listed{rs, err} }()
	go func() { rmC <- cl.RemoveRoutes([]uint32{1, 2, 3}) }()
	go func() { setC <- cl.SetRoute(4, gwB) }()
	time.Sleep(100 * time.Millisecond) // all three are with the router
	// Another command fails with an error that is not a trap, which makes
	// the client close the connection under the three.
	if _, err := cl.run("/fatal"); err == nil || isTrap(err) {
		t.Fatalf("/fatal: %v", err)
	}

	deadline := time.After(3 * time.Second) // long before any of their own allowances
	for _, c := range []struct {
		name string
		err  func() error
	}{
		{"ListRoutes", func() error {
			l := <-listC
			if l.err == nil || len(l.routes) != 0 {
				return fmt.Errorf("returned %d routes and err=%v for a list cut short after 3 of 10", len(l.routes), l.err)
			}
			return nil
		}},
		{"RemoveRoutes", func() error {
			if err := <-rmC; err == nil {
				return errors.New("reported success, nothing was removed")
			}
			return nil
		}},
		{"SetRoute", func() error {
			if err := <-setC; err == nil {
				return errors.New("reported success, nothing was set")
			}
			return nil
		}},
	} {
		done := make(chan error, 1)
		go func() { done <- c.err() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		case <-deadline:
			t.Fatalf("%s did not return when the connection was closed", c.name)
		}
	}
	if _, _, routes := s.state(); routes != 10 {
		t.Fatalf("router has %d routes, the test expects it untouched", routes)
	}
	if cl.Connected() {
		t.Fatal("still connected after an error that is not a trap")
	}
}

// What the router refuses is the answer to that command and nothing more:
// the error is the trap, and the connection stays for the next command.
func TestTrapKeepsConnection(t *testing.T) {
	s := newAPIServer(t, 0)
	s.set(func() { s.trap["/ip/route/set"] = "no such item" })
	cl := dialAPIServer(t, s, clientConfig{timeout: time.Second})

	err := cl.SetRoute(7, gwB)
	if !isTrap(err) || !isNotFoundTrap(err) {
		t.Fatalf("err=%v, want the router's trap", err)
	}
	if !cl.Connected() {
		t.Fatal("a trap closed the connection")
	}
	if _, err := cl.AddRoute(netip.MustParsePrefix("10.5.0.1/32"), gwA); err != nil {
		t.Fatalf("command after a trap: %v", err)
	}
	if conns, _, routes := s.state(); conns != 1 || routes != 1 {
		t.Fatalf("conns=%d routes=%d", conns, routes)
	}
	_ = cl.Close()
	if _, err := cl.AddRoute(netip.MustParsePrefix("10.5.0.2/32"), gwA); err != errNotConnected {
		t.Fatalf("command after Close: %v", err)
	}
}

// The same for Close: commands in flight at shutdown end with an error.
func TestCloseFailsCommandsInFlight(t *testing.T) {
	s := newAPIServer(t, 0)
	s.set(func() { s.silent["/ip/route/set"] = true })
	cl := dialAPIServer(t, s, clientConfig{timeout: 5 * time.Second})
	setC := make(chan error, 1)
	go func() { setC <- cl.SetRoute(1, gwB) }()
	time.Sleep(50 * time.Millisecond) // let the command reach the router
	_ = cl.Close()
	select {
	case err := <-setC:
		if err == nil {
			t.Fatal("set in flight at Close reported success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("set in flight did not return at Close")
	}
}

func TestPatchedAsyncHandlesImmediateReplies(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()

	c, err := ros.NewClient(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)
	defer func() {
		asyncCancel()
		_ = c.Close()
		<-errC
	}()

	const requests = 500
	serverErr := make(chan error, 1)
	go func() {
		reader := proto.NewReader(serverConn)
		writer := proto.NewWriter(serverConn)
		for i := 0; i < requests; i++ {
			s, err := reader.ReadSentence()
			if err != nil {
				serverErr <- err
				return
			}
			writer.BeginSentence()
			writer.WriteWord("!done")
			writer.WriteWord(".tag=" + s.Tag)
			if err := writer.EndSentence(); err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()

	for i := 0; i < requests; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		reply, err := c.RunArgsContext(ctx, []string{"/test"})
		cancel()
		if err != nil || reply.Done == nil {
			t.Fatalf("request %d: reply=%v err=%v", i, reply, err)
		}
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestCommandTimeoutInvalidatesGeneration(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	c, err := ros.NewClient(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)

	cl := newClient(clientConfig{
		address: "127.0.0.1:1",
		timeout: 20 * time.Millisecond,
	}, zap.NewNop())
	cl.mu.Lock()
	cl.c = c
	cl.cancel = asyncCancel
	cl.gen = 1
	cl.connected.Store(true)
	cl.wg.Add(1)
	cl.mu.Unlock()
	go cl.watch(1, c, asyncCancel, errC)

	read := make(chan struct{})
	go func() {
		reader := proto.NewReader(serverConn)
		_, _ = reader.ReadSentence()
		close(read)
		// Deliberately never send a reply.
	}()

	_, err = cl.run("/hang")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run error=%v, want deadline exceeded", err)
	}
	<-read
	if cl.Connected() {
		t.Fatal("timed-out connection still reported connected")
	}
	if err := cl.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCommandTimeoutCoversBlockedSendAndQueuedWriter(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close() // the peer deliberately never reads
	c, err := ros.NewClient(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)

	cl := newClient(clientConfig{
		address: "127.0.0.1:1",
		timeout: 20 * time.Millisecond,
	}, zap.NewNop())
	cl.mu.Lock()
	cl.c = c
	cl.cancel = asyncCancel
	cl.gen = 1
	cl.connected.Store(true)
	cl.wg.Add(1)
	cl.mu.Unlock()
	go cl.watch(1, c, asyncCancel, errC)

	start := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := cl.run("/blocked-send")
			done <- err
		}()
	}
	close(start)
	for i := range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("command %d unexpectedly succeeded", i+1)
			}
		case <-time.After(time.Second):
			t.Fatalf("command %d remained blocked past its deadline", i+1)
		}
	}
	if cl.Connected() {
		t.Fatal("send-timeout connection still reported connected")
	}
	if err := cl.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPatchedRequestCancellationKeepsSharedReader(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	c, err := ros.NewClient(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)
	defer func() {
		asyncCancel()
		_ = c.Close()
		<-errC
	}()

	firstRead := make(chan struct{})
	serverErr := make(chan error, 1)
	go func() {
		reader := proto.NewReader(serverConn)
		writer := proto.NewWriter(serverConn)
		if _, err := reader.ReadSentence(); err != nil {
			serverErr <- err
			return
		}
		close(firstRead) // deliberately leave the first request unanswered
		second, err := reader.ReadSentence()
		if err != nil {
			serverErr <- err
			return
		}
		writer.BeginSentence()
		writer.WriteWord("!done")
		writer.WriteWord(".tag=" + second.Tag)
		serverErr <- writer.EndSentence()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	_, err = c.RunArgsContext(ctx, []string{"/first"})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first request error=%v", err)
	}
	<-firstRead

	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	reply, err := c.RunArgsContext(ctx, []string{"/second"})
	cancel()
	if err != nil || reply.Done == nil {
		t.Fatalf("second request: reply=%v err=%v", reply, err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestPatchedAsyncEndedDoesNotLockWriter(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	c, err := ros.NewClient(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)
	asyncCancel()
	<-errC // tags is now nil

	for i := 0; i < 2; i++ {
		done := make(chan error, 1)
		go func() {
			_, err := c.RunArgsContext(context.Background(), []string{"/after-end"})
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("command after async end unexpectedly succeeded")
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("command %d blocked on a leaked writer lock", i+1)
		}
	}
	_ = c.Close()
}
