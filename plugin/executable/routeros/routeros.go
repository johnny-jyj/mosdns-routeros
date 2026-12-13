// Package routeros implements the `routeros` executable plugin: every IPv4
// address in the DNS answer is installed on a MikroTik RouterOS device as a
// /32 static route (via the binary API) so that a L3HW-capable switch forwards
// traffic to that destination through the configured gateway.
package routeros

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/IrineSistiana/mosdns/v5/coremain"
	"github.com/IrineSistiana/mosdns/v5/pkg/query_context"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence"
	"github.com/go-chi/chi/v5"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

const PluginType = "routeros"

const (
	// defaultHWDelay is hw_delay when the configuration does not set it: how
	// long a wait:true response is held after the router confirmed the last
	// route it needs, so that the switch chip has the /32 before the client
	// connects (see pool.holdFlight).
	//
	// Measured on a CRS504-4XQ (RouterOS 7.23.8, Marvell 98DX4310), with
	// hw_delay 0, as the time from the release of an answer by this plugin
	// to the first packet that the switch forwards by the new route:
	//
	//   - one new name at a time: median 15 ms, p99 59 ms, largest 77 ms
	//     (3100 answers);
	//   - 25 new names at once, 3 s apart: largest 98 ms (280 bursts).
	//
	// 100 ms covers both, the second one barely. It does not cover bursts
	// that follow each other without a pause for minutes: about 1 in 80 of
	// those has an answer that needs more, up to 147 ms. The README has the
	// numbers and what smaller and larger values leave uncovered.
	defaultHWDelay = 100 * time.Millisecond

	// mosdnsQueryTimeout is the time mosdns gives a query, from its arrival
	// to its reply (defaultQueryTimeout in pkg/server_handler, not exported
	// and not configurable). A hw_delay that is not less than this could
	// never be waited out, so it is rejected when the configuration is loaded.
	mosdnsQueryTimeout = 5 * time.Second

	// defaultTimeout is timeout when the configuration does not set it: how
	// long the router gets to accept a connection, to log in, and to send
	// anything at all while a command is waiting for its reply.
	defaultTimeout = 2 * time.Second

	// defaultWaitTimeout is wait_timeout when the configuration does not
	// set it: how long a wait:true response waits for the router to confirm
	// its routes. It concerns the DNS client only and is deliberately not
	// derived from timeout: what a client should wait for an answer and
	// when a router counts as dead are different questions.
	defaultWaitTimeout = 2 * time.Second
)

// timing is what Init derives from timeout, wait_timeout, hw_delay and wait.
type timing struct {
	// timeout is the router's side: dial, login, and the silence after
	// which the API connection is given up (client.runTimeout).
	// commandTimeout is the backstop for a command that is never answered
	// while others are; it is not less than timeout.
	// removeTimePerRoute is what a remove command is allowed per route.
	timeout            time.Duration
	commandTimeout     time.Duration
	removeTimePerRoute time.Duration
	// waitTimeout and hwDelay are the DNS client's side: a wait:true
	// response is held for at most waitTimeout + hwDelay. hwDelay is zero
	// unless wait (effectiveHWDelay).
	waitTimeout time.Duration
	hwDelay     time.Duration
}

// parseTiming validates the durations of the configuration. The warnings are
// for the log; none of them stops the plugin.
func parseTiming(a *Args, wait bool) (t timing, warnings []string, err error) {
	t.timeout = defaultTimeout
	if a.Timeout != "" {
		d, err := time.ParseDuration(a.Timeout)
		if err != nil || d <= 0 {
			return t, nil, fmt.Errorf("invalid timeout %q", a.Timeout)
		}
		t.timeout = d
	}
	t.commandTimeout = defaultCommandTimeout
	if a.CommandTimeout != "" {
		d, err := time.ParseDuration(a.CommandTimeout)
		if err != nil || d <= 0 {
			return t, nil, fmt.Errorf("invalid command_timeout %q", a.CommandTimeout)
		}
		t.commandTimeout = d
	}
	if t.commandTimeout < t.timeout {
		// It includes the time a command spends behind others, so it cannot
		// be shorter than what a single command is allowed.
		return t, nil, fmt.Errorf("command_timeout %s must not be less than timeout %s", t.commandTimeout, t.timeout)
	}
	t.removeTimePerRoute = defaultRemoveTimePerRoute
	if a.RemoveTimeoutPerRoute != "" {
		d, err := time.ParseDuration(a.RemoveTimeoutPerRoute)
		if err != nil || d <= 0 {
			return t, nil, fmt.Errorf("invalid remove_timeout_per_route %q", a.RemoveTimeoutPerRoute)
		}
		t.removeTimePerRoute = d
	}
	if t.waitTimeout, err = parseWaitTimeout(a.WaitTimeout); err != nil {
		return t, nil, err
	}
	configuredHWDelay, err := parseHWDelay(a.HWDelay)
	if err != nil {
		return t, nil, err
	}
	t.hwDelay = effectiveHWDelay(configuredHWDelay, wait)

	if !wait {
		if a.HWDelay != "" && configuredHWDelay != 0 {
			warnings = append(warnings, fmt.Sprintf("hw_delay %s is ignored with wait: false: no response is held", configuredHWDelay))
		}
		if a.WaitTimeout != "" {
			warnings = append(warnings, fmt.Sprintf("wait_timeout %s is ignored with wait: false: no response is held", t.waitTimeout))
		}
		return t, warnings, nil
	}
	if hold := t.waitTimeout + t.hwDelay; hold >= mosdnsQueryTimeout {
		return t, nil, fmt.Errorf("wait_timeout %s + hw_delay %s must be less than %s, the time mosdns gives a query",
			t.waitTimeout, t.hwDelay, mosdnsQueryTimeout)
	}
	if a.Timeout != "" && a.WaitTimeout == "" && t.timeout != t.waitTimeout {
		// Up to the version that introduced wait_timeout, timeout limited
		// the hold as well. Whoever changed it may have meant that.
		warnings = append(warnings, fmt.Sprintf(
			"timeout %s no longer limits how long a response waits for its routes: that is wait_timeout, %s by default. Set wait_timeout to choose the limit (and to silence this)",
			t.timeout, t.waitTimeout))
	}
	return t, warnings, nil
}

// parseWaitTimeout parses the wait_timeout argument. Empty means the
// default. The limit can never be reached if it is not less than the time
// mosdns gives a query, so such a value is rejected, as for hw_delay.
func parseWaitTimeout(s string) (time.Duration, error) {
	if s == "" {
		return defaultWaitTimeout, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid wait_timeout %q: %w", s, err)
	}
	if d <= 0 || d >= mosdnsQueryTimeout {
		return 0, fmt.Errorf("invalid wait_timeout %q: must be greater than 0 and less than %s", s, mosdnsQueryTimeout)
	}
	return d, nil
}

// parseHWDelay parses the hw_delay argument. Empty means the default; "0"
// turns the hold off.
func parseHWDelay(s string) (time.Duration, error) {
	if s == "" {
		return defaultHWDelay, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid hw_delay %q: %w", s, err)
	}
	if d < 0 || d >= mosdnsQueryTimeout {
		return 0, fmt.Errorf("invalid hw_delay %q: must be at least 0 and less than %s", s, mosdnsQueryTimeout)
	}
	return d, nil
}

// defaultExclude is exclude when the configuration does not have the
// option: the private networks of RFC 1918. An answer in them is a host on
// somebody's LAN (a split-horizon name, a DNS rebinding attempt), and a /32
// for it through the gateway would take the traffic for that host away from
// the directly connected network. Whoever does want such routes writes the
// option, with an empty list to exclude nothing.
var defaultExclude = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

// parseExclude parses the exclude argument: IPv4 addresses and CIDRs. IPv6
// entries are skipped, as in static: the plugin writes no IPv6 routes. A
// nil list is an option that was not written and means defaultExclude; an
// empty one excludes nothing.
func parseExclude(logger *zap.Logger, entries []string) ([]netip.Prefix, error) {
	if entries == nil {
		entries = defaultExclude
	}
	var out []netip.Prefix
	skipped := 0
	for i, s := range entries {
		p, v6, err := parsePrefix(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("exclude[%d] %q: %w", i, s, err)
		}
		if v6 {
			skipped++
			continue
		}
		out = append(out, p)
	}
	if skipped > 0 {
		logger.Warn("skipped IPv6 entries in exclude (IPv4 only)", zap.Int("count", skipped))
	}
	return out, nil
}

// effectiveHWDelay is the hold the pool applies for a configured hw_delay.
// wait:false answers before its routes are written and holds no response, so
// there is nothing for the delay to protect; it would only make the single
// worker that writes the routes hw_delay slower per route.
func effectiveHWDelay(configured time.Duration, wait bool) time.Duration {
	if !wait {
		return 0
	}
	return configured
}

func init() {
	coremain.RegNewPluginFunc(PluginType, Init, func() any { return new(Args) })
	sequence.MustRegExecQuickSetup(PluginType, func(_ sequence.BQ, _ string) (any, error) {
		return nil, fmt.Errorf("%s must be referenced as a configured plugin via $tag", PluginType)
	})
}

type StaticGroup struct {
	Gateway string   `yaml:"gateway"`
	IPs     []string `yaml:"ips"`
	Files   []string `yaml:"files"`
}

type Args struct {
	// connection
	Address            string `yaml:"address"`
	Username           string `yaml:"username"`
	Password           string `yaml:"password"`
	TLS                bool   `yaml:"tls"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	Timeout            string `yaml:"timeout"` // the router's side: dial, login, and how long it may stay silent under a command before the connection is given up. Default 2s
	// CommandTimeout is the longest one command may wait for its reply,
	// queueing behind others included, before the connection is given up
	// although the router is still answering. A backstop; default 10m.
	CommandTimeout string `yaml:"command_timeout"`
	// RemoveTimeoutPerRoute is how long the router may take per route of a
	// remove command, during which it sends nothing. A command that removes
	// n routes is allowed n times this. Default 200ms.
	RemoveTimeoutPerRoute string `yaml:"remove_timeout_per_route"`

	// route attributes
	Gateway      string `yaml:"gateway"`
	Comment      string `yaml:"comment"` // default "mosdns:<plugin-tag>"
	RoutingTable string `yaml:"routing_table"`
	Distance     int    `yaml:"distance"`

	// dynamic pool
	MaxRoutes int      `yaml:"max_routes"` // default 40000
	Exclude   []string `yaml:"exclude"`    // IPv4 addresses / CIDRs: answers in them get no route. Default: the RFC 1918 networks; [] for none
	Conflict  string   `yaml:"conflict"`   // keep (default) | replace
	Wait      *bool    `yaml:"wait"`       // default true
	// The DNS client's side, wait mode only: a response waits at most
	// wait_timeout for the router to confirm its routes (default 2s), and
	// is held hw_delay after the last one was confirmed (default 100ms, 0
	// disables). Together they must stay below mosdns's 5s per query.
	WaitTimeout string `yaml:"wait_timeout"`
	HWDelay     string `yaml:"hw_delay"`
	OnExit      string `yaml:"on_exit"`   // clean (default) | keep
	OnStart     string `yaml:"on_start"`  // adopt (default) | clean
	APIToken    string `yaml:"api_token"` // optional bearer token; otherwise API is loopback-only

	Static []StaticGroup `yaml:"static"`
}

// RouterOS is the plugin instance.
type RouterOS struct {
	logger *zap.Logger
	cl     *client
	pool   *pool
	defGw  uint8
	wait   bool
	// waitTimeout + hwDelay is the longest a wait:true response is held.
	// The router's timeout is the client's business, not ours.
	waitTimeout time.Duration
	hwDelay     time.Duration // what the pool holds a confirmed route for; zero unless wait
	onExit      string
	apiToken    string

	startMode    syncMode // on_start policy, used by the first successful sync
	firstSyncMu  sync.Mutex
	firstSynced  bool // set after the on_start list/reconciliation has run
	staticGroups []StaticGroup

	queue            chan func()
	queueSlots       chan struct{}
	workerWG         sync.WaitGroup
	opsWG            sync.WaitGroup
	lifeMu           sync.RWMutex // guards paused/closed and opsWG.Add versus Wait
	controlMu        sync.Mutex   // serialises Flush and Close
	paused           bool
	closed           bool
	reconnectPending bool
	syncRetryTimer   *time.Timer
	syncRetryDelay   time.Duration

	warnAAAA rateLimiter
	warnWait rateLimiter
	warnSync rateLimiter
	warnDrop rateLimiter
}

// onConnected runs after every successful API connection. The first time it
// applies the on_start policy and the one-off L3HW diagnostics; afterwards the
// pool is the source of truth and unknown routes are removed.
func (r *RouterOS) onConnected() syncResult {
	r.firstSyncMu.Lock()
	if !r.firstSynced {
		res := r.pool.Sync(r.startMode)
		if res.Listed && res.Err == "" {
			r.firstSynced = true
			r.resetSyncRetry()
			r.schedule(func() { r.startupDiag(r.pool.gwAddr(r.defGw), r.staticGroups) })
		} else {
			r.scheduleSyncRetry()
		}
		r.firstSyncMu.Unlock()
		return res
	}
	r.firstSyncMu.Unlock()
	res := r.pool.Sync(syncClean)
	if res.Err != "" {
		r.scheduleSyncRetry()
	} else {
		r.resetSyncRetry()
	}
	return res
}

func (r *RouterOS) scheduleSyncRetry() {
	r.lifeMu.Lock()
	defer r.lifeMu.Unlock()
	if r.closed || r.syncRetryTimer != nil || r.cl == nil || !r.cl.Connected() {
		return
	}
	delay := r.syncRetryDelay
	if delay == 0 {
		delay = time.Second
	}
	r.syncRetryDelay = min(delay*2, 30*time.Second)
	r.syncRetryTimer = time.AfterFunc(delay, func() {
		r.lifeMu.Lock()
		r.syncRetryTimer = nil
		closed := r.closed
		r.lifeMu.Unlock()
		if !closed && r.cl.Connected() {
			r.scheduleConnected()
		}
	})
}

func (r *RouterOS) resetSyncRetry() {
	r.lifeMu.Lock()
	if r.syncRetryTimer != nil {
		r.syncRetryTimer.Stop()
		r.syncRetryTimer = nil
	}
	r.syncRetryDelay = 0
	r.lifeMu.Unlock()
}

// schedule tracks background control-plane work so Close can establish a
// barrier before its final sweep. It is never used by the dynamic hit path.
func (r *RouterOS) schedule(f func()) bool {
	r.lifeMu.RLock()
	if r.paused || r.closed {
		r.lifeMu.RUnlock()
		return false
	}
	r.opsWG.Add(1)
	r.lifeMu.RUnlock()
	go func() {
		defer r.opsWG.Done()
		f()
	}()
	return true
}

func (r *RouterOS) scheduleConnected() {
	r.lifeMu.Lock()
	if r.closed {
		r.lifeMu.Unlock()
		return
	}
	if r.paused {
		// Flush owns the control plane. Collapse any number of reconnects into
		// one reconciliation that is launched when Flush releases its barrier.
		r.reconnectPending = true
		r.lifeMu.Unlock()
		return
	}
	r.opsWG.Add(1)
	r.lifeMu.Unlock()
	go func() {
		defer r.opsWG.Done()
		r.onConnected()
	}()
}

var (
	_ sequence.Executable            = (*RouterOS)(nil)
	_ sequence.QuickConfigurableExec = (*RouterOS)(nil)
	_ sequence.Executable            = (*gwExec)(nil)
)

func normalizeAddress(s string, useTLS bool) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("invalid address %q", s)
	}
	defaultPort := 8728
	if useTLS {
		defaultPort = 8729
	}
	if host, port, err := net.SplitHostPort(s); err == nil {
		if host == "" {
			return "", fmt.Errorf("invalid address %q: empty host", s)
		}
		if _, err := netip.ParseAddr(host); err != nil && !validHostname(host) {
			return "", fmt.Errorf("invalid address %q: bad host", s)
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("invalid address %q: bad port", s)
		}
		return net.JoinHostPort(host, port), nil
	}

	rawIP := strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	if ip, err := netip.ParseAddr(rawIP); err == nil {
		return net.JoinHostPort(ip.String(), strconv.Itoa(defaultPort)), nil
	}
	if strings.Contains(s, ":") {
		return "", fmt.Errorf("invalid address %q", s)
	}
	if !validHostname(s) {
		return "", fmt.Errorf("invalid address %q", s)
	}
	return net.JoinHostPort(s, strconv.Itoa(defaultPort)), nil
}

func validHostname(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	s = strings.TrimSuffix(s, ".")
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
				(c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func Init(bp *coremain.BP, args any) (any, error) {
	a := args.(*Args)
	l := bp.L()

	if a.Address == "" || a.Username == "" {
		return nil, fmt.Errorf("address and username are required")
	}
	address, err := normalizeAddress(a.Address, a.TLS)
	if err != nil {
		return nil, err
	}
	a.Address = address
	if a.Comment == "" {
		a.Comment = "mosdns:" + bp.Tag()
	}
	if a.MaxRoutes < 0 {
		return nil, fmt.Errorf("max_routes must be greater than zero, or zero for the default")
	}
	if a.Distance < 0 || a.Distance > 255 {
		return nil, fmt.Errorf("distance must be between 1 and 255, or zero for the default")
	}
	if a.Gateway == "" {
		return nil, fmt.Errorf("gateway is required")
	}
	defGw, err := parseGateway(a.Gateway)
	if err != nil {
		return nil, err
	}
	var replace bool
	switch a.Conflict {
	case "", "keep":
	case "replace":
		replace = true
	default:
		return nil, fmt.Errorf("conflict must be keep or replace, got %q", a.Conflict)
	}
	switch a.OnExit {
	case "":
		a.OnExit = "clean"
	case "clean", "keep":
	default:
		return nil, fmt.Errorf("on_exit must be clean or keep, got %q", a.OnExit)
	}
	switch a.OnStart {
	case "":
		a.OnStart = "adopt"
	case "adopt", "clean":
	default:
		return nil, fmt.Errorf("on_start must be adopt or clean, got %q", a.OnStart)
	}
	wait := true
	if a.Wait != nil {
		wait = *a.Wait
	}
	tm, warnings, err := parseTiming(a, wait)
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		l.Warn(w)
	}
	exclude, err := parseExclude(l, a.Exclude)
	if err != nil {
		return nil, err
	}

	cl := newClient(clientConfig{
		address:            a.Address,
		username:           a.Username,
		password:           a.Password,
		useTLS:             a.TLS,
		insecureSkipVerify: a.InsecureSkipVerify,
		timeout:            tm.timeout,
		commandTimeout:     tm.commandTimeout,
		removeTimePerRoute: tm.removeTimePerRoute,
		comment:            a.Comment,
		routingTable:       a.RoutingTable,
		distance:           a.Distance,
	}, l)

	p := newPool(cl, l, poolConfig{
		maxDyn:       a.MaxRoutes,
		replace:      replace,
		routingTable: a.RoutingTable,
		distance:     a.Distance,
		hwDelay:      tm.hwDelay,
		exclude:      exclude,
	})
	defIdx, err := p.gateway(defGw)
	if err != nil {
		return nil, err
	}
	for i, g := range a.Static {
		if g.Gateway == "" {
			return nil, fmt.Errorf("static[%d]: gateway is required", i)
		}
		gw, err := parseGateway(g.Gateway)
		if err != nil {
			return nil, fmt.Errorf("static[%d]: %w", i, err)
		}
		prefixes, err := loadPrefixes(l, g.IPs, g.Files)
		if err != nil {
			return nil, fmt.Errorf("static[%d]: %w", i, err)
		}
		for _, pf := range prefixes {
			if err := p.addStatic(pf, gw); err != nil {
				return nil, fmt.Errorf("static[%d]: %w", i, err)
			}
		}
	}
	p.finishStatic()

	startMode := syncAdopt
	if a.OnStart == "clean" {
		startMode = syncClean
	}
	r := &RouterOS{
		logger:       l,
		cl:           cl,
		pool:         p,
		defGw:        defIdx,
		wait:         wait,
		waitTimeout:  tm.waitTimeout,
		hwDelay:      tm.hwDelay,
		onExit:       a.OnExit,
		apiToken:     a.APIToken,
		startMode:    startMode,
		staticGroups: a.Static,
		queue:        make(chan func(), asyncQueueSize),
		queueSlots:   make(chan struct{}, asyncQueueSize),
	}
	cl.onReconnect = r.scheduleConnected

	// Connect. A login rejection is fatal; a network error only logs and the
	// client keeps retrying in the background so DNS service is not held
	// hostage by the switch. The on_start sync runs on whichever connection
	// succeeds first.
	if err := cl.Connect(); err != nil {
		if isTrap(err) {
			return nil, fmt.Errorf("routeros login failed: %w", err)
		}
		l.Warn("routeros api unreachable at startup; will retry in background", zap.Error(err))
		cl.wg.Add(1)
		go func() {
			defer cl.wg.Done()
			cl.reconnectLoop()
		}()
	} else {
		res := r.onConnected()
		if res.cause != nil && isTrap(res.cause) {
			r.resetSyncRetry()
			// Initialization never claims pre-existing comment-matched routes
			// strongly enough to delete them on a failed reconciliation.
			p.Close(false)
			_ = cl.Close()
			return nil, fmt.Errorf("routeros initial reconciliation rejected: %w", res.cause)
		}
	}

	if !wait {
		r.workerWG.Add(1)
		go r.worker()
	}

	bp.RegAPI(r.api())
	l.Info("routeros plugin ready",
		zap.String("address", a.Address), zap.Stringer("gateway", defGw),
		zap.Int("static", len(p.static)), zap.Int("exclude", len(exclude)), zap.Duration("timeout", tm.timeout), zap.Duration("command_timeout", tm.commandTimeout),
		zap.Duration("remove_timeout_per_route", tm.removeTimePerRoute),
		zap.Bool("wait", wait), zap.Duration("wait_timeout", tm.waitTimeout), zap.Duration("hw_delay", tm.hwDelay),
		zap.String("on_exit", a.OnExit))
	return r, nil
}

// Exec installs routes for the A records of the response via the default gateway.
func (r *RouterOS) Exec(ctx context.Context, qCtx *query_context.Context) error {
	return r.exec(ctx, qCtx, r.defGw)
}

// QuickConfigureExec supports `$tag` and `$tag <gateway>`.
func (r *RouterOS) QuickConfigureExec(args string) (any, error) {
	args = strings.TrimSpace(args)
	if args == "" {
		return r, nil
	}
	gw, err := parseGateway(args)
	if err != nil {
		return nil, err
	}
	gi, err := r.pool.gateway(gw)
	if err != nil {
		return nil, err
	}
	return &gwExec{r: r, gw: gi}, nil
}

type gwExec struct {
	r  *RouterOS
	gw uint8
}

func (g *gwExec) Exec(ctx context.Context, qCtx *query_context.Context) error {
	return g.r.exec(ctx, qCtx, g.gw)
}

func (r *RouterOS) exec(ctx context.Context, qCtx *query_context.Context, gw uint8) error {
	resp := qCtx.R()
	if resp == nil {
		return nil
	}
	var ips []netip.Addr
	sawAAAA := false
	for _, rr := range resp.Answer {
		switch v := rr.(type) {
		case *dns.A:
			if a, ok := netip.AddrFromSlice(v.A); ok {
				ips = append(ips, a.Unmap())
			}
		case *dns.AAAA:
			sawAAAA = true
		}
	}
	if sawAAAA && len(ips) == 0 && r.warnAAAA.allow() {
		r.logger.Warn("AAAA answers ignored: routeros plugin is IPv4 only", zap.String("qname", qCtx.QQuestion().Name))
	}
	if len(ips) == 0 {
		return nil
	}

	// Preserve the original repeated-hit hot path: no lifecycle lock, queue
	// operation or allocation beyond the already extracted answer slice.
	// Everything else is in execMiss, a function of its own, so that what a
	// miss needs does not grow the stack frame of a hit.
	if r.pool.FastHit(ips, gw) {
		return nil
	}
	return r.execMiss(ctx, qCtx, ips, gw)
}

// execMiss is exec for an answer that has at least one address without a
// settled route through gw.
func (r *RouterOS) execMiss(ctx context.Context, qCtx *query_context.Context, ips []netip.Addr, gw uint8) error {
	// Addresses that get no dynamic route are taken out here, on the miss
	// path: those that must not have one, and those a static route covers.
	// They never have a pool entry, so an answer with one of them cannot have
	// hit in exec; what is left of it may. Doing it here, before anything is
	// locked or queued, also means that an answer made of such addresses only
	// is never held up by a reconciliation.
	answered := len(ips)
	ips = r.dynamicOnly(ips, qCtx, gw)
	if len(ips) == 0 {
		return nil
	}
	if len(ips) != answered && r.pool.FastHit(ips, gw) {
		return nil
	}

	slotReserved := false
	if !r.wait {
		// Reserve capacity before mutating the pool. A saturated queue can
		// therefore never require a lossy rollback of eviction state.
		select {
		case r.queueSlots <- struct{}{}:
			slotReserved = true
		default:
			r.logger.Warn("routeros async queue full; dropping route update")
			return nil
		}
	}

	r.lifeMu.RLock()
	if r.paused || r.closed {
		r.lifeMu.RUnlock()
		if slotReserved {
			<-r.queueSlots
		}
		return nil
	}

	if !r.wait {
		r.opsWG.Add(1)
		r.queue <- func() {
			defer r.opsWG.Done()
			defer func() { <-r.queueSlots }()
			// wait:false never holds a response, so it collects no completion
			// channels.
			acts, removeIDs, active := r.pool.beginLearn(ips, gw, nil)
			if !active {
				return
			}
			defer r.pool.endLearn()
			r.pool.Apply(acts, removeIDs)
		}
		r.lifeMu.RUnlock()
		return nil
	}

	// wait:true. The unit of waiting is the IP, not this query: waits has one
	// channel per answer IP whose /32 is being written right now, whether by
	// the actions issued here or by another query that got there first (a
	// second name with the same address, or prefer_ipv4's reference A). The
	// response is held until every one of them has settled, so the client
	// never connects over the old path and gets re-routed mid-connection.
	// Settled means the router confirmed the route and hw_delay has passed
	// since, which is the time the switch chip needs to take it over.
	var waits []chan struct{}
	// A reconciliation (after a reconnect, or its retry) owns the pool until
	// it is done, which takes as long as the routes it has to add back: no
	// route may be written across its snapshot. This goroutine must not wait
	// for that with no limit and a lock held. The write is handed to a
	// goroutine that does, and that passes the channels on through barrier
	// once it got in; the response waits for them under the same limits as
	// for the routes themselves.
	var barrier chan []chan struct{}
	acts, removeIDs, active, ok := r.pool.tryBeginLearn(ips, gw, &waits)
	switch {
	case !ok:
		barrier = make(chan []chan struct{}, 1)
		r.opsWG.Add(1)
		go func() {
			defer r.opsWG.Done()
			var waits []chan struct{}
			acts, removeIDs, active := r.pool.beginLearn(ips, gw, &waits)
			barrier <- waits // buffered: the query may have been answered meanwhile
			if active {
				defer r.pool.endLearn()
				r.pool.Apply(acts, removeIDs)
			}
		}()
	case active:
		r.opsWG.Add(1)
		go func() {
			defer r.opsWG.Done()
			defer r.pool.endLearn()
			r.pool.Apply(acts, removeIDs)
		}()
	}
	r.lifeMu.RUnlock()
	if barrier == nil && len(waits) == 0 {
		return nil
	}
	// Waiting holds no lock and is not part of opsWG: Flush and Close only
	// wait for the Apply goroutines, which close every channel.
	//
	// The limit is wait_timeout + hw_delay. wait_timeout is how long the
	// router may take to confirm the routes; one confirmed just inside it
	// still gets its full hw_delay, so the two add up. It only limits how
	// long the response is held: the commands stay in flight until the router
	// answers them or the client gives the connection up, which is governed
	// by timeout and has nothing to do with this (see cmdWatchdog).
	//
	// The query's own context ends the hold as well (mosdns gives a query
	// mosdnsQueryTimeout; a TCP client may hang up). Whatever ends it, the
	// answer is in hand and is returned: failing the query would not bring
	// the route any sooner.
	t := time.NewTimer(r.waitTimeout + r.hwDelay)
	defer t.Stop()
	if barrier != nil {
		select {
		case waits = <-barrier:
		case <-t.C:
			if r.warnSync.allow() {
				r.logger.Warn("routeros reconciliation still running after wait_timeout; answering before the route is written",
					zap.Duration("wait_timeout", r.waitTimeout), zap.Duration("hw_delay", r.hwDelay))
			}
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	// Channels are only ever closed, so the order does not affect when this
	// returns. Apply writes an answer's IPs in order, so the last one usually
	// settles last; starting there means a single park in the common case.
	for i := len(waits) - 1; i >= 0; i-- {
		select {
		case <-waits[i]:
		case <-t.C:
			// The commands stay in flight and the entries are updated when
			// the router answers; we just stop holding the DNS response.
			if r.warnWait.allow() {
				r.logger.Warn("routeros did not confirm route within wait_timeout; answering anyway",
					zap.Duration("wait_timeout", r.waitTimeout), zap.Duration("hw_delay", r.hwDelay))
			}
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

// dynamicOnly returns the addresses of ips that are to get a dynamic route
// through gw, filtered in place. Dropped are the addresses no route is
// written for (see pool.routable) and those covered by a static route. The
// answer itself is not touched: the client gets every record.
func (r *RouterOS) dynamicOnly(ips []netip.Addr, qCtx *query_context.Context, gw uint8) []netip.Addr {
	kept := ips[:0]
	for _, ip := range ips {
		ok, why := r.pool.routable(ip)
		if !ok {
			if r.warnDrop.allow() {
				r.logger.Warn("no route written for an answer address",
					zap.Stringer("ip", ip), zap.String("reason", why), zap.String("qname", qCtx.QQuestion().Name))
			}
			continue
		}
		if ip.Is4() && r.pool.coveredByStatic(ip, gw) {
			continue
		}
		kept = append(kept, ip)
	}
	return kept
}

func (r *RouterOS) worker() {
	defer r.workerWG.Done()
	for f := range r.queue {
		f()
	}
}

func (r *RouterOS) flush() syncResult {
	r.controlMu.Lock()
	defer r.controlMu.Unlock()

	r.lifeMu.Lock()
	if r.closed {
		r.lifeMu.Unlock()
		return syncResult{Time: time.Now(), Err: "routeros plugin is closed"}
	}
	r.paused = true
	r.lifeMu.Unlock()

	// Existing operations are bounded by the client command watchdog. DNS
	// requests arriving while paused return normally without adding routes.
	r.opsWG.Wait()
	res := r.pool.Flush()

	runReconnect := false
	r.lifeMu.Lock()
	if !r.closed {
		r.paused = false
		if r.reconnectPending {
			r.reconnectPending = false
			r.opsWG.Add(1)
			runReconnect = true
		}
	}
	r.lifeMu.Unlock()
	if runReconnect {
		go func() {
			defer r.opsWG.Done()
			r.onConnected()
		}()
	}
	return res
}

// Close removes our routes (if on_exit=clean) and disconnects.
func (r *RouterOS) Close() error {
	r.controlMu.Lock()
	defer r.controlMu.Unlock()

	r.lifeMu.Lock()
	if r.closed {
		r.lifeMu.Unlock()
		return nil
	}
	r.paused = true
	r.closed = true
	if r.syncRetryTimer != nil {
		r.syncRetryTimer.Stop()
		r.syncRetryTimer = nil
	}
	if !r.wait {
		close(r.queue) // no producer can hold lifeMu.RLock now
	}
	r.lifeMu.Unlock()

	r.opsWG.Wait()
	if !r.wait {
		r.workerWG.Wait()
	}
	r.pool.Close(r.onExit == "clean")
	return r.cl.Close()
}

// --- HTTP API (mounted at /plugins/<tag>/) ---

func (r *RouterOS) api() *chi.Mux {
	m := chi.NewRouter()
	m.Use(r.authorizeAPI)
	m.Get("/routes", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, r.pool.Routes())
	})
	m.Get("/stats", func(w http.ResponseWriter, _ *http.Request) {
		out := struct {
			Connected bool              `json:"connected"`
			Pool      poolStats         `json:"pool"`
			L3HW      map[string]string `json:"l3hw_monitor,omitempty"`
		}{Connected: r.cl.Connected(), Pool: r.pool.Stats()}
		if out.Connected {
			if mon, err := r.l3hwMonitor(); err == nil {
				out.L3HW = mon
			} else {
				out.L3HW = map[string]string{"error": err.Error()}
			}
		}
		writeJSON(w, out)
	})
	m.Post("/flush", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Mosdns-Confirm") != "flush" {
			http.Error(w, "missing X-Mosdns-Confirm: flush", http.StatusForbidden)
			return
		}
		writeJSON(w, r.flush())
	})
	return m
}

func (r *RouterOS) authorizeAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.apiToken != "" {
			auth := req.Header.Get("Authorization")
			parts := strings.Fields(auth)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") ||
				subtle.ConstantTimeCompare([]byte(parts[1]), []byte(r.apiToken)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		} else {
			host, _, err := net.SplitHostPort(req.RemoteAddr)
			if err != nil {
				host = req.RemoteAddr
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || !ip.IsLoopback() {
				http.Error(w, "routeros API is loopback-only unless api_token is configured", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
