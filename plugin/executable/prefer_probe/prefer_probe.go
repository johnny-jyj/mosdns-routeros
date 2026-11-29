// Package prefer_probe implements `prefer_probe` and `probe_done`: when a
// name has records of the preferred address family, queries for the other
// family get an empty reply.
//
// It differs from prefer_ipv4/prefer_ipv6 (package dual_selector) only in
// when it decides. dual_selector waits until its reference query has run the
// rest of the sequence, so every plugin in there that holds a response delays
// the decision. routeros with wait:true holds the reference A until its /32
// is installed; in a cold-start burst that took longer than dual_selector's
// 500ms for 19 of 25 names, whose AAAA were then passed to the client on the
// first lookup.
//
// Here the sequence says where the DNS answer is final by placing probe_done
// there. The decision is made when the reference query reaches that point
// and no longer depends on what the nodes after it do with the response.
// Without a probe_done on the path the behaviour is that of dual_selector.
//
// Everything else is kept the same on purpose: the reference query and the
// original query run the same remaining sequence in parallel, the reference
// query runs it to the end (so whatever is in there, a cache or a route
// installer, sees exactly the queries it saw before), and the names known to
// have the preferred family are remembered for an hour.
//
// # Keeping this in step with dual_selector
//
// Selector.Exec is dual_selector's Selector.Exec (dual_selector.go, as of
// upstream commit 9cfb7ce) with the changes listed here. Every other step is
// the same algorithm and marked "as dual_selector" below; a fix made
// upstream to one of those applies here unchanged. The names in brackets are
// the upstream identifiers.
//
//  1. When the verdict is known. Upstream: only when the reference query's
//     sequence has ended. Here: also when it passes a probe_done, whichever
//     comes first. This is the purpose of the plugin. See verdict and
//     probeDone.
//
//  2. How the verdict is delivered [shouldBlock, shouldPass]. Upstream: two
//     channels, one of which the reference goroutine closes, once. Here the
//     verdict can be reported more than once and from goroutines that are
//     not ours (see verdict), so a report has to be idempotent and safe for
//     concurrent use: a compare-and-swap decides which report counts and
//     that one is sent on a channel with room for it. One channel instead of
//     two also saves an allocation per reference query.
//
//  3. Who writes the name cache [preferTypOkCache]. Upstream: the reference
//     goroutine, when its sequence has ended with records of the preferred
//     type. Here: whichever of the two goroutines of Exec gets to a positive
//     verdict first (see verdict.claim). Two reasons. The name is known as
//     soon as it is decided, not only after the nodes that hold the response;
//     and the write is kept out of probe_done, which would otherwise do it
//     deep in the sequence on a goroutine that has just started and whose
//     stack has to grow for it (about 1µs per reference query, measured).
//
//  4. How long a ready reply waits for the verdict [referenceWaitTimeout].
//     Upstream: 500ms, fixed. Here: the timeout argument, 500ms by default.
//     With probe_done the wait covers the DNS lookup of the preferred type
//     only, so it is worth tuning to the upstream resolver. It must be less
//     than the time mosdns gives a query; see mosdnsQueryTimeout.
//
//  5. The shape of the select at the end of Exec. Upstream: one select
//     nested in another, in Exec. Here the same cases, but (a) a negative
//     verdict that arrives before the original reply is acted on in the
//     outer select instead of being left for the inner one, which needs no
//     timer and gives the same result, and (b) the inner select is a
//     function of its own, awaitVerdict. Exec's stack frame is on every
//     query's goroutine, the ones of the preferred type included, and
//     keeping the rarely used part out of it saves stack growth: about 6%
//     less CPU per A query in a whole mosdns under load, measured.
//
//  6. The copy for the original query [qCtxOrg] is taken before the verdict
//     is attached to the reference query rather than after. Either way it
//     carries no verdict, because the verdict is stored on the reference
//     copy only; taking it first makes that obvious.
//
// What is identical and must stay so: which queries are handled at all, what
// is done for a query of the preferred type, the lookup of the name cache
// and the empty reply, the two sub queries and their deadline, what happens
// when the reference query fails or the client's context ends, and the size
// and lifetime of the name cache.
package prefer_probe

import (
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/IrineSistiana/mosdns/v5/pkg/cache"
	"github.com/IrineSistiana/mosdns/v5/pkg/dnsutils"
	"github.com/IrineSistiana/mosdns/v5/pkg/pool"
	"github.com/IrineSistiana/mosdns/v5/pkg/query_context"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

const (
	// defaultTimeout is the timeout of `prefer_probe <family>` without a
	// second argument. It is dual_selector's referenceWaitTimeout.
	//
	// The timeout starts when the reply of the other family is ready and no
	// verdict is in yet. When it runs out that reply is passed to the client
	// as it is. With a probe_done on the path this budget covers the DNS
	// lookup of the preferred family only.
	defaultTimeout = time.Millisecond * 500

	// mosdnsQueryTimeout is the time mosdns gives a query, from its arrival
	// to its reply. When it is over the server answers SERVFAIL, whatever
	// the plugins were doing.
	//
	// It is defaultQueryTimeout in pkg/server_handler/entry_handler.go,
	// which is not exported. It cannot be set in the configuration: the
	// handler has a QueryTimeout option, but server_utils.NewHandler, which
	// every server plugin uses, leaves it at the default. A test fails if
	// that handler ever gives a query a different time.
	//
	// It is here for one check: a timeout that is not less than this can
	// never run out, because it starts after the query has already spent
	// time on the lookup. Such a configuration is rejected when it is
	// loaded, rather than accepted and silently cut short.
	//
	// A smaller timeout can still be cut short by the end of the query, when
	// the reply of the other family itself comes late. Exec then returns the
	// context's error and the client gets SERVFAIL. dual_selector does the
	// same with its 500ms, and it is left that way on purpose: there is no
	// second, hidden limit.
	mosdnsQueryTimeout = time.Second * 5

	// defaultSubRoutineTimeout bounds the two sub queries when the incoming
	// context has no deadline. As dual_selector.
	defaultSubRoutineTimeout = time.Second * 5

	// The name cache. As dual_selector [cacheSize, cacheTlt, cacheGcInterval].
	knownSize       = 64 * 1024
	knownTtl        = time.Hour
	knownGcInterval = time.Minute
)

// verdictKey is where a reference query carries its verdict.
var verdictKey = query_context.RegKey()

func init() {
	sequence.MustRegExecQuickSetup("prefer_probe", setupPreferProbe)
	sequence.MustRegExecQuickSetup("probe_done", setupProbeDone)
}

// key and seed are dual_selector's (cache.go there).
type key string

var seed = maphash.MakeSeed()

func (k key) Sum() uint64 {
	return maphash.String(seed, string(k))
}

var _ sequence.RecursiveExecutable = (*Selector)(nil)
var _ io.Closer = (*Selector)(nil)

// Selector is the `prefer_probe` executable.
type Selector struct {
	logger  *zap.Logger
	prefer  uint16 // dns.TypeA or dns.TypeAAAA
	timeout time.Duration

	// known holds the names seen to have records of the preferred type.
	// dual_selector's preferTypOkCache.
	known *cache.Cache[key, bool]
}

// setupPreferProbe parses `<ipv4|ipv6> [timeout]`. Anything that would not
// do what it says is an error here, so that mosdns does not start with it.
func setupPreferProbe(bq sequence.BQ, args string) (any, error) {
	fields := strings.Fields(args)
	if len(fields) < 1 || len(fields) > 2 {
		return nil, fmt.Errorf("prefer_probe wants `<ipv4|ipv6> [timeout]`, got %q", args)
	}
	var prefer uint16
	switch fields[0] {
	case "ipv4":
		prefer = dns.TypeA
	case "ipv6":
		prefer = dns.TypeAAAA
	default:
		return nil, fmt.Errorf("prefer_probe: address family must be ipv4 or ipv6, got %q", fields[0])
	}
	timeout := defaultTimeout
	if len(fields) == 2 {
		d, err := time.ParseDuration(fields[1])
		if err != nil {
			return nil, fmt.Errorf("prefer_probe: invalid timeout %q: %w", fields[1], err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("prefer_probe: timeout must be positive, got %q", fields[1])
		}
		if d >= mosdnsQueryTimeout {
			return nil, fmt.Errorf("prefer_probe: timeout %q can never run out: mosdns gives a query %v in total, "+
				"and the timeout only starts once a reply is ready; it must be less than %v",
				fields[1], mosdnsQueryTimeout, mosdnsQueryTimeout)
		}
		timeout = d
	}
	return newSelector(bq.L(), prefer, timeout), nil
}

func newSelector(logger *zap.Logger, prefer uint16, timeout time.Duration) *Selector {
	return &Selector{
		logger:  logger,
		prefer:  prefer,
		timeout: timeout,
		known:   cache.New[key, bool](cache.Opts{Size: knownSize, CleanerInterval: knownGcInterval}),
	}
}

func (s *Selector) Close() error {
	return s.known.Close()
}

// remember records that name has records of the preferred type. It is the
// one write dual_selector makes to its preferTypOkCache, in the same form.
func (s *Selector) remember(name key) {
	s.known.Store(name, true, time.Now().Add(knownTtl))
}

// verdict is how a reference query tells the deciding goroutine whether its
// answer has records of the preferred type. It stands in for dual_selector's
// shouldBlock and shouldPass (items 2 and 3 of the package comment).
//
// It is reported from two places, whichever comes first: a probe_done the
// reference query passes, and the end of its sequence. Only the first report
// counts. Reports can also come from other goroutines and after the query
// that created the verdict has been answered, because plugins such as cache
// (lazy update) and fallback copy the query context, stored values included,
// and run the copy on their own. So report must be safe for concurrent use
// and must not assume anyone is still listening.
//
// A report is a compare-and-swap and a send that cannot block, nothing else:
// probe_done runs deep inside the sequence, on a goroutine that may not be
// ours, and must cost nothing there. Remembering the name is left to the two
// goroutines of Exec.
//
// The states and who moves between them:
//
//	verdictOpen ──report(false)──▶ verdictHasNot
//	verdictOpen ──report(true)───▶ verdictHas ──claim()──▶ verdictHasClaimed
//
// Every move is a compare-and-swap, so each happens at most once, and c gets
// exactly one value: the one sent by the report that left verdictOpen.
type verdict struct {
	prefer uint16

	state atomic.Uint32
	// c receives the one report that counts. Its buffer holds it, so the
	// reporter never waits for a reader. It is read at most once, by Exec.
	c chan bool
}

const (
	verdictOpen uint32 = iota
	verdictHasNot
	verdictHas
	verdictHasClaimed // verdictHas, and someone is remembering the name
)

func newVerdict(prefer uint16) *verdict {
	return &verdict{prefer: prefer, c: make(chan bool, 1)}
}

func (v *verdict) report(has bool) {
	state := verdictHasNot
	if has {
		state = verdictHas
	}
	if v.state.CompareAndSwap(verdictOpen, state) {
		v.c <- has
	}
}

// claim reports whether the verdict is positive and the caller is the one to
// remember the name. It says yes exactly once.
//
// Both goroutines of Exec ask: the deciding one when it reads a positive
// verdict, the reference one when its sequence has ended. Normally the first
// gets there first and the name is known by the time the client is answered.
// The second covers a verdict the first did not wait for (timeout, client
// gone), so the next query for the name is still spared the whole detour;
// that is also where dual_selector writes it.
func (v *verdict) claim() bool {
	return v.state.CompareAndSwap(verdictHas, verdictHasClaimed)
}

// Exec implements sequence.RecursiveExecutable. See the package comment for
// how it relates to dual_selector's Exec.
func (s *Selector) Exec(ctx context.Context, qCtx *query_context.Context, next sequence.ChainWalker) error {
	// As dual_selector: only single-question A and AAAA queries are handled.
	q := qCtx.Q()
	if len(q.Question) != 1 { // skip weird query with multiple questions.
		return next.ExecNext(ctx, qCtx)
	}
	qtype := q.Question[0].Qtype
	if qtype != dns.TypeA && qtype != dns.TypeAAAA {
		return next.ExecNext(ctx, qCtx)
	}

	// As dual_selector: a query of the preferred type goes straight through,
	// and a reply with records makes its name known.
	name := key(q.Question[0].Name)
	if qtype == s.prefer {
		err := next.ExecNext(ctx, qCtx)
		if err != nil {
			return err
		}
		if r := qCtx.R(); r != nil && msgAnsHasRR(r, s.prefer) {
			s.remember(name)
		}
		return nil
	}

	// Qtype is not the preferred type.
	// As dual_selector: a known name is blocked right away.
	if _, _, ok := s.known.Get(name); ok {
		block(qCtx, q)
		return nil
	}

	// As dual_selector: the two sub queries get the deadline of this query.
	ddl, ok := ctx.Deadline()
	if !ok {
		ddl = time.Now().Add(defaultSubRoutineTimeout)
	}

	// The original query runs on its own copy, taken before the verdict is
	// attached, so it never reports. (Package comment, item 6.)
	qCtxOrg := qCtx.Copy()

	// The reference query: same question with the preferred type, same
	// remaining sequence, run to the end whatever is decided meanwhile.
	// As dual_selector, except that the copy carries the verdict, that the
	// result is reported rather than signalled by closing a channel, and for
	// who remembers the name. (Items 1 to 3.)
	v := newVerdict(s.prefer)
	qCtxRef := qCtx.Copy()
	qCtxRef.Q().Question[0].Qtype = s.prefer
	qCtxRef.StoreValue(verdictKey, v)
	go func() {
		ctx, cancel := context.WithDeadline(context.Background(), ddl)
		defer cancel()
		err := next.ExecNext(ctx, qCtxRef)
		// The end of the sequence: the answer is certainly final now. A
		// no-op if a probe_done on the way has reported already.
		if err != nil {
			s.logger.Warn("reference query routine err", qCtxRef.InfoField(), zap.Error(err))
			v.report(false)
		} else {
			r := qCtxRef.R()
			v.report(r != nil && msgAnsHasRR(r, s.prefer))
		}
		// The verdict is closed now, by the report above or an earlier one.
		if v.claim() {
			s.remember(name)
		}
	}()

	// As dual_selector [doneChan].
	orgDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithDeadline(context.Background(), ddl)
		defer cancel()
		orgDone <- next.ExecNext(ctx, qCtxOrg)
	}()

	// The same cases as dual_selector's two nested selects, arranged as
	// described in item 5:
	//
	//   client's context ends            -> its error (the server answers SERVFAIL)
	//   verdict: has the preferred type  -> empty reply, at once
	//   verdict: has not                 -> the original reply, when it is there
	//   original reply first             -> awaitVerdict
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case has := <-v.c:
		if has { // The name has the preferred type. Block this type now.
			s.blockAndRemember(qCtx, q, name, v)
			return nil
		}
		// It has not, so the original reply is the answer. dual_selector
		// gets here through its inner select: it goes on waiting for the
		// original reply, starts its timer, and finds shouldPass closed.
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case err := <-orgDone:
			*qCtx = *qCtxOrg // replace qCtx
			return err
		}
	case err := <-orgDone: // The original query finished first.
		has, cause := s.awaitVerdict(ctx, v)
		if cause != nil {
			return cause
		}
		if has {
			s.blockAndRemember(qCtx, q, name, v)
			return nil
		}
		*qCtx = *qCtxOrg // replace qCtx
		return err
	}
}

// blockAndRemember is what Exec does with a positive verdict it has read.
func (s *Selector) blockAndRemember(qCtx *query_context.Context, q *dns.Msg, name key, v *verdict) {
	if v.claim() {
		s.remember(name)
	}
	block(qCtx, q)
}

// awaitVerdict is dual_selector's inner select: the original reply is ready
// and the verdict is not in yet. It waits for the verdict for up to the
// timeout and reports whether the name turned out to have the preferred
// type.
//
//   - No verdict in time means something may be wrong with the lookup of the
//     preferred type and counts as "has not": the original reply is accepted.
//   - If the client's context ends first, its error is returned and Exec
//     passes it on. This is also what happens when the query's own deadline
//     comes before the timeout has run out; see mosdnsQueryTimeout.
//
// It is a function of its own to keep it out of Exec's stack frame (package
// comment, item 5).
func (s *Selector) awaitVerdict(ctx context.Context, v *verdict) (has bool, cause error) {
	timer := pool.GetTimer(s.timeout)
	defer pool.ReleaseTimer(timer)
	select {
	case <-ctx.Done():
		return false, context.Cause(ctx)
	case has = <-v.c:
		return has, nil
	case <-timer.C:
		return false, nil
	}
}

// block answers the query with an empty reply. As dual_selector.
func block(qCtx *query_context.Context, q *dns.Msg) {
	qCtx.SetResponse(dnsutils.GenEmptyReply(q, dns.RcodeSuccess))
}

var _ sequence.Executable = probeDone{}

// probeDone is the `probe_done` executable. It has no counterpart in
// dual_selector. It marks the point of a sequence where the DNS answer is
// final: right after the node that resolves (forward, or the fallback
// plugin), after anything that adds or removes records, and before anything
// that may hold the response. A reference query of prefer_probe that gets
// here reports its verdict and carries on. For every other query it does
// nothing.
//
// It is one of the two places a verdict is reported from; the other is the
// end of the reference query's sequence. A sequence without any probe_done
// therefore behaves like dual_selector.
type probeDone struct{}

func setupProbeDone(_ sequence.BQ, args string) (any, error) {
	if strings.TrimSpace(args) != "" {
		return nil, fmt.Errorf("probe_done takes no argument, got %q", args)
	}
	return probeDone{}, nil
}

func (probeDone) Exec(_ context.Context, qCtx *query_context.Context) error {
	val, ok := qCtx.GetValue(verdictKey)
	if !ok {
		return nil
	}
	v, ok := val.(*verdict)
	if !ok {
		return nil
	}
	// No response yet means nothing resolved before this point; leave the
	// verdict to the end of the sequence.
	if r := qCtx.R(); r != nil {
		v.report(msgAnsHasRR(r, v.prefer))
	}
	return nil
}

// msgAnsHasRR is dual_selector's.
func msgAnsHasRR(m *dns.Msg, t uint16) bool {
	for _, rr := range m.Answer {
		if rr.Header().Rrtype == t {
			return true
		}
	}
	return false
}
