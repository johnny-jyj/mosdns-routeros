package routeros

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ros "github.com/go-routeros/routeros/v3"
	"github.com/go-routeros/routeros/v3/proto"
	"go.uber.org/zap"
)

// errNotConnected is returned by every command while the API connection is down.
var errNotConnected = errors.New("routeros: not connected")

// errConnClosed is returned for a command that was still waiting for its
// reply when this side closed the connection (the watchdog of another
// command, an error on another command, or Close). go-routeros ends such a
// command without an error and with whatever part of the reply had arrived;
// that is not a reply.
var errConnClosed = errors.New("routeros: connection closed before the command was answered")

// The two ways the watchdog gives a command up, see cmdWatchdog. Both are a
// context.DeadlineExceeded for errors.Is.
var (
	errRouterSilent   = fmt.Errorf("routeros: command timed out, the router sent nothing: %w", context.DeadlineExceeded)
	errCommandOverdue = fmt.Errorf("routeros: command timed out, not answered while the router answered others: %w", context.DeadlineExceeded)
)

// defaultCommandTimeout is command_timeout when the configuration does not
// set it: the longest a command may stay unanswered while the router keeps
// answering others. It is a backstop only: a reply that never comes on a
// connection that never goes quiet would otherwise hold its caller, and with
// it Flush and Close, forever.
//
// The value is a compromise. Waiting behind other commands is normal and
// should not reach it: at the 22 ms a route takes on a CRS504, 10 minutes
// allow for about 27000 commands ahead. The adds in flight can number up to
// max_routes (40000 by default, about 15 minutes), so a burst that fills
// more than two thirds of the default pool at once still gets here, and is
// then handled like a dead connection: reconnect and reconcile. A larger
// value would cover that too, at the price of holding Flush and Close that
// much longer if a reply is ever really lost.
const defaultCommandTimeout = 10 * time.Minute

// defaultRemoveTimePerRoute is remove_timeout_per_route when the
// configuration does not set it: what a remove command is allowed per route
// it names before the router's silence counts as a dead connection.
// RouterOS takes about 23 ms per route (200 routes in 4.6 s on a CRS504)
// and sends nothing until the whole command is done, so the allowance has
// to grow with the command. See removeAllowance.
const defaultRemoveTimePerRoute = 200 * time.Millisecond

// monoBase anchors monoNow. time.Since reads the monotonic clock, so the
// watchdog is not affected by a step of the wall clock.
var monoBase = time.Now()

func monoNow() int64 { return int64(time.Since(monoBase)) }

// activityConn notes when the router last sent anything on the connection.
type activityConn struct {
	net.Conn
	lastRead *atomic.Int64 // monoNow of the last read that returned data
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastRead.Store(monoNow())
	}
	return n, err
}

// remoteRoute is one /ip/route entry owned by this plugin (matched by comment).
type remoteRoute struct {
	id       uint32
	dst      netip.Prefix
	gw       netip.Addr
	table    string
	distance int
}

// backend is the RouterOS side as seen by the pool. It is an interface so the
// pool can be unit-tested with a fake.
type backend interface {
	Connected() bool
	AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error)
	SetRoute(id uint32, gw netip.Addr) error
	RemoveRoutes(ids []uint32) error
	ListRoutes() ([]remoteRoute, error)
}

type clientConfig struct {
	address            string
	username           string
	password           string
	useTLS             bool
	insecureSkipVerify bool
	timeout            time.Duration // dial + login; how long the router may stay silent under a command
	comment            string
	routingTable       string
	distance           int
	commandTimeout     time.Duration // longest a command may stay unanswered at all; zero means defaultCommandTimeout
	removeTimePerRoute time.Duration // silence a remove is allowed per route; zero means defaultRemoveTimePerRoute
}

// client wraps one persistent go-routeros connection in Async mode and
// reconnects with exponential backoff when the read loop reports an error.
type client struct {
	cfg    clientConfig
	logger *zap.Logger

	mu        sync.Mutex // guards c, cancel, lastRead and generation
	c         *ros.Client
	cancel    context.CancelFunc
	lastRead  *atomic.Int64 // of the connection c runs on, see activityConn
	gen       uint64        // incremented on every (re)connect
	connected atomic.Bool
	// slow holds the silence allowance of every command in flight whose
	// allowance is longer than cfg.timeout (list, and remove of more than a
	// few routes). See cmdWatchdog.
	slowMu  sync.Mutex
	slow    []time.Duration
	closed  atomic.Bool
	closeCh chan struct{}
	wg      sync.WaitGroup

	// onReconnect is invoked (in its own goroutine) after every successful
	// reconnect; the first connect does not trigger it.
	onReconnect func()
}

func newClient(cfg clientConfig, logger *zap.Logger) *client {
	return &client{cfg: cfg, logger: logger, closeCh: make(chan struct{})}
}

// Connect dials, logs in and switches the connection to async mode. A login
// rejection is returned as a *ros.DeviceError so the caller can fail fast; a
// network error is returned as-is so the caller may decide to retry later.
func (cl *client) Connect() error {
	d := net.Dialer{Timeout: cl.cfg.timeout, KeepAlive: 10 * time.Second}
	conn, err := d.Dial("tcp", cl.cfg.address)
	if err != nil {
		return err
	}
	if cl.cfg.useTLS {
		host, _, _ := net.SplitHostPort(cl.cfg.address)
		conn = tls.Client(conn, &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: cl.cfg.insecureSkipVerify, //nolint:gosec
		})
	}
	// Login runs in sync mode; bound it with a deadline so a silent peer cannot
	// hang startup forever.
	_ = conn.SetDeadline(time.Now().Add(cl.cfg.timeout))
	lastRead := new(atomic.Int64)
	c, err := ros.NewClient(&activityConn{Conn: conn, lastRead: lastRead})
	if err != nil {
		_ = conn.Close()
		return err
	}
	c.SetLogHandler(zapSlogHandler{l: cl.logger.Named("go-routeros")})
	if err := c.Login(cl.cfg.username, cl.cfg.password); err != nil {
		_ = c.Close()
		return err
	}
	_ = conn.SetDeadline(time.Time{})

	asyncCtx, asyncCancel := context.WithCancel(context.Background())
	errC := c.AsyncContext(asyncCtx)

	cl.mu.Lock()
	if cl.closed.Load() {
		// Close() raced with this connect: do not keep the new connection.
		cl.mu.Unlock()
		asyncCancel()
		_ = c.Close()
		return errNotConnected
	}
	cl.c = c
	cl.cancel = asyncCancel
	cl.lastRead = lastRead
	cl.gen++
	gen := cl.gen
	cl.connected.Store(true)
	cl.wg.Add(1)
	cl.mu.Unlock()
	go cl.watch(gen, c, asyncCancel, errC)
	return nil
}

// watch waits for the async read loop of connection gen to end and starts the
// reconnect loop unless the client is being closed.
func (cl *client) watch(gen uint64, c *ros.Client, cancel context.CancelFunc, errC <-chan error) {
	defer cl.wg.Done()
	defer cancel() // releases AsyncContext's cancellation waiter
	err, ok := <-errC
	if cl.closed.Load() {
		return
	}
	cl.mu.Lock()
	if cl.gen != gen { // a newer connection already replaced us
		cl.mu.Unlock()
		return
	}
	cl.c = nil
	cl.cancel = nil
	cl.connected.Store(false)
	cl.mu.Unlock()
	_ = c.Close()
	if !ok || err == nil {
		err = errors.New("read loop ended")
	}
	cl.logger.Warn("routeros api connection lost, reconnecting", zap.Error(err))
	cl.reconnectLoop()
}

func (cl *client) reconnectLoop() {
	backoff := time.Second
	for {
		select {
		case <-cl.closeCh:
			return
		case <-time.After(backoff):
		}
		if cl.closed.Load() {
			return
		}
		if err := cl.Connect(); err != nil {
			cl.logger.Warn("routeros reconnect failed", zap.Error(err), zap.Duration("retry_in", backoff*2))
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			continue
		}
		cl.logger.Info("routeros api reconnected")
		if cl.onReconnect != nil {
			go cl.onReconnect()
		}
		return
	}
}

// Close stops reconnecting and closes the connection.
func (cl *client) Close() error {
	if !cl.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(cl.closeCh)
	cl.mu.Lock()
	c := cl.c
	cancel := cl.cancel
	cl.c = nil
	cl.cancel = nil
	cl.connected.Store(false)
	cl.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var err error
	if c != nil {
		err = c.Close()
	}
	cl.wg.Wait()
	return err
}

func (cl *client) Connected() bool { return cl.connected.Load() }

// run executes one API sentence with the configured command timeout. The
// pinned go-routeros patch abandons only this command's tag on cancellation;
// we then invalidate this connection generation so sync can resolve whether a
// timed-out mutating command reached RouterOS.
func (cl *client) run(words ...string) (*ros.Reply, error) {
	return cl.runTimeout(cl.cfg.timeout, words...)
}

// runTimeout executes one API sentence. timeout is this command's silence
// allowance: how long the router may send nothing while it is in flight,
// see cmdWatchdog.
//
// A nil error means the router answered the command: the reply has its
// !done. Any other error than a trap closes the connection.
func (cl *client) runTimeout(timeout time.Duration, words ...string) (*ros.Reply, error) {
	cl.mu.Lock()
	c := cl.c
	gen := cl.gen
	lastRead := cl.lastRead
	cl.mu.Unlock()
	if c == nil {
		return nil, errNotConnected
	}
	if lastRead == nil {
		lastRead = new(atomic.Int64)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// RunArgsContext only observes ctx after the sentence has been written.
	// If the peer stops reading, the watchdog force-closes this exact
	// generation so a blocked Flush (and commands queued on the writer)
	// unwind.
	limit := cl.cfg.commandTimeout
	if limit <= 0 {
		limit = defaultCommandTimeout
	}
	limit = max(limit, timeout)
	if timeout > cl.cfg.timeout {
		cl.slowBegin(timeout)
		defer cl.slowEnd(timeout)
	}
	w := &cmdWatchdog{
		cl: cl, gen: gen, c: c, cancel: cancel, lastRead: lastRead,
		idle: timeout, limit: limit, start: monoNow(),
	}
	w.arm()
	r, err := c.RunArgsContext(ctx, words)
	gaveUp := w.stop()
	if err == nil {
		if r != nil && r.Done != nil {
			return r, nil
		}
		// The connection was closed on this side while the command was in
		// flight. The reply is incomplete, whatever it holds.
		err = errConnClosed
	}
	if isTrap(err) {
		return r, err
	}
	if gaveUp != nil {
		err = gaveUp
	}
	cl.invalidate(gen, c)
	return r, err
}

// slowBegin and slowEnd bracket a command whose silence allowance d is
// longer than cfg.timeout.
func (cl *client) slowBegin(d time.Duration) {
	cl.slowMu.Lock()
	cl.slow = append(cl.slow, d)
	cl.slowMu.Unlock()
}

func (cl *client) slowEnd(d time.Duration) {
	cl.slowMu.Lock()
	for i, x := range cl.slow {
		if x == d {
			cl.slow[i] = cl.slow[len(cl.slow)-1]
			cl.slow = cl.slow[:len(cl.slow)-1]
			break
		}
	}
	cl.slowMu.Unlock()
}

// longestAllowance returns the longest silence allowance among the slow
// commands in flight, or zero if there is none.
func (cl *client) longestAllowance() time.Duration {
	cl.slowMu.Lock()
	defer cl.slowMu.Unlock()
	var d time.Duration
	for _, x := range cl.slow {
		d = max(d, x)
	}
	return d
}

// cmdWatchdog gives up on one command in flight, which closes the
// connection, when the router has stopped answering.
//
// "Stopped answering" is judged by the connection, not by the command: the
// command is given up when the router has sent nothing at all for the
// silence allowance, counted from the later of the moment the command was
// issued and the last data received. RouterOS commits route changes one
// after the other, about 22 ms each on a CRS504, so of n commands issued at
// once the last is answered n times that later. Timing each from its own
// start made every burst of more than timeout/22ms new addresses look like a
// dead router and closed the connection under all of them. While replies
// keep arriving the router is alive and the command is merely queued.
//
// The silence allowance is the time the router may need for one command,
// during which it sends nothing: timeout for add, set and the diagnostics,
// more for a remove of many routes (removeAllowance) and for the list
// (bulkTimeout). What counts for a command is the longest allowance of any
// command in flight, not only its own: an add issued while the router is
// busy removing 64 evicted routes for a second and a half is behind that
// remove, not behind a dead router. So a command with a long allowance
// lends it to all the others for as long as it is in flight, and a router
// that dies meanwhile is noticed that much later.
//
// limit (command_timeout) after its start a command is given up whatever
// the connection does.
//
// A peer that stops reading is covered as before: nothing is received, the
// command is given up when the allowance is over and closing the connection
// unblocks the writer.
type cmdWatchdog struct {
	cl       *client
	gen      uint64
	c        *ros.Client
	cancel   context.CancelFunc
	lastRead *atomic.Int64
	idle     time.Duration
	limit    time.Duration
	start    int64 // monoNow when the command was issued

	mu     sync.Mutex
	timer  *time.Timer
	done   bool  // stopped, or given up
	gaveUp error // why, if given up
}

func (w *cmdWatchdog) arm() {
	w.mu.Lock()
	w.timer = time.AfterFunc(min(w.idle, w.limit), w.check)
	w.mu.Unlock()
}

// stop ends the watch. It returns the reason if the command was given up.
func (w *cmdWatchdog) stop() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.done = true
	w.timer.Stop()
	return w.gaveUp
}

// check runs when the current allowance is over: it either starts another
// one or gives the command up.
func (w *cmdWatchdog) check() {
	w.mu.Lock()
	if w.done {
		w.mu.Unlock()
		return
	}
	next, err := w.remaining(monoNow(), max(w.idle, w.cl.longestAllowance()))
	if err == nil {
		// done is false under mu, so stop has not run yet and cannot be
		// undone by this.
		w.timer.Reset(next)
		w.mu.Unlock()
		return
	}
	w.done, w.gaveUp = true, err
	w.mu.Unlock()
	w.cancel()
	w.cl.invalidate(w.gen, w.c)
}

// remaining returns how long the command may go on waiting from now, or the
// reason to give it up. allowance is the silence allowance that applies at
// this moment: the command's own or a longer one lent by a command in
// flight.
func (w *cmdWatchdog) remaining(now int64, allowance time.Duration) (time.Duration, error) {
	limit := w.start + int64(w.limit) - now
	if limit <= 0 {
		return 0, errCommandOverdue
	}
	quiet := max(w.start, w.lastRead.Load()) + int64(allowance) - now
	if quiet <= 0 {
		return 0, errRouterSilent
	}
	// Not below a millisecond: a timer that comes due a few nanoseconds
	// early must not spin.
	return max(time.Duration(min(quiet, limit)), time.Millisecond), nil
}

// invalidate closes c only if it is still the active connection generation.
// The generation's watcher owns reconnecting, so concurrent command failures
// cannot start duplicate reconnect loops.
func (cl *client) invalidate(gen uint64, c *ros.Client) {
	cl.mu.Lock()
	if cl.gen != gen || cl.c != c {
		cl.mu.Unlock()
		return
	}
	cancel := cl.cancel
	cl.c = nil
	cl.cancel = nil
	cl.connected.Store(false)
	cl.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	_ = c.Close()
}

// bulkTimeout is the silence allowance of the list command.
func (cl *client) bulkTimeout() time.Duration {
	const minBulkTimeout = 30 * time.Second
	return max(cl.cfg.timeout, minBulkTimeout)
}

// removeAllowance is the silence allowance of a remove command that names n
// routes: remove_timeout_per_route for each, but not less than timeout.
// With the defaults a full command of 64 routes (removeBatch, also the most
// one eviction removes) gets 12.8 s.
func (cl *client) removeAllowance(n int) time.Duration {
	per := cl.cfg.removeTimePerRoute
	if per <= 0 {
		per = defaultRemoveTimePerRoute
	}
	return max(cl.cfg.timeout, time.Duration(n)*per)
}

func (cl *client) AddRoute(dst netip.Prefix, gw netip.Addr) (uint32, error) {
	words := []string{
		"/ip/route/add",
		"=dst-address=" + dst.String(),
		"=gateway=" + gw.String(),
		"=comment=" + cl.cfg.comment,
	}
	if cl.cfg.routingTable != "" {
		words = append(words, "=routing-table="+cl.cfg.routingTable)
	}
	if cl.cfg.distance > 0 {
		words = append(words, "=distance="+strconv.Itoa(cl.cfg.distance))
	}
	r, err := cl.run(words...)
	if err != nil {
		return 0, err
	}
	if r.Done == nil {
		return 0, errors.New("routeros: add returned no !done")
	}
	return parseID(r.Done.Map["ret"])
}

func (cl *client) SetRoute(id uint32, gw netip.Addr) error {
	words := []string{"/ip/route/set", "=.id=" + formatID(id), "=gateway=" + gw.String()}
	if cl.cfg.distance > 0 {
		words = append(words, "=distance="+strconv.Itoa(cl.cfg.distance))
	} else {
		words = append(words, "=distance=1")
	}
	_, err := cl.run(words...)
	return err
}

// removeLogInterval is how often a removal of more than one command reports
// how far it is (a flush or the cleanup at exit takes minutes).
const removeLogInterval = 5 * time.Second

// RemoveRoutes removes ids in chunks of removeBatch per command. A route
// that is already gone is not an error: gone is what was asked for.
func (cl *client) RemoveRoutes(ids []uint32) error {
	var firstErr error
	total, removed := len(ids), 0
	lastLog := time.Now()
	for len(ids) > 0 {
		n := min(len(ids), removeBatch)
		chunk := ids[:n]
		ids = ids[n:]
		if err := cl.removeChunk(chunk); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			removed += n
		}
		if total > removeBatch && (len(ids) == 0 || time.Since(lastLog) >= removeLogInterval) {
			cl.logger.Info("routeros removing routes", zap.Int("removed", removed), zap.Int("total", total))
			lastLog = time.Now()
		}
	}
	return firstErr
}

// removeChunk removes ids with one command. If RouterOS answers that one of
// them does not exist, it has removed the ids named before that one and
// none of those after it (checked on a CRS504, RouterOS 7.23.8), and it
// does not say which one it was. The ids are then removed one by one, so
// that a single route deleted behind our back does not leave up to
// removeBatch-1 others on the router.
func (cl *client) removeChunk(ids []uint32) error {
	err := cl.removeCommand(ids)
	if !isNotFoundTrap(err) {
		return err
	}
	if len(ids) == 1 {
		return nil
	}
	var firstErr error
	for _, id := range ids {
		if err := cl.removeCommand([]uint32{id}); err != nil && !isNotFoundTrap(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (cl *client) removeCommand(ids []uint32) error {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = formatID(id)
	}
	_, err := cl.runTimeout(cl.removeAllowance(len(ids)), "/ip/route/remove", "=numbers="+strings.Join(parts, ","))
	return err
}

// ListRoutes returns every /ip/route whose comment equals ours.
func (cl *client) ListRoutes() ([]remoteRoute, error) {
	r, err := cl.runTimeout(cl.bulkTimeout(), "/ip/route/print", "?comment="+cl.cfg.comment,
		"=.proplist=.id,dst-address,gateway,routing-table,distance")
	if err != nil {
		return nil, err
	}
	out := make([]remoteRoute, 0, len(r.Re))
	for _, s := range r.Re {
		id, err := parseID(s.Map[".id"])
		if err != nil {
			cl.logger.Warn("skip route with unparsable id", zap.String("id", s.Map[".id"]))
			continue
		}
		dst, err := parseDst(s.Map["dst-address"])
		if err != nil {
			cl.logger.Warn("skip route with unparsable dst-address", zap.String("dst", s.Map["dst-address"]))
			continue
		}
		gw, err := netip.ParseAddr(s.Map["gateway"])
		if err != nil {
			// gateway can be an interface name or "a.b.c.d%iface"; not ours.
			gw = netip.Addr{}
		}
		table := s.Map["routing-table"]
		if table == "" {
			table = "main"
		}
		distance, err := strconv.Atoi(s.Map["distance"])
		if err != nil || distance <= 0 {
			distance = 1
		}
		out = append(out, remoteRoute{id: id, dst: dst, gw: gw, table: table, distance: distance})
	}
	return out, nil
}

// print runs an arbitrary print-like command and returns the !re sentences.
func (cl *client) print(words ...string) ([]*proto.Sentence, error) {
	r, err := cl.run(words...)
	if err != nil {
		return nil, err
	}
	return r.Re, nil
}

func parseID(s string) (uint32, error) {
	s = strings.TrimPrefix(s, "*")
	if s == "" {
		return 0, errors.New("routeros: empty .id")
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("routeros: bad .id %q: %w", s, err)
	}
	return uint32(v), nil
}

func formatID(id uint32) string { return "*" + strconv.FormatUint(uint64(id), 16) }

func parseDst(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func isTrap(err error) bool {
	var de *ros.DeviceError
	return errors.As(err, &de) && de.Sentence != nil && de.Sentence.Word == "!trap"
}

func isNotFoundTrap(err error) bool {
	var de *ros.DeviceError
	if !errors.As(err, &de) || de.Sentence == nil || de.Sentence.Word != "!trap" {
		return false
	}
	return strings.Contains(strings.ToLower(de.Sentence.Map["message"]), "no such item")
}

func isFatal(err error) bool {
	var de *ros.DeviceError
	return errors.As(err, &de) && de.Sentence != nil && de.Sentence.Word == "!fatal"
}

// zapSlogHandler forwards go-routeros' slog output (warn and above only) to zap.
type zapSlogHandler struct{ l *zap.Logger }

func (h zapSlogHandler) Enabled(_ context.Context, lv slog.Level) bool { return lv >= slog.LevelWarn }
func (h zapSlogHandler) Handle(_ context.Context, r slog.Record) error {
	fields := make([]zap.Field, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		fields = append(fields, zap.Any(a.Key, a.Value.Any()))
		return true
	})
	if r.Level >= slog.LevelError {
		h.l.Error(r.Message, fields...)
	} else {
		h.l.Warn(r.Message, fields...)
	}
	return nil
}
func (h zapSlogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h zapSlogHandler) WithGroup(_ string) slog.Handler      { return h }
