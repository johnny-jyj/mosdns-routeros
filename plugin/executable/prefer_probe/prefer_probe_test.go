package prefer_probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IrineSistiana/mosdns/v5/coremain"
	"github.com/IrineSistiana/mosdns/v5/pkg/query_context"
	"github.com/IrineSistiana/mosdns/v5/pkg/server"
	cacheplugin "github.com/IrineSistiana/mosdns/v5/plugin/executable/cache"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/dual_selector"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence"
	"github.com/IrineSistiana/mosdns/v5/plugin/executable/sequence/fallback"
	_ "github.com/IrineSistiana/mosdns/v5/plugin/executable/ttl"
	_ "github.com/IrineSistiana/mosdns/v5/plugin/matcher/has_resp"
	"github.com/IrineSistiana/mosdns/v5/plugin/server/server_utils"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

// fakeDNS is the resolving node of a test sequence (a forward plugin). Its
// configuration must be complete before the first query: sub queries keep
// running in the background and read it.
type fakeDNS struct {
	a, aaaa map[string]bool          // names that have records of that type
	latency map[uint16]time.Duration // per qtype
	fail    map[string]bool          // "name qtype": return an error instead of a reply
	ttl     uint32

	mu       sync.Mutex
	calls    map[string]int // "name qtype" -> upstream lookups
	inflight atomic.Int64
}

func newFakeDNS() *fakeDNS {
	return &fakeDNS{
		a:       map[string]bool{},
		aaaa:    map[string]bool{},
		latency: map[uint16]time.Duration{},
		fail:    map[string]bool{},
		ttl:     300,
		calls:   map[string]int{},
	}
}

func (d *fakeDNS) Exec(_ context.Context, qCtx *query_context.Context) error {
	d.inflight.Add(1)
	defer d.inflight.Add(-1)
	q := qCtx.QQuestion()
	what := q.Name + " " + dns.TypeToString[q.Qtype]
	d.mu.Lock()
	d.calls[what]++
	d.mu.Unlock()

	time.Sleep(d.latency[q.Qtype])
	if d.fail[what] {
		return errors.New("upstream failed")
	}
	r := new(dns.Msg)
	r.SetReply(qCtx.Q())
	hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: d.ttl}
	switch {
	case q.Qtype == dns.TypeA && d.a[q.Name]:
		r.Answer = append(r.Answer, &dns.A{Hdr: hdr, A: net.IPv4(192, 0, 2, 1)})
	case q.Qtype == dns.TypeAAAA && d.aaaa[q.Name]:
		r.Answer = append(r.Answer, &dns.AAAA{Hdr: hdr, AAAA: net.ParseIP("2001:db8::1")})
	}
	qCtx.SetResponse(r)
	return nil
}

func (d *fakeDNS) lookups() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int, len(d.calls))
	for k, v := range d.calls {
		out[k] = v
	}
	return out
}

// holder stands for a plugin that holds a response after it is resolved, the
// way routeros holds an A reply until its route is installed. Like routeros
// it only holds replies that carry records of one type.
type holder struct {
	holdType uint16
	d        time.Duration
	held     atomic.Int64 // replies that went through the hold
	inflight atomic.Int64
}

func (h *holder) Exec(_ context.Context, qCtx *query_context.Context) error {
	if r := qCtx.R(); r != nil && msgAnsHasRR(r, h.holdType) {
		h.inflight.Add(1)
		time.Sleep(h.d)
		h.held.Add(1)
		h.inflight.Add(-1)
	}
	return nil
}

// chain builds a sequence from executables, recursive executables and ready
// made nodes.
func chain(t testing.TB, nodes ...any) []*sequence.ChainNode {
	t.Helper()
	out := make([]*sequence.ChainNode, 0, len(nodes))
	for _, n := range nodes {
		switch v := n.(type) {
		case *sequence.ChainNode:
			out = append(out, v)
		case sequence.RecursiveExecutable:
			out = append(out, &sequence.ChainNode{RE: v})
		case sequence.Executable:
			out = append(out, &sequence.ChainNode{E: v})
		default:
			t.Fatalf("cannot put %T in a chain", n)
		}
	}
	return out
}

// acceptIfResp is `- matches: has_resp / exec: accept`.
func acceptIfResp() *sequence.ChainNode {
	return &sequence.ChainNode{
		Matches: []sequence.Matcher{sequence.MatchFunc(func(_ context.Context, qCtx *query_context.Context) (bool, error) {
			return qCtx.R() != nil, nil
		})},
		RE: sequence.ActionAccept{},
	}
}

type result struct {
	reply   *dns.Msg
	err     error
	elapsed time.Duration
}

// blocked reports whether the client got the empty reply.
func (r result) blocked(qtype uint16) bool {
	return r.err == nil && r.reply != nil && r.reply.Rcode == dns.RcodeSuccess && !msgAnsHasRR(r.reply, qtype)
}

// passed reports whether the client got the records it asked for.
func (r result) passed(qtype uint16) bool {
	return r.err == nil && r.reply != nil && msgAnsHasRR(r.reply, qtype)
}

func query(ctx context.Context, nodes []*sequence.ChainNode, name string, qtype uint16) result {
	q := new(dns.Msg)
	q.SetQuestion(name, qtype)
	qCtx := query_context.NewContext(q)
	w := sequence.NewChainWalker(nodes, nil)
	start := time.Now()
	err := w.ExecNext(ctx, qCtx)
	return result{reply: qCtx.R(), err: err, elapsed: time.Since(start)}
}

func mustSetup(t testing.TB, args string) *Selector {
	t.Helper()
	v, err := setupPreferProbe(sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop()), args)
	if err != nil {
		t.Fatal(err)
	}
	s := v.(*Selector)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func other(qtype uint16) uint16 {
	if qtype == dns.TypeA {
		return dns.TypeAAAA
	}
	return dns.TypeA
}

// waitIdle returns when no sub query has been running for a little while.
func waitIdle(t testing.TB, busy ...*atomic.Int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	quietSince := time.Time{}
	for time.Now().Before(deadline) {
		idle := true
		for _, b := range busy {
			if b.Load() != 0 {
				idle = false
			}
		}
		switch {
		case !idle:
			quietSince = time.Time{}
		case quietSince.IsZero():
			quietSince = time.Now()
		case time.Since(quietSince) > 30*time.Millisecond:
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("sub queries did not finish")
}

func TestQuickSetupArgs(t *testing.T) {
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())
	good := []struct {
		args    string
		prefer  uint16
		timeout time.Duration
	}{
		{"ipv4", dns.TypeA, defaultTimeout},
		{"ipv6", dns.TypeAAAA, defaultTimeout},
		{"ipv4 1s", dns.TypeA, time.Second},
		{"  ipv6   300ms ", dns.TypeAAAA, 300 * time.Millisecond},
		{"ipv4 1.5s", dns.TypeA, 1500 * time.Millisecond},
		{"ipv4 4999ms", dns.TypeA, 4999 * time.Millisecond}, // just under the time mosdns gives a query
	}
	for _, tc := range good {
		v, err := setupPreferProbe(bq, tc.args)
		if err != nil {
			t.Errorf("%q: %v", tc.args, err)
			continue
		}
		s := v.(*Selector)
		if s.prefer != tc.prefer || s.timeout != tc.timeout {
			t.Errorf("%q: prefer=%d timeout=%v", tc.args, s.prefer, s.timeout)
		}
		_ = s.Close()
	}
	for _, args := range []string{"", "ipv5", "IPv4", "4", "ipv4 500", "ipv4 0s", "ipv4 -1s", "ipv4 soon", "ipv4 1s 2s"} {
		if v, err := setupPreferProbe(bq, args); err == nil {
			_ = v.(*Selector).Close()
			t.Errorf("%q was accepted", args)
		}
	}
	// A timeout that can never run out is refused, and the error says why.
	for _, args := range []string{"ipv4 5s", "ipv4 5000ms", "ipv6 10s", "ipv4 1h"} {
		v, err := setupPreferProbe(bq, args)
		if err == nil {
			_ = v.(*Selector).Close()
			t.Errorf("%q was accepted", args)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, "5s") || !strings.Contains(msg, "less than") {
			t.Errorf("%q: the error does not explain the limit: %v", args, err)
		}
	}

	if _, err := setupProbeDone(bq, ""); err != nil {
		t.Errorf("probe_done: %v", err)
	}
	if _, err := setupProbeDone(bq, "now"); err == nil {
		t.Error("probe_done accepted an argument")
	}
	for _, typ := range []string{"prefer_probe", "probe_done"} {
		if sequence.GetExecQuickSetup(typ) == nil {
			t.Errorf("%s is not registered", typ)
		}
	}
}

// The decision table, for both preferences, with and without probe_done.
func TestDecisionTable(t *testing.T) {
	for _, family := range []string{"ipv4", "ipv6"} {
		for _, withProbeDone := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/probe_done=%v", family, withProbeDone), func(t *testing.T) {
				s := mustSetup(t, family)
				prefer, nonPrefer := s.prefer, other(s.prefer)
				d := newFakeDNS()
				d.a["dual."], d.aaaa["dual."] = true, true
				set := map[uint16]map[string]bool{dns.TypeA: d.a, dns.TypeAAAA: d.aaaa}
				set[prefer]["only-preferred."] = true
				set[nonPrefer]["only-other."] = true
				set[nonPrefer]["preferred-fails."] = true
				d.fail["preferred-fails. "+dns.TypeToString[prefer]] = true

				build := func(sel *Selector) []*sequence.ChainNode {
					if withProbeDone {
						return chain(t, sel, d, probeDone{})
					}
					return chain(t, sel, d)
				}
				c := build(s)
				ctx := context.Background()

				// The preferred type is never touched.
				if r := query(ctx, c, "dual.", prefer); !r.passed(prefer) {
					t.Errorf("preferred type of a dual name: %+v", r)
				}
				if r := query(ctx, c, "only-other.", prefer); r.err != nil || r.reply == nil || len(r.reply.Answer) != 0 {
					t.Errorf("preferred type of a name without it: %+v", r)
				}
				// Other qtypes pass straight through.
				if r := query(ctx, c, "dual.", dns.TypeMX); r.err != nil || r.reply == nil {
					t.Errorf("unrelated qtype: %+v", r)
				}

				// The other type is blocked exactly when the preferred one exists.
				c = build(mustSetup(t, family)) // a selector that remembers nothing yet
				if r := query(ctx, c, "dual.", nonPrefer); !r.blocked(nonPrefer) {
					t.Errorf("other type of a dual name was not blocked: %+v", r)
				}
				if r := query(ctx, c, "only-preferred.", nonPrefer); !r.blocked(nonPrefer) {
					t.Errorf("other type of a preferred-only name: %+v", r)
				}
				if r := query(ctx, c, "only-other.", nonPrefer); !r.passed(nonPrefer) {
					t.Errorf("other type of a name without the preferred one was blocked: %+v", r)
				}

				// A failing lookup of the preferred type lets the other one through.
				if r := query(ctx, c, "preferred-fails.", nonPrefer); !r.passed(nonPrefer) {
					t.Errorf("other type was not passed when the reference query failed: %+v", r)
				}
			})
		}
	}
}

// The point of the plugin: with probe_done the decision does not wait for
// what comes after it, and the reference query still runs to the end.
func TestDecidesAtProbeDone(t *testing.T) {
	for _, family := range []string{"ipv4", "ipv6"} {
		t.Run(family, func(t *testing.T) {
			s := mustSetup(t, family)
			prefer, nonPrefer := s.prefer, other(s.prefer)
			d := newFakeDNS()
			d.a["dual."], d.aaaa["dual."] = true, true
			h := &holder{holdType: prefer, d: 300 * time.Millisecond}
			c := chain(t, s, d, probeDone{}, h)

			r := query(context.Background(), c, "dual.", nonPrefer)
			if !r.blocked(nonPrefer) {
				t.Fatalf("not blocked: %+v", r)
			}
			if r.elapsed > 150*time.Millisecond {
				t.Fatalf("decision took %v: it waited for the node after probe_done", r.elapsed)
			}
			if h.held.Load() != 0 {
				t.Fatal("the hold had already finished; the test proves nothing")
			}
			// The reference query is not cut short: it goes through the hold.
			waitIdle(t, &d.inflight, &h.inflight)
			if h.held.Load() != 1 {
				t.Fatalf("reference query did not run to the end: held=%d", h.held.Load())
			}
		})
	}
}

// Without probe_done there is only the end of the sequence to go by, which is
// what prefer_ipv4 does. Run both on the same sequence and compare.
func TestWithoutProbeDoneBehavesLikePreferIPv4(t *testing.T) {
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())
	for _, hold := range []time.Duration{0, 250 * time.Millisecond, 800 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			run := func(sel sequence.RecursiveExecutable) result {
				d := newFakeDNS()
				d.a["dual."], d.aaaa["dual."] = true, true
				h := &holder{holdType: dns.TypeA, d: hold}
				r := query(context.Background(), chain(t, sel, d, h), "dual.", dns.TypeAAAA)
				waitIdle(t, &d.inflight, &h.inflight)
				return r
			}
			upstream := dual_selector.NewPreferIpv4(bq)
			defer upstream.Close()
			want, got := run(upstream), run(mustSetup(t, "ipv4"))

			if want.blocked(dns.TypeAAAA) != got.blocked(dns.TypeAAAA) || want.passed(dns.TypeAAAA) != got.passed(dns.TypeAAAA) {
				t.Fatalf("prefer_ipv4 blocked=%v passed=%v, prefer_probe blocked=%v passed=%v",
					want.blocked(dns.TypeAAAA), want.passed(dns.TypeAAAA), got.blocked(dns.TypeAAAA), got.passed(dns.TypeAAAA))
			}
			if diff := (got.elapsed - want.elapsed).Abs(); diff > 100*time.Millisecond {
				t.Fatalf("prefer_ipv4 answered after %v, prefer_probe after %v", want.elapsed, got.elapsed)
			}
			// 800ms is past the 500ms both wait: the AAAA goes through.
			if wantPassed := hold > defaultTimeout; got.passed(dns.TypeAAAA) != wantPassed {
				t.Fatalf("hold %v: passed=%v", hold, got.passed(dns.TypeAAAA))
			}
		})
	}
}

// With probe_done the timeout only has to cover the DNS lookup of the
// preferred type, whatever the hold after it is.
func TestTimeout(t *testing.T) {
	cases := []struct {
		name        string
		args        string
		lookup      time.Duration // of the preferred type
		wantBlocked bool
		wantAfter   time.Duration
	}{
		{"default, lookup in time", "ipv4", 250 * time.Millisecond, true, 250 * time.Millisecond},
		{"default, lookup too slow", "ipv4", 900 * time.Millisecond, false, 500 * time.Millisecond},
		{"explicit 1s, same lookup now in time", "ipv4 1s", 900 * time.Millisecond, true, 900 * time.Millisecond},
		{"explicit 100ms, lookup too slow", "ipv4 100ms", 250 * time.Millisecond, false, 100 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := mustSetup(t, tc.args)
			d := newFakeDNS()
			d.a["dual."], d.aaaa["dual."] = true, true
			d.latency[dns.TypeA] = tc.lookup
			// A long hold after probe_done must not count against the timeout.
			h := &holder{holdType: dns.TypeA, d: 2 * time.Second}
			r := query(context.Background(), chain(t, s, d, probeDone{}, h), "dual.", dns.TypeAAAA)

			if r.blocked(dns.TypeAAAA) != tc.wantBlocked || r.passed(dns.TypeAAAA) == tc.wantBlocked {
				t.Fatalf("blocked=%v passed=%v", r.blocked(dns.TypeAAAA), r.passed(dns.TypeAAAA))
			}
			if d := (r.elapsed - tc.wantAfter).Abs(); d > 120*time.Millisecond {
				t.Fatalf("answered after %v, want about %v", r.elapsed, tc.wantAfter)
			}
		})
	}
}

// The timeout is not cut short behind the user's back. When the query's own
// deadline comes before the timeout has run out, the query ends with the
// context's error, exactly as it does with prefer_ipv4, and the server
// answers SERVFAIL.
func TestQueryDeadlineEndsTheWaitAsWithPreferIPv4(t *testing.T) {
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())
	const deadline = 700 * time.Millisecond
	run := func(sel sequence.RecursiveExecutable) result {
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		// The AAAA reply is ready after 400ms; 500ms more would be 900ms.
		d.latency[dns.TypeAAAA] = 400 * time.Millisecond
		d.latency[dns.TypeA] = 2 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		r := query(ctx, chain(t, sel, d, probeDone{}), "dual.", dns.TypeAAAA)
		waitIdle(t, &d.inflight)
		return r
	}
	upstream := dual_selector.NewPreferIpv4(bq)
	defer upstream.Close()
	for name, r := range map[string]result{"prefer_ipv4": run(upstream), "prefer_probe": run(mustSetup(t, "ipv4"))} {
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Errorf("%s: err=%v reply=%v, want the deadline's error", name, r.err, r.reply)
		}
		if (r.elapsed - deadline).Abs() > 120*time.Millisecond {
			t.Errorf("%s: returned after %v, the deadline was %v", name, r.elapsed, deadline)
		}
	}
}

// mosdnsQueryTimeout must be what a server really gives a query. The value
// it mirrors is private to pkg/server_handler, so this asks the handler every
// server plugin is built on. If this fails, upstream has changed the time
// (or made it configurable): update mosdnsQueryTimeout, the check in
// setupPreferProbe that uses it, and the README.
func TestMosdnsQueryTimeoutIsWhatServersGiveAQuery(t *testing.T) {
	var left time.Duration
	entry := sequence.ExecutableFunc(func(ctx context.Context, _ *query_context.Context) error {
		ddl, ok := ctx.Deadline()
		if !ok {
			t.Error("a query has no deadline")
		}
		left = time.Until(ddl)
		return nil
	})
	m := coremain.NewTestMosdnsWithPlugins(map[string]any{"entry": entry})
	h, err := server_utils.NewHandler(coremain.NewBP("server", m), "entry")
	if err != nil {
		t.Fatal(err)
	}
	q := new(dns.Msg)
	q.SetQuestion("x.", dns.TypeA)
	h.Handle(context.Background(), q, server.QueryMeta{}, func(m *dns.Msg) (*[]byte, error) {
		b, err := m.Pack()
		return &b, err
	})
	if (left - mosdnsQueryTimeout).Abs() > time.Second/2 {
		t.Fatalf("a server gives a query %v, mosdnsQueryTimeout is %v", left.Round(time.Millisecond), mosdnsQueryTimeout)
	}
}

// awaitVerdict: the verdict that comes while waiting decides, in time; no
// verdict counts as "has not" once the timeout is over, not before; and a
// client that gives up ends the wait with its error.
func TestAwaitVerdict(t *testing.T) {
	s := mustSetup(t, "ipv4 200ms")
	ctx := context.Background()

	for _, want := range []bool{true, false} {
		v := newVerdict(dns.TypeA)
		time.AfterFunc(50*time.Millisecond, func() { v.report(want) })
		start := time.Now()
		if has, cause := s.awaitVerdict(ctx, v); cause != nil || has != want {
			t.Fatalf("verdict %v while waiting: has=%v cause=%v", want, has, cause)
		}
		if took := time.Since(start); took > 150*time.Millisecond {
			t.Fatalf("a verdict after 50ms was noticed after %v", took)
		}
	}

	// One that is in already.
	v := newVerdict(dns.TypeA)
	v.report(true)
	if has, cause := s.awaitVerdict(ctx, v); cause != nil || !has {
		t.Fatalf("verdict already in: has=%v cause=%v", has, cause)
	}

	// None at all.
	start := time.Now()
	if has, cause := s.awaitVerdict(ctx, newVerdict(dns.TypeA)); cause != nil || has {
		t.Fatalf("no verdict: has=%v cause=%v", has, cause)
	}
	if took := time.Since(start); (took - 200*time.Millisecond).Abs() > 100*time.Millisecond {
		t.Fatalf("waited %v for a verdict, the timeout is 200ms", took)
	}

	// The client gives up while waiting.
	cancelled, cancel := context.WithCancel(ctx)
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	if _, cause := s.awaitVerdict(cancelled, newVerdict(dns.TypeA)); !errors.Is(cause, context.Canceled) {
		t.Fatalf("cancelled client: cause=%v", cause)
	}
	if took := time.Since(start); took > 150*time.Millisecond {
		t.Fatalf("a client that gave up after 50ms was noticed after %v", took)
	}
}

// A name without the preferred type: the original reply goes out as soon as
// both it and the verdict are there, in either order. The timeout plays no
// part.
func TestNoPreferredTypePassesWithoutWaitingForTheTimeout(t *testing.T) {
	for _, slow := range []uint16{dns.TypeA, dns.TypeAAAA} {
		t.Run("slow "+dns.TypeToString[slow], func(t *testing.T) {
			s := mustSetup(t, "ipv4 2s")
			d := newFakeDNS()
			d.aaaa["v6only."] = true
			d.latency[slow] = 200 * time.Millisecond
			r := query(context.Background(), chain(t, s, d, probeDone{}), "v6only.", dns.TypeAAAA)
			if !r.passed(dns.TypeAAAA) {
				t.Fatalf("%+v", r)
			}
			if (r.elapsed - 200*time.Millisecond).Abs() > 120*time.Millisecond {
				t.Fatalf("answered after %v, want about 200ms", r.elapsed)
			}
			waitIdle(t, &d.inflight)
		})
	}
}

// When the client gives up, Exec returns its error at once, at every stage;
// the sub queries are not cut short by that.
func TestClientGivesUp(t *testing.T) {
	cases := []struct {
		name      string
		hasA      bool
		latencyA  time.Duration
		latencyV6 time.Duration
	}{
		{"both lookups pending", true, 400 * time.Millisecond, 400 * time.Millisecond},
		{"original ready, verdict pending", true, 400 * time.Millisecond, 0},
		{"no preferred type, original pending", false, 0, 400 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := mustSetup(t, "ipv4 2s")
			d := newFakeDNS()
			d.a["x."], d.aaaa["x."] = tc.hasA, true
			d.latency[dns.TypeA], d.latency[dns.TypeAAAA] = tc.latencyA, tc.latencyV6
			h := &holder{holdType: dns.TypeA, d: 20 * time.Millisecond}

			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			r := query(ctx, chain(t, s, d, probeDone{}, h), "x.", dns.TypeAAAA)
			if !errors.Is(r.err, context.Canceled) {
				t.Fatalf("err=%v reply=%v", r.err, r.reply)
			}
			if (r.elapsed - 100*time.Millisecond).Abs() > 80*time.Millisecond {
				t.Fatalf("returned after %v, the client gave up after 100ms", r.elapsed)
			}
			waitIdle(t, &d.inflight, &h.inflight)
			if got := d.lookups(); got["x. A"] != 1 || got["x. AAAA"] != 1 {
				t.Fatalf("lookups %v", got)
			}
			if tc.hasA && h.held.Load() != 1 {
				t.Fatal("reference query did not run to the end")
			}
		})
	}
}

// As with prefer_ipv4, a name is remembered for knownTtl from the last reply
// of the preferred type that had records, and a reply without records neither
// adds nor renews anything.
func TestPreferredTypeReplyRenewsItsName(t *testing.T) {
	s := mustSetup(t, "ipv4")
	d := newFakeDNS()
	d.a["has-a."] = true
	c := chain(t, s, d, probeDone{})
	left := func(name key) time.Duration {
		t.Helper()
		_, e, ok := s.known.Get(name)
		if !ok {
			t.Fatalf("%s is not remembered", name)
		}
		return time.Until(e)
	}

	if r := query(context.Background(), c, "has-a.", dns.TypeA); !r.passed(dns.TypeA) {
		t.Fatalf("%+v", r)
	}
	if got := left("has-a."); got < knownTtl-time.Second || got > knownTtl {
		t.Fatalf("a new name is remembered for %v, want %v", got, knownTtl)
	}

	// An entry about to expire is renewed by the next reply.
	s.known.Store("has-a.", true, time.Now().Add(5*time.Second))
	if r := query(context.Background(), c, "has-a.", dns.TypeA); !r.passed(dns.TypeA) {
		t.Fatalf("%+v", r)
	}
	if got := left("has-a."); got < knownTtl-time.Second {
		t.Fatalf("a reply of the preferred type did not renew its name: %v left", got)
	}

	if r := query(context.Background(), c, "no-a.", dns.TypeA); r.err != nil || r.reply == nil || len(r.reply.Answer) != 0 {
		t.Fatalf("%+v", r)
	}
	if _, _, ok := s.known.Get("no-a."); ok {
		t.Fatal("a name without records of the preferred type was remembered")
	}
}

// A remembered name is answered without running anything.
func TestKnownNameSkipsTheSequence(t *testing.T) {
	t.Run("learned from a blocked query", func(t *testing.T) {
		s := mustSetup(t, "ipv4")
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		c := chain(t, s, d, probeDone{})
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		waitIdle(t, &d.inflight)
		before := d.lookups()
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) || r.elapsed > 50*time.Millisecond {
			t.Fatalf("%+v", r)
		}
		waitIdle(t, &d.inflight)
		if after := d.lookups(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("a remembered name still hit the resolver: %v -> %v", before, after)
		}
	})
	t.Run("learned when the verdict is read, not when the reference query ends", func(t *testing.T) {
		s := mustSetup(t, "ipv4")
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		h := &holder{holdType: dns.TypeA, d: 400 * time.Millisecond}
		c := chain(t, s, d, probeDone{}, h)
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		// The reference query is still held. A second query must not start
		// another one.
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		if h.held.Load() != 0 {
			t.Fatal("the hold had already finished; the test proves nothing")
		}
		waitIdle(t, &d.inflight, &h.inflight)
		if got := d.lookups(); got["dual. A"] != 1 || got["dual. AAAA"] != 1 {
			t.Fatalf("the second query was not answered from memory: lookups %v", got)
		}
	})
	t.Run("learned from a preferred-type query", func(t *testing.T) {
		s := mustSetup(t, "ipv4")
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		c := chain(t, s, d, probeDone{})
		if r := query(context.Background(), c, "dual.", dns.TypeA); !r.passed(dns.TypeA) {
			t.Fatalf("%+v", r)
		}
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		if got := d.lookups(); len(got) != 1 || got["dual. A"] != 1 {
			t.Fatalf("lookups %v", got)
		}
	})
	t.Run("learned from a verdict that came after the timeout", func(t *testing.T) {
		s := mustSetup(t, "ipv4 50ms")
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		d.latency[dns.TypeA] = 200 * time.Millisecond
		c := chain(t, s, d, probeDone{})
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.passed(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		waitIdle(t, &d.inflight)
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("late verdict was not remembered: %+v", r)
		}
	})
	t.Run("learned from a verdict the client did not wait for", func(t *testing.T) {
		s := mustSetup(t, "ipv4")
		d := newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		d.latency[dns.TypeA], d.latency[dns.TypeAAAA] = 150*time.Millisecond, 150*time.Millisecond
		c := chain(t, s, d, probeDone{})
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		if r := query(ctx, c, "dual.", dns.TypeAAAA); !errors.Is(r.err, context.Canceled) {
			t.Fatalf("%+v", r)
		}
		waitIdle(t, &d.inflight)
		if r := query(context.Background(), c, "dual.", dns.TypeAAAA); !r.blocked(dns.TypeAAAA) || r.elapsed > 50*time.Millisecond {
			t.Fatalf("verdict was not remembered: %+v", r)
		}
	})
	t.Run("not learned from a name without the preferred type", func(t *testing.T) {
		s := mustSetup(t, "ipv4")
		d := newFakeDNS()
		d.aaaa["v6only."] = true
		c := chain(t, s, d, probeDone{})
		for i := 1; i <= 2; i++ {
			if r := query(context.Background(), c, "v6only.", dns.TypeAAAA); !r.passed(dns.TypeAAAA) {
				t.Fatalf("%+v", r)
			}
			waitIdle(t, &d.inflight)
			if got := d.lookups(); got["v6only. A"] != i || got["v6only. AAAA"] != i {
				t.Fatalf("after %d queries: lookups %v", i, got)
			}
		}
		if n := s.known.Len(); n != 0 {
			t.Fatalf("%d names remembered", n)
		}
	})
}

// The sub queries are separate copies: the client's question is not changed
// and the original query never carries a verdict.
func TestSubQueriesAreIsolated(t *testing.T) {
	s := mustSetup(t, "ipv4")
	d := newFakeDNS()
	d.a["dual."], d.aaaa["dual."] = true, true
	var sawVerdict atomic.Int64
	spy := sequence.ExecutableFunc(func(_ context.Context, qCtx *query_context.Context) error {
		if _, ok := qCtx.GetValue(verdictKey); ok {
			if qCtx.QQuestion().Qtype != dns.TypeA {
				sawVerdict.Add(100) // a verdict on the original query
			}
			sawVerdict.Add(1)
		}
		return nil
	})

	q := new(dns.Msg)
	q.SetQuestion("dual.", dns.TypeAAAA)
	qCtx := query_context.NewContext(q)
	w := sequence.NewChainWalker(chain(t, s, spy, d, probeDone{}), nil)
	if err := w.ExecNext(context.Background(), qCtx); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, &d.inflight)
	if got := qCtx.QQuestion().Qtype; got != dns.TypeAAAA {
		t.Fatalf("client question changed to %d", got)
	}
	if _, ok := qCtx.GetValue(verdictKey); ok {
		t.Fatal("client query context carries a verdict")
	}
	if got := sawVerdict.Load(); got != 1 {
		t.Fatalf("verdict seen %d times; want once, on the reference query only", got)
	}
}

// Many clients at once, through a real cache and a node that holds A replies:
// every query gets the answer the decision table says, whatever the
// interleaving. Run with -race this is also the data race check of the whole
// path, the copies the cache makes included.
func TestConcurrentQueriesGetConsistentAnswers(t *testing.T) {
	const names, workers, perWorker = 60, 16, 150
	for _, family := range []string{"ipv4", "ipv6"} {
		t.Run(family, func(t *testing.T) {
			s := mustSetup(t, family)
			prefer, nonPrefer := s.prefer, other(s.prefer)
			d := newFakeDNS()
			d.ttl = 1 // so that the second round below finds every cache entry expired
			d.latency[dns.TypeA], d.latency[dns.TypeAAAA] = time.Millisecond, 2*time.Millisecond
			set := map[uint16]map[string]bool{dns.TypeA: d.a, dns.TypeAAAA: d.aaaa}
			for i := 0; i < names; i++ {
				switch i % 3 {
				case 0:
					d.a[fmt.Sprintf("dual%d.", i)], d.aaaa[fmt.Sprintf("dual%d.", i)] = true, true
				case 1:
					set[prefer][fmt.Sprintf("preferred%d.", i)] = true
				case 2:
					set[nonPrefer][fmt.Sprintf("other%d.", i)] = true
				}
			}
			kinds := []string{"dual", "preferred", "other"}
			h := &holder{holdType: prefer, d: 3 * time.Millisecond}
			dnsCache := cacheplugin.NewCache(&cacheplugin.Args{Size: 1024, LazyCacheTTL: 3600}, cacheplugin.Opts{})
			defer dnsCache.Close()

			round := func(sel *Selector) {
				c := chain(t, sel, dnsCache, acceptIfResp(), d, probeDone{}, h)
				var wg sync.WaitGroup
				errs := make(chan string, workers*perWorker)
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						for j := 0; j < perWorker; j++ {
							i := (w*7 + j*13) % names
							name := fmt.Sprintf("%s%d.", kinds[i%3], i)
							qtype := prefer
							if (w+j)%2 == 0 {
								qtype = nonPrefer
							}
							r := query(context.Background(), c, name, qtype)
							var ok bool
							switch {
							case qtype == prefer:
								// Never touched: records if the name has them, an empty reply otherwise.
								ok = r.err == nil && r.reply != nil && msgAnsHasRR(r.reply, prefer) == set[prefer][name]
							case set[prefer][name]:
								ok = r.blocked(nonPrefer)
							default:
								ok = r.passed(nonPrefer)
							}
							if !ok {
								errs <- fmt.Sprintf("%s %s: err=%v reply=%v", name, dns.TypeToString[qtype], r.err, r.reply)
							}
						}
					}(w)
				}
				wg.Wait()
				close(errs)
				for e := range errs {
					t.Error(e)
				}
				waitIdle(t, &d.inflight, &h.inflight)
			}

			// Nothing is cached and the selector knows no name.
			round(s)
			cold := d.lookups()

			// Every cache entry is now expired but kept, and a selector that
			// knows no name asks again: its reference queries are answered
			// stale, and the cache refreshes each entry in the background on
			// a copy of the query, verdict included.
			time.Sleep(1200 * time.Millisecond)
			round(mustSetup(t, family))
			refreshed := 0
			for what, n := range d.lookups() {
				if n > cold[what] {
					refreshed++
				}
			}
			if refreshed == 0 {
				t.Fatal("the second round did not go through the lazy cache update")
			}
		})
	}
}

// Nothing is left running: not after answers, timeouts, failed lookups or
// clients that gave up, and not after the sequence is closed.
func TestNoGoroutineIsLeft(t *testing.T) {
	settle := func(want int) int {
		var n int
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if n = runtime.NumGoroutine(); n <= want {
				break
			}
		}
		return n
	}
	before := runtime.NumGoroutine()

	d := newFakeDNS()
	d.a["dual."], d.aaaa["dual."] = true, true
	d.aaaa["v6only."] = true
	d.aaaa["a-fails."] = true
	d.fail["a-fails. A"] = true
	d.a["slow-a."], d.aaaa["slow-a."] = true, true
	h := &holder{holdType: dns.TypeA, d: 20 * time.Millisecond}
	plugins := map[string]any{"forward": d, "hold": h}
	seq, err := sequence.NewSequence(sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(plugins), zap.NewNop()), []sequence.RuleArgs{
		{Exec: "prefer_probe ipv4 30ms"}, {Exec: "$forward"}, {Exec: "probe_done"}, {Exec: "$hold"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Per name latency is not something fakeDNS has; a slow A for one name is
	// enough to hit the timeout, and it is the only name queried that way.
	slow := sequence.ExecutableFunc(func(_ context.Context, qCtx *query_context.Context) error {
		if q := qCtx.QQuestion(); q.Name == "slow-a." && q.Qtype == dns.TypeA {
			time.Sleep(80 * time.Millisecond)
		}
		return nil
	})
	plugins["slow"] = slow
	seqSlow, err := sequence.NewSequence(sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(plugins), zap.NewNop()), []sequence.RuleArgs{
		{Exec: "prefer_probe ipv4 30ms"}, {Exec: "$slow"}, {Exec: "$forward"}, {Exec: "probe_done"}, {Exec: "$hold"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := []string{"dual.", "v6only.", "a-fails.", "slow-a."}[i%4]
			qtype := []uint16{dns.TypeAAAA, dns.TypeAAAA, dns.TypeA, dns.TypeMX}[(i/4)%4]
			ctx := context.Background()
			if i%5 == 0 { // a client that gives up almost at once
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Millisecond)
				defer cancel()
			}
			q := new(dns.Msg)
			q.SetQuestion(name, qtype)
			s := seq
			if name == "slow-a." {
				s = seqSlow
			}
			_ = s.Exec(ctx, query_context.NewContext(q))
		}(i)
	}
	wg.Wait()
	waitIdle(t, &d.inflight, &h.inflight)
	_ = seq.Close()
	_ = seqSlow.Close()

	if after := settle(before); after > before {
		buf := make([]byte, 1<<16)
		t.Fatalf("%d goroutines before, %d after:\n%s", before, after, buf[:runtime.Stack(buf, true)])
	}
}

// A query with more than one question is none of this plugin's business.
func TestMultiQuestionQueryPassesThrough(t *testing.T) {
	s := mustSetup(t, "ipv4")
	d := newFakeDNS()
	d.a["dual."], d.aaaa["dual."] = true, true
	q := new(dns.Msg)
	q.SetQuestion("dual.", dns.TypeAAAA)
	q.Question = append(q.Question, dns.Question{Name: "dual.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	qCtx := query_context.NewContext(q)
	w := sequence.NewChainWalker(chain(t, s, d, probeDone{}), nil)
	if err := w.ExecNext(context.Background(), qCtx); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, &d.inflight)
	if r := qCtx.R(); r == nil || !msgAnsHasRR(r, dns.TypeAAAA) {
		t.Fatalf("reply %v", r)
	}
	if got := d.lookups(); len(got) != 1 || got["dual. AAAA"] != 1 {
		t.Fatalf("lookups %v: a reference query was sent", got)
	}
}

// The sequences of a configuration, built from the text a user writes: the
// selector on top, a cache, and behind a goto the resolver, probe_done, and a
// node that holds A replies the way `$ros` does.
func TestConfiguredSequences(t *testing.T) {
	const hold = 300 * time.Millisecond
	type rule = sequence.RuleArgs
	build := func(t *testing.T, withProbeDone bool) (main *sequence.Sequence, d *fakeDNS, h *holder) {
		d = newFakeDNS()
		d.a["dual."], d.aaaa["dual."] = true, true
		d.aaaa["v6only."] = true
		d.latency[dns.TypeA], d.latency[dns.TypeAAAA] = 20*time.Millisecond, 20*time.Millisecond
		h = &holder{holdType: dns.TypeA, d: hold}
		dnsCache := cacheplugin.NewCache(&cacheplugin.Args{Size: 1024}, cacheplugin.Opts{})
		t.Cleanup(func() { _ = dnsCache.Close() })

		plugins := map[string]any{"forward": d, "ros": h, "cache": dnsCache}
		bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(plugins), zap.NewNop())
		add := func(tag string, rules ...rule) *sequence.Sequence {
			seq, err := sequence.NewSequence(bq, rules)
			if err != nil {
				t.Fatalf("%s: %v", tag, err)
			}
			t.Cleanup(func() { _ = seq.Close() })
			plugins[tag] = seq
			return seq
		}
		add("ttl_sequence", rule{Exec: "ttl 3600-14400"}, rule{Exec: "accept"})
		add("ros_sequence", rule{Exec: "$ros"}, rule{Exec: "goto ttl_sequence"})
		if withProbeDone {
			add("dns_query", rule{Exec: "$forward"}, rule{Exec: "probe_done"}, rule{Exec: "goto ros_sequence"})
		} else {
			add("dns_query", rule{Exec: "$forward"}, rule{Exec: "goto ros_sequence"})
		}
		main = add("main_sequence",
			rule{Exec: "prefer_probe ipv4 1s"},
			rule{Exec: "$cache"},
			rule{Matches: []string{"has_resp"}, Exec: "accept"},
			rule{Exec: "goto dns_query"},
		)
		return main, d, h
	}
	ask := func(seq *sequence.Sequence, name string, qtype uint16) result {
		q := new(dns.Msg)
		q.SetQuestion(name, qtype)
		qCtx := query_context.NewContext(q)
		start := time.Now()
		err := seq.Exec(context.Background(), qCtx)
		return result{reply: qCtx.R(), err: err, elapsed: time.Since(start)}
	}

	t.Run("with probe_done", func(t *testing.T) {
		main, d, h := build(t, true)

		// AAAA of a dual name: empty after the lookup, not after the hold.
		r := ask(main, "dual.", dns.TypeAAAA)
		if !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		if r.elapsed > hold/2 {
			t.Fatalf("AAAA answered after %v: it waited for the hold", r.elapsed)
		}
		// The A of the same name is held as before.
		r = ask(main, "dual.", dns.TypeA)
		if !r.passed(dns.TypeA) {
			t.Fatalf("%+v", r)
		}
		if r.elapsed < hold {
			t.Fatalf("A answered after %v, before the hold of %v was over", r.elapsed, hold)
		}
		if ttl := r.reply.Answer[0].Header().Ttl; ttl < 3600 || ttl > 14400 {
			t.Fatalf("ttl %d: the reply did not go through ttl_sequence", ttl)
		}
		waitIdle(t, &d.inflight, &h.inflight)
		// Both the reference A and the client's A went through the hold, and
		// the cache now has the name: no further lookup.
		if h.held.Load() != 2 {
			t.Fatalf("held=%d, want the reference A and the client's A", h.held.Load())
		}
		before := d.lookups()
		if before["dual. A"] != 2 || before["dual. AAAA"] != 1 {
			t.Fatalf("lookups %v", before)
		}
		if r := ask(main, "dual.", dns.TypeA); !r.passed(dns.TypeA) || r.elapsed > hold/2 {
			t.Fatalf("cached A: %+v", r)
		}
		if after := d.lookups(); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("a cached name hit the resolver: %v -> %v", before, after)
		}

		// A name without A is passed, at the speed of the lookup.
		r = ask(main, "v6only.", dns.TypeAAAA)
		if !r.passed(dns.TypeAAAA) || r.elapsed > hold/2 {
			t.Fatalf("%+v", r)
		}
		waitIdle(t, &d.inflight, &h.inflight)
	})

	t.Run("without probe_done", func(t *testing.T) {
		main, d, h := build(t, false)
		// Same result, but only once the reference A is through the hold.
		r := ask(main, "dual.", dns.TypeAAAA)
		if !r.blocked(dns.TypeAAAA) {
			t.Fatalf("%+v", r)
		}
		if r.elapsed < hold {
			t.Fatalf("AAAA answered after %v, before the hold of %v was over", r.elapsed, hold)
		}
		waitIdle(t, &d.inflight, &h.inflight)
	})
}

// With the fallback plugin, probe_done goes after the fallback line: it then
// reports the answer fallback chose. The branches run on copies that carry
// the verdict but pass no probe_done.
func TestProbeDoneAfterFallback(t *testing.T) {
	cases := []struct {
		name      string
		primary   func(d *fakeDNS)
		wantAbout time.Duration
	}{
		{"primary fails", func(d *fakeDNS) { d.fail["dual. A"], d.fail["dual. AAAA"] = true, true }, 0},
		{"primary slow", func(d *fakeDNS) {
			d.latency[dns.TypeA], d.latency[dns.TypeAAAA] = 400*time.Millisecond, 400*time.Millisecond
		}, 50 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			primary, secondary := newFakeDNS(), newFakeDNS()
			for _, d := range []*fakeDNS{primary, secondary} {
				d.a["dual."], d.aaaa["dual."] = true, true
			}
			tc.primary(primary)
			m := coremain.NewTestMosdnsWithPlugins(map[string]any{"primary": primary, "secondary": secondary})
			fb, err := fallback.Init(coremain.NewBP("fallback", m), &fallback.Args{Primary: "primary", Secondary: "secondary", Threshold: 50})
			if err != nil {
				t.Fatal(err)
			}
			s := mustSetup(t, "ipv4")
			h := &holder{holdType: dns.TypeA, d: 600 * time.Millisecond}
			c := chain(t, s, fb, probeDone{}, h)

			r := query(context.Background(), c, "dual.", dns.TypeAAAA)
			if !r.blocked(dns.TypeAAAA) {
				t.Fatalf("%+v", r)
			}
			if (r.elapsed - tc.wantAbout).Abs() > 150*time.Millisecond {
				t.Fatalf("answered after %v, want about %v", r.elapsed, tc.wantAbout)
			}
			waitIdle(t, &primary.inflight, &secondary.inflight, &h.inflight)
			if h.held.Load() != 1 {
				t.Fatalf("held=%d: the reference query did not run to the end", h.held.Load())
			}
		})
	}
}

func TestProbeDoneLeavesOtherQueriesAlone(t *testing.T) {
	q := new(dns.Msg)
	q.SetQuestion("x.", dns.TypeA)
	qCtx := query_context.NewContext(q)
	r := new(dns.Msg)
	r.SetReply(q)
	qCtx.SetResponse(r)
	if err := (probeDone{}).Exec(context.Background(), qCtx); err != nil {
		t.Fatal(err)
	}
	if qCtx.R() != r || qCtx.QQuestion().Qtype != dns.TypeA {
		t.Fatal("probe_done changed a plain query")
	}

	// A reference query that has no response yet reports nothing.
	v := newVerdict(dns.TypeA)
	ref := query_context.NewContext(q.Copy())
	ref.StoreValue(verdictKey, v)
	if err := (probeDone{}).Exec(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if v.state.Load() != verdictOpen || len(v.c) != 0 {
		t.Fatal("reported without a response")
	}

	// Once it has one, probe_done reports what is in it and leaves it alone.
	ref.SetResponse(r.Copy())
	before := ref.R()
	if err := (probeDone{}).Exec(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if ref.R() != before || ref.QQuestion().Qtype != dns.TypeA {
		t.Fatal("probe_done changed the reference query")
	}
	if v.state.Load() != verdictHasNot || len(v.c) != 1 || <-v.c {
		t.Fatal("an answer without A records was not reported as such")
	}
}

// Copies of a reference query (cache's lazy update, fallback) carry the same
// verdict and may report from other goroutines, at any time. Only the first
// report counts, and no reporter is ever left waiting for a reader.
func TestVerdictTakesTheFirstReportOnly(t *testing.T) {
	for round := 0; round < 200; round++ {
		v := newVerdict(dns.TypeA)
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				v.report(g%2 == round%2)
			}(g)
		}
		returned := make(chan struct{})
		go func() { wg.Wait(); close(returned) }()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: a reporter is stuck", round)
		}
		if len(v.c) != 1 {
			t.Fatalf("round %d: %d reports delivered", round, len(v.c))
		}
		has := <-v.c
		if state := v.state.Load(); (state == verdictHas) != has || state == verdictOpen {
			t.Fatalf("round %d: delivered %v, state %d", round, has, state)
		}
	}
}

// A positive verdict is claimed exactly once, however many ask; anything else
// is never claimed.
func TestVerdictIsClaimedOnce(t *testing.T) {
	for round := 0; round < 200; round++ {
		v := newVerdict(dns.TypeA)
		if v.claim() {
			t.Fatal("an open verdict was claimed")
		}
		has := round%2 == 0
		var claims atomic.Int64
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				if g == 0 {
					v.report(has)
				}
				if v.claim() {
					claims.Add(1)
				}
			}(g)
		}
		wg.Wait()
		if v.claim() {
			claims.Add(1)
		}
		if want := map[bool]int64{true: 1, false: 0}[has]; claims.Load() != want {
			t.Fatalf("round %d: verdict %v claimed %d times", round, has, claims.Load())
		}
	}
}

// Copies of a reference query that pass probe_done at the same time, the way
// the branches of a fallback would if probe_done were put inside them.
func TestConcurrentCopiesThroughProbeDone(t *testing.T) {
	s := mustSetup(t, "ipv4")
	d := newFakeDNS()
	d.a["dual."], d.aaaa["dual."] = true, true
	var running atomic.Int64
	fanOut := sequence.RecursiveExecutableFunc(func(ctx context.Context, qCtx *query_context.Context, next sequence.ChainWalker) error {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			running.Add(1)
			qCtxCopy := qCtx.Copy()
			go func() {
				defer wg.Done()
				defer running.Add(-1)
				_ = next.ExecNext(ctx, qCtxCopy)
			}()
		}
		wg.Wait()
		return next.ExecNext(ctx, qCtx)
	})
	for round := 0; round < 50; round++ {
		name := fmt.Sprintf("n%d.", round)
		d.a[name], d.aaaa[name] = true, true
	}
	c := chain(t, s, fanOut, d, probeDone{})
	for round := 0; round < 50; round++ {
		if r := query(context.Background(), c, fmt.Sprintf("n%d.", round), dns.TypeAAAA); !r.blocked(dns.TypeAAAA) {
			t.Fatalf("round %d: %+v", round, r)
		}
	}
	waitIdle(t, &d.inflight, &running)
}

// The DNS cache must see exactly what it sees with prefer_ipv4: the same
// lookups reach the resolver, the same entries are stored and refreshed, and
// the lazy cache serves and updates the same way. The scenario includes the
// case where the selector does not know a name the cache already has (as
// after a restart with a cache dump), so that reference queries meet fresh
// and expired cache entries.
func TestCacheSeesTheSameQueriesAsWithPreferIPv4(t *testing.T) {
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())

	type step struct {
		Reply   string         // what the client got
		Lookups map[string]int // cumulative upstream lookups after the step
	}
	scenario := func(t *testing.T, newSelector func() sequence.RecursiveExecutable) []step {
		d := newFakeDNS()
		d.ttl = 1 // entries expire after a second and become lazy-cache entries
		d.a["dual."], d.aaaa["dual."] = true, true
		d.aaaa["v6only."] = true
		h := &holder{holdType: dns.TypeA, d: 40 * time.Millisecond}
		dnsCache := cacheplugin.NewCache(&cacheplugin.Args{Size: 1024, LazyCacheTTL: 3600}, cacheplugin.Opts{})
		defer dnsCache.Close()

		var steps []step
		sel := newSelector()
		start := time.Now()
		ask := func(name string, qtype uint16) {
			c := chain(t, sel, dnsCache, acceptIfResp(), d, probeDone{}, h)
			r := query(context.Background(), c, name, qtype)
			waitIdle(t, &d.inflight, &h.inflight)
			reply := "error"
			if r.err == nil && r.reply != nil {
				reply = fmt.Sprintf("rcode=%d answers=%d", r.reply.Rcode, len(r.reply.Answer))
			}
			steps = append(steps, step{Reply: reply, Lookups: d.lookups()})
		}

		ask("dual.", dns.TypeAAAA)   // cold: reference A and AAAA both resolved and cached
		ask("dual.", dns.TypeA)      // served from the cache
		ask("dual.", dns.TypeAAAA)   // name remembered: nothing runs
		ask("v6only.", dns.TypeAAAA) // no A: AAAA passed
		ask("v6only.", dns.TypeAAAA) // AAAA from the cache, reference A looked up again

		sel = newSelector()        // the selector forgets, the cache does not
		ask("dual.", dns.TypeAAAA) // reference A and AAAA are fresh cache hits
		if took := time.Since(start); took > 900*time.Millisecond {
			t.Skipf("the steps before expiry took %v; too slow for the 1s TTL this scenario relies on", took)
		}

		time.Sleep(1200 * time.Millisecond) // every entry is now expired but lazily kept
		sel = newSelector()
		ask("dual.", dns.TypeAAAA) // both served stale, both refreshed in the background
		ask("dual.", dns.TypeA)    // fresh again after the lazy update
		ask("v6only.", dns.TypeAAAA)
		return steps
	}

	want := scenario(t, func() sequence.RecursiveExecutable { return dual_selector.NewPreferIpv4(bq) })
	got := scenario(t, func() sequence.RecursiveExecutable { return mustSetup(t, "ipv4") })

	if len(want) != len(got) {
		t.Fatalf("steps: %d vs %d", len(want), len(got))
	}
	for i := range want {
		t.Logf("step %d: %s  lookups %s", i, got[i].Reply, counts(got[i].Lookups))
		if want[i].Reply != got[i].Reply || !sameCounts(want[i].Lookups, got[i].Lookups) {
			t.Errorf("step %d differs\nprefer_ipv4:  %s %s\nprefer_probe: %s %s",
				i, want[i].Reply, counts(want[i].Lookups), got[i].Reply, counts(got[i].Lookups))
		}
	}
	// Guard against a scenario that exercises nothing: the lazy update must
	// really have refreshed both types of the dual name.
	last := got[len(got)-1].Lookups
	if last["dual. A"] != 2 || last["dual. AAAA"] != 2 {
		t.Fatalf("scenario did not go through the lazy update: %s", counts(last))
	}
}

func sameCounts(a, b map[string]int) bool { return counts(a) == counts(b) }

func counts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := ""
	for _, k := range keys {
		s += fmt.Sprintf("[%s]=%d ", k, m[k])
	}
	return s
}

// --- benchmarks: the paths every query takes must not cost more than with
// prefer_ipv4, and probe_done must be free for ordinary queries.

func benchChain(b *testing.B, sel sequence.RecursiveExecutable, withProbeDone bool) []*sequence.ChainNode {
	resolve := sequence.ExecutableFunc(func(_ context.Context, qCtx *query_context.Context) error {
		q := qCtx.QQuestion()
		r := new(dns.Msg)
		r.SetReply(qCtx.Q())
		hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 300}
		if q.Qtype == dns.TypeA {
			r.Answer = append(r.Answer, &dns.A{Hdr: hdr, A: net.IPv4(192, 0, 2, 1)})
		} else {
			r.Answer = append(r.Answer, &dns.AAAA{Hdr: hdr, AAAA: net.ParseIP("2001:db8::1")})
		}
		qCtx.SetResponse(r)
		return nil
	})
	if withProbeDone {
		return chain(b, sel, resolve, probeDone{})
	}
	return chain(b, sel, resolve)
}

func benchQuery(b *testing.B, nodes []*sequence.ChainNode, qtype uint16) {
	q := new(dns.Msg)
	q.SetQuestion("bench.", qtype)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		qCtx := query_context.NewContext(q.Copy())
		w := sequence.NewChainWalker(nodes, nil)
		if err := w.ExecNext(ctx, qCtx); err != nil {
			b.Fatal(err)
		}
	}
}

func benchSelectors(b *testing.B, f func(b *testing.B, sel sequence.RecursiveExecutable, withProbeDone bool)) {
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())
	b.Run("prefer_ipv4", func(b *testing.B) {
		s := dual_selector.NewPreferIpv4(bq)
		defer s.Close()
		f(b, s, false)
	})
	b.Run("prefer_probe", func(b *testing.B) {
		f(b, mustSetup(b, "ipv4"), true)
	})
	// Same sequence length as prefer_ipv4 above, to tell the selector's own
	// cost from that of one more node in the sequence.
	b.Run("prefer_probe_without_probe_done", func(b *testing.B) {
		f(b, mustSetup(b, "ipv4"), false)
	})
}

// An A query under prefer v4: straight through, the common case.
func BenchmarkPreferredTypeQuery(b *testing.B) {
	benchSelectors(b, func(b *testing.B, sel sequence.RecursiveExecutable, pd bool) {
		benchQuery(b, benchChain(b, sel, pd), dns.TypeA)
	})
}

// The same from all CPUs at once.
func BenchmarkPreferredTypeQueryParallel(b *testing.B) {
	benchSelectors(b, func(b *testing.B, sel sequence.RecursiveExecutable, pd bool) {
		c := benchChain(b, sel, pd)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			q := new(dns.Msg)
			q.SetQuestion("bench.", dns.TypeA)
			ctx := context.Background()
			for pb.Next() {
				qCtx := query_context.NewContext(q.Copy())
				w := sequence.NewChainWalker(c, nil)
				if err := w.ExecNext(ctx, qCtx); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}

// An AAAA query for a name already known to have A: answered on the spot.
func BenchmarkKnownNameQuery(b *testing.B) {
	benchSelectors(b, func(b *testing.B, sel sequence.RecursiveExecutable, pd bool) {
		c := benchChain(b, sel, pd)
		if r := query(context.Background(), c, "bench.", dns.TypeA); !r.passed(dns.TypeA) {
			b.Fatal("setup")
		}
		benchQuery(b, c, dns.TypeAAAA)
	})
}

// An AAAA query for an unknown name: reference and original run in parallel.
//
// Names repeat every `block` queries and the selector is replaced as often,
// so no name is ever known. The timer is stopped only then, not around every
// query: StopTimer stops the world, which would be most of what is measured.
func BenchmarkUnknownNameQuery(b *testing.B) {
	const block = 2048
	queries := make([]*dns.Msg, block)
	for i := range queries {
		queries[i] = new(dns.Msg)
		queries[i].SetQuestion(fmt.Sprintf("n%d.bench.", i), dns.TypeAAAA)
	}
	bq := sequence.NewBQ(coremain.NewTestMosdnsWithPlugins(nil), zap.NewNop())
	run := func(b *testing.B, newSel func() sequence.RecursiveExecutable, pd bool) {
		ctx := context.Background()
		var sel sequence.RecursiveExecutable
		var c []*sequence.ChainNode
		closeSel := func() {
			if sel != nil {
				_ = sel.(interface{ Close() error }).Close()
			}
		}
		defer closeSel()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if i%block == 0 {
				b.StopTimer()
				time.Sleep(2 * time.Millisecond) // let the sub queries of the last block finish
				closeSel()
				sel = newSel()
				c = benchChain(b, sel, pd)
				b.StartTimer()
			}
			qCtx := query_context.NewContext(queries[i%block].Copy())
			w := sequence.NewChainWalker(c, nil)
			if err := w.ExecNext(ctx, qCtx); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("prefer_ipv4", func(b *testing.B) {
		run(b, func() sequence.RecursiveExecutable { return dual_selector.NewPreferIpv4(bq) }, false)
	})
	newProbe := func() sequence.RecursiveExecutable {
		return newSelector(zap.NewNop(), dns.TypeA, defaultTimeout)
	}
	b.Run("prefer_probe", func(b *testing.B) { run(b, newProbe, true) })
	b.Run("prefer_probe_without_probe_done", func(b *testing.B) { run(b, newProbe, false) })
}

// probe_done on a query that is not a reference query.
func BenchmarkProbeDoneOrdinaryQuery(b *testing.B) {
	q := new(dns.Msg)
	q.SetQuestion("bench.", dns.TypeA)
	qCtx := query_context.NewContext(q)
	r := new(dns.Msg)
	r.SetReply(q)
	qCtx.SetResponse(r)
	ctx := context.Background()
	pd := probeDone{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := pd.Exec(ctx, qCtx); err != nil {
			b.Fatal(err)
		}
	}
}
