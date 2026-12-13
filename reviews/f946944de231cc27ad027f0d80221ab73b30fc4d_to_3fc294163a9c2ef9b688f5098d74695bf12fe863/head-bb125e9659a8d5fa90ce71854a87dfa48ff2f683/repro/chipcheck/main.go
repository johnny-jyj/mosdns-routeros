// chipcheck answers one question about a running mosdns with the routeros
// plugin in wait:true mode: at the moment a DNS answer is released to the
// client, is every /32 of that answer already forwarded by the new gateway?
//
// It is three things in one process:
//
//   - a fake upstream DNS server. A name carries its own answer:
//     <any>.i<offset>n<count>o<rot>.<anything> resolves to <count> addresses
//     starting at 198.18.0.0 + offset, rotated by <rot>. Nothing outside
//     198.18.0.0/15 is ever returned, so mosdns writes routes for test
//     addresses only.
//   - a client that sends bursts of A queries to mosdns the way a page load
//     does (25 names, 41 distinct addresses, some shared between names), or
//     one name at a time.
//   - a prober. The moment an answer arrives it sends UDP with TTL 2 to every
//     address in it, one probe per millisecond, the first one immediately.
//     The switch is hop 1, the gateway that the chip forwards to is hop 2 and
//     returns ICMP time exceeded. The probe's sequence number is its
//     destination port, so each ICMP error says which probe it answers. An
//     address is in the chip from the first probe that came back from the new
//     gateway. Silence and replies from the old gateway never count.
//
// The probes never get past the gateway. Sockets are bound to the LAN device.
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

var (
	flagDNS      = flag.String("dns", "127.0.0.1:5353", "mosdns address")
	flagListen   = flag.String("listen", "127.0.0.1:5454", "fake upstream listen address")
	flagDev      = flag.String("dev", "enp1s0f1np1", "device the probes are bound to")
	flagSrc      = flag.String("src", "192.168.20.240", "source address of the probes")
	flagNew      = flag.String("newgw", "192.168.8.1", "gateway the routes point to")
	flagOld      = flag.String("oldgw", "192.168.5.1", "gateway of the default route")
	flagMode     = flag.String("mode", "page", "page: 25 names at once; single: one name at a time; set: one name at a time, first through -dns2 (another gateway), then through -dns, which changes the gateway of the existing routes; serve: fake upstream only")
	flagDNS2     = flag.String("dns2", "127.0.0.1:5354", "set mode: mosdns listener whose routes go to the other gateway")
	flagRounds   = flag.Int("rounds", 10, "bursts (page) or names (single)")
	flagGap      = flag.Duration("gap", 300*time.Millisecond, "pause between rounds")
	flagBase     = flag.Int("base", 1024, "first address offset inside 198.18.0.0/15")
	flagUpDelay  = flag.Duration("updelay", 3*time.Millisecond, "fake upstream answer delay (uniform between half and one and a half of it)")
	flagInterval = flag.Duration("interval", time.Millisecond, "probe interval")
	flagMaxProbe = flag.Int("maxprobes", 3000, "probes per address before giving up")
	flagOut      = flag.String("out", "", "jsonl output file")
	flagLabel    = flag.String("label", "", "label copied into every record")
	flagSingleN  = flag.String("single-counts", "1,2,4,1,1,2", "addresses per name in single mode, cycled")
	flagNoCalib  = flag.Bool("nocalib", false, "skip the rate-limit calibration")
)

const (
	basePort = 33434
	testNet  = 0xC6120000 // 198.18.0.0
	testSize = 1 << 17    // /15
)

var nameRE = regexp.MustCompile(`(?:^|\.)i(\d+)n(\d+)o(\d+)\.`)

// ---------- fake upstream ----------

func answerFor(name string) []netip.Addr {
	m := nameRE.FindStringSubmatch(strings.ToLower(name))
	if m == nil {
		return nil
	}
	off, _ := strconv.Atoi(m[1])
	n, _ := strconv.Atoi(m[2])
	rot, _ := strconv.Atoi(m[3])
	if n < 1 || n > 16 || off < 1 || off+n >= testSize {
		return nil
	}
	out := make([]netip.Addr, n)
	for i := 0; i < n; i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(testNet+off+(i+rot)%n))
		out[i] = netip.AddrFrom4(b)
	}
	return out
}

func serveUpstream(addr string, delay time.Duration) (*dns.Server, error) {
	h := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		r := new(dns.Msg)
		r.SetReply(q)
		r.RecursionAvailable = true
		if len(q.Question) == 1 && q.Question[0].Qtype == dns.TypeA {
			for _, a := range answerFor(q.Question[0].Name) {
				r.Answer = append(r.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
					A:   a.AsSlice(),
				})
			}
			if len(r.Answer) == 0 {
				r.Rcode = dns.RcodeNameError
			}
		}
		if delay > 0 {
			time.Sleep(delay/2 + time.Duration(rand.Int63n(int64(delay))))
		}
		_ = w.WriteMsg(r)
	})
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	srv := &dns.Server{PacketConn: pc, Handler: h}
	go func() { _ = srv.ActivateAndServe() }()
	return srv, nil
}

// ---------- prober ----------

type probeResult struct {
	IP       string  `json:"ip"`
	ReadyMs  float64 `json:"ready_ms"`    // send time of the first probe forwarded by the new gateway, from the release of the answer; -1 if never
	FirstSeq int     `json:"first_seq"`   // its sequence number; 0 means the route was in the chip when the answer was released
	OldSeen  int     `json:"old_seen"`    // replies from the old gateway
	OldLast  float64 `json:"old_last_ms"` // send time of the last probe the old gateway answered; -1 if none
	NewSeen  int     `json:"new_seen"`
	Other    int     `json:"other_seen"`
	Sent     int     `json:"sent"`
	Timeout  bool    `json:"timeout"`
	Err      string  `json:"err,omitempty"`
}

type prober struct {
	dev      string
	src      [4]byte
	newGW    [4]byte
	oldGW    [4]byte
	interval time.Duration
	max      int
}

func (p *prober) socket() (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	fail := func(err error) (int, error) { unix.Close(fd); return -1, err }
	if err := unix.BindToDevice(fd, p.dev); err != nil {
		return fail(fmt.Errorf("bind to device: %w", err))
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_TTL, 2); err != nil {
		return fail(err)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVERR, 1); err != nil {
		return fail(err)
	}
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: p.src}); err != nil {
		return fail(fmt.Errorf("bind: %w", err))
	}
	return fd, nil
}

// probe sends one probe per interval to ip, the first one right now, until
// one comes back from the new gateway. rel is the moment the answer was
// released; all times in the result are relative to it. keepFor > 0 keeps
// probing for that long after the first new-gateway reply and returns how
// many replies each gateway sent in that time (rate-limit calibration).
func (p *prober) probe(ip netip.Addr, rel time.Time, keepFor time.Duration) (res probeResult, sustainedNew, sustainedOld int) {
	res = probeResult{IP: ip.String(), ReadyMs: -1, FirstSeq: -1, OldLast: -1}
	fd, err := p.socket()
	if err != nil {
		res.Err = err.Error()
		return
	}
	defer unix.Close(fd)

	dst := unix.SockaddrInet4{Addr: ip.As4()}
	sent := make([]time.Time, 0, 128)
	firstNew, lastOld := -1, -1
	var firstNewAt time.Time
	buf := make([]byte, 512)
	oob := make([]byte, 512)
	payload := []byte("chipcheck")

	drain := func() {
		for {
			_, oobn, _, from, err := unix.Recvmsg(fd, buf, oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
			if err != nil {
				return
			}
			sa, ok := from.(*unix.SockaddrInet4)
			if !ok {
				continue
			}
			seq := sa.Port - basePort
			if seq < 0 || seq >= len(sent) || sa.Addr != dst.Addr {
				continue
			}
			cmsgs, err := unix.ParseSocketControlMessage(oob[:oobn])
			if err != nil {
				continue
			}
			for _, c := range cmsgs {
				if c.Header.Level != unix.IPPROTO_IP || c.Header.Type != unix.IP_RECVERR || len(c.Data) < 24 {
					continue
				}
				// sock_extended_err (16 bytes): errno, origin, type, code...
				// followed by the sockaddr_in of the host that sent the ICMP.
				if c.Data[4] != unix.SO_EE_ORIGIN_ICMP || c.Data[5] != 11 {
					res.Other++
					continue
				}
				var off [4]byte
				copy(off[:], c.Data[20:24])
				switch off {
				case p.newGW:
					res.NewSeen++
					if firstNewAt.IsZero() {
						firstNewAt = time.Now()
					} else if keepFor > 0 {
						sustainedNew++
					}
					if firstNew < 0 || seq < firstNew {
						firstNew = seq
					}
				case p.oldGW:
					res.OldSeen++
					if seq > lastOld {
						lastOld = seq
					}
					if keepFor > 0 && !firstNewAt.IsZero() {
						sustainedOld++
					}
				default:
					res.Other++
				}
			}
		}
	}

	send := func(seq int) {
		dst.Port = basePort + seq
		sent = append(sent, time.Now())
		for try := 0; try < 4; try++ {
			// A pending ICMP error is reported once on the next call; the
			// retry then goes out.
			if err := unix.Sendto(fd, payload, 0, &dst); err == nil || err == unix.EAGAIN {
				return
			}
		}
	}

	// After the first new-gateway reply keep reading a little: a reply to an
	// earlier probe may still be on its way and would move firstNew down.
	const grace = 8 * time.Millisecond
	for seq := 0; ; seq++ {
		drain()
		if !firstNewAt.IsZero() && time.Since(firstNewAt) >= grace+keepFor {
			break
		}
		if firstNewAt.IsZero() || keepFor > 0 {
			if seq >= p.max {
				res.Timeout = firstNewAt.IsZero()
				break
			}
			send(seq)
		}
		next := rel.Add(time.Duration(seq+1) * p.interval)
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
	}
	res.Sent = len(sent)
	if firstNew >= 0 {
		res.FirstSeq = firstNew
		res.ReadyMs = ms(sent[firstNew].Sub(rel))
	}
	if lastOld >= 0 {
		res.OldLast = ms(sent[lastOld].Sub(rel))
	}
	return
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// ---------- client ----------

type nameSpec struct {
	name string
	n    int
}

// pageNames lays out one page load at address offset off: 25 names, 41
// distinct addresses. Five names share one set of four addresses in different
// record orders, two names share one address, the other 18 have 1, 2 or 4 of
// their own. These are the proportions of the page in huawei_hosts.txt.
func pageNames(run string, round, off int) []nameSpec {
	var out []nameSpec
	add := func(tag string, o, n, rot int) {
		out = append(out, nameSpec{fmt.Sprintf("%s.i%dn%do%d.r%d.%s.hwd.test.", tag, o, n, rot, round, run), n})
	}
	for k := 0; k < 5; k++ {
		add(fmt.Sprintf("a%d", k), off, 4, k%4)
	}
	for k := 0; k < 2; k++ {
		add(fmt.Sprintf("b%d", k), off+4, 1, 0)
	}
	o := off + 5
	for k, n := range []int{1, 2, 4, 1, 2, 2, 1, 2, 4, 1, 2, 2, 1, 2, 4, 1, 2, 2} {
		add(fmt.Sprintf("c%d", k), o, n, 0)
		o += n
	}
	return out
}

type answerRec struct {
	Kind    string        `json:"kind"`
	Label   string        `json:"label,omitempty"`
	Mode    string        `json:"mode"`
	Round   int           `json:"round"`
	Name    string        `json:"name"`
	DNSMs   float64       `json:"dns_ms"`
	Rcode   int           `json:"rcode"`
	Err     string        `json:"err,omitempty"`
	NeedMs  float64       `json:"need_ms"` // largest ready_ms of the answer: how much longer the answer should have been held
	Late    int           `json:"late"`    // addresses not in the chip when the answer was released
	Probes  []probeResult `json:"probes"`
	RelUnix float64       `json:"rel_unix"`
}

func query(server, name string) (ips []netip.Addr, rcode int, rel time.Time, took time.Duration, err error) {
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	conn, err := net.Dial("udp", server)
	if err != nil {
		return nil, 0, time.Time{}, 0, err
	}
	defer conn.Close()
	b, err := m.Pack()
	if err != nil {
		return nil, 0, time.Time{}, 0, err
	}
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	start := time.Now()
	if _, err = conn.Write(b); err != nil {
		return nil, 0, time.Time{}, 0, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	rel = time.Now()
	took = rel.Sub(start)
	if err != nil {
		return nil, 0, rel, took, err
	}
	r := new(dns.Msg)
	if err = r.Unpack(buf[:n]); err != nil {
		return nil, 0, rel, took, err
	}
	for _, rr := range r.Answer {
		if a, ok := rr.(*dns.A); ok {
			if ip, ok := netip.AddrFromSlice(a.A.To4()); ok {
				ips = append(ips, ip)
			}
		}
	}
	return ips, r.Rcode, rel, took, nil
}

func (p *prober) resolveAndProbe(mode string, round int, spec nameSpec) answerRec {
	rec := answerRec{Kind: "answer", Label: *flagLabel, Mode: mode, Round: round, Name: spec.name}
	ips, rcode, rel, took, err := query(*flagDNS, spec.name)
	rec.DNSMs, rec.Rcode, rec.RelUnix = ms(took), rcode, float64(rel.UnixMicro())/1e6
	if err != nil {
		rec.Err = err.Error()
		return rec
	}
	if len(ips) != spec.n {
		rec.Err = fmt.Sprintf("got %d addresses, want %d", len(ips), spec.n)
	}
	rec.Probes = make([]probeResult, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(i int, ip netip.Addr) {
			defer wg.Done()
			rec.Probes[i], _, _ = p.probe(ip, rel, 0)
		}(i, ip)
	}
	wg.Wait()
	for _, pr := range rec.Probes {
		if pr.FirstSeq != 0 {
			rec.Late++
		}
		if pr.ReadyMs > rec.NeedMs {
			rec.NeedMs = pr.ReadyMs
		}
		if pr.Timeout || pr.Err != "" {
			rec.NeedMs = -1
		}
	}
	return rec
}

func main() {
	flag.Parse()
	logf := func(format string, a ...any) {
		fmt.Printf("%s "+format+"\n", append([]any{time.Now().Format("15:04:05.000")}, a...)...)
	}
	srv, err := serveUpstream(*flagListen, *flagUpDelay)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake upstream:", err)
		os.Exit(1)
	}
	defer srv.Shutdown()
	if *flagMode == "serve" {
		logf("fake upstream on %s", *flagListen)
		select {}
	}

	p := &prober{
		dev:      *flagDev,
		src:      netip.MustParseAddr(*flagSrc).As4(),
		newGW:    netip.MustParseAddr(*flagNew).As4(),
		oldGW:    netip.MustParseAddr(*flagOld).As4(),
		interval: *flagInterval,
		max:      *flagMaxProbe,
	}
	var out *os.File
	if *flagOut != "" {
		if out, err = os.Create(*flagOut); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer out.Close()
	}
	var outMu sync.Mutex
	emit := func(v any) {
		if out == nil {
			return
		}
		b, _ := json.Marshal(v)
		outMu.Lock()
		out.Write(append(b, '\n'))
		outMu.Unlock()
	}
	run := fmt.Sprintf("x%d", time.Now().Unix()%1000000)

	// Self-test: an address nobody routes must be answered by the old
	// gateway. Anything else means the probes do not show what we think.
	{
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], testNet+1)
		pp := *p
		pp.max = 40
		res, _, _ := pp.probe(netip.AddrFrom4(b), time.Now(), 0)
		logf("selftest 198.18.0.1 without a route: old=%d new=%d other=%d sent=%d err=%q", res.OldSeen, res.NewSeen, res.Other, res.Sent, res.Err)
		if res.OldSeen == 0 || res.NewSeen != 0 {
			logf("selftest FAILED: the default path does not answer from %s; stopping", *flagOld)
			os.Exit(2)
		}
	}
	// Calibration: with a route in place the new gateway has to answer
	// about every probe, otherwise its ICMP rate limit hides the moment the
	// chip switches.
	base := *flagBase
	if !*flagNoCalib {
		spec := nameSpec{fmt.Sprintf("cal.i%dn1o0.%s.hwd.test.", base, run), 1}
		base += 8
		ips, _, rel, took, err := query(*flagDNS, spec.name)
		if err != nil || len(ips) != 1 {
			logf("calibration query failed: %v ips=%d; is mosdns running?", err, len(ips))
			os.Exit(2)
		}
		res, sNew, sOld := p.probe(ips[0], rel, 300*time.Millisecond)
		logf("calibration %s: dns=%.1fms ready=%.1fms old=%d; next 300ms: %d replies from %s, %d from %s",
			ips[0], ms(took), res.ReadyMs, res.OldSeen, sNew, *flagNew, sOld, *flagOld)
		emit(map[string]any{"kind": "calib", "label": *flagLabel, "dns_ms": ms(took), "ready_ms": res.ReadyMs, "sustained_new": sNew, "sustained_old": sOld})
		if sNew < 150 {
			logf("calibration FAILED: %s is rate limiting its ICMP; stopping", *flagNew)
			os.Exit(2)
		}
	}

	var (
		all      []answerRec
		allMu    sync.Mutex
		failures atomic.Int64
	)
	collect := func(rec answerRec) {
		emit(rec)
		if rec.Err != "" || rec.NeedMs < 0 {
			failures.Add(1)
		}
		allMu.Lock()
		all = append(all, rec)
		allMu.Unlock()
	}

	start := time.Now()
	switch *flagMode {
	case "page":
		for r := 0; r < *flagRounds; r++ {
			specs := pageNames(run, r, base+r*64)
			var wg sync.WaitGroup
			t0 := time.Now()
			for _, s := range specs {
				wg.Add(1)
				go func(s nameSpec) {
					defer wg.Done()
					collect(p.resolveAndProbe("page", r, s))
				}(s)
			}
			wg.Wait()
			allMu.Lock()
			recs := all[len(all)-len(specs):]
			late, probed, need, dmax := 0, 0, 0.0, 0.0
			for _, rec := range recs {
				late += rec.Late
				probed += len(rec.Probes)
				need = max(need, rec.NeedMs)
				dmax = max(dmax, rec.DNSMs)
			}
			allMu.Unlock()
			logf("page %3d: wall %4.0f ms, dns max %4.0f ms, addresses not in the chip at release %2d/%d, longest %5.1f ms",
				r, ms(time.Since(t0)), dmax, late, probed, need)
			time.Sleep(*flagGap)
		}
	case "single":
		var counts []int
		for _, s := range strings.Split(*flagSingleN, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 1 {
				fmt.Fprintln(os.Stderr, "bad -single-counts")
				os.Exit(2)
			}
			counts = append(counts, n)
		}
		o := base
		for r := 0; r < *flagRounds; r++ {
			n := counts[r%len(counts)]
			rec := p.resolveAndProbe("single", r, nameSpec{fmt.Sprintf("s.i%dn%do0.r%d.%s.hwd.test.", o, n, r, run), n})
			o += n
			collect(rec)
			if r%50 == 49 {
				logf("single %4d done", r+1)
			}
			time.Sleep(*flagGap)
		}
	case "set":
		// Each name is resolved through -dns2 first, which writes its routes
		// to the other gateway and waits for them. Then the same name through
		// -dns: with conflict: replace the plugin changes the gateway of the
		// existing routes with a set, and the probes show when the chip
		// follows.
		o := base
		for r := 0; r < *flagRounds; r++ {
			n := 1 + r%2
			spec := nameSpec{fmt.Sprintf("t.i%dn%do0.r%d.%s.hwd.test.", o, n, r, run), n}
			o += n
			if ips, _, _, _, err := query(*flagDNS2, spec.name); err != nil || len(ips) != n {
				logf("set %d: first query failed: %v", r, err)
				failures.Add(1)
				continue
			}
			time.Sleep(400 * time.Millisecond) // the first route is in the chip for certain
			collect(p.resolveAndProbe("set", r, spec))
			time.Sleep(*flagGap)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}

	// ---------- summary ----------
	var ready, need, dnsMs []float64
	addrs, late, lateAnswers, answers, timeouts := 0, 0, 0, 0, 0
	for _, rec := range all {
		if rec.Err != "" {
			continue
		}
		answers++
		dnsMs = append(dnsMs, rec.DNSMs)
		if rec.Late > 0 {
			lateAnswers++
		}
		need = append(need, rec.NeedMs)
		for _, pr := range rec.Probes {
			addrs++
			if pr.Timeout || pr.Err != "" {
				timeouts++
				continue
			}
			ready = append(ready, pr.ReadyMs)
			if pr.FirstSeq != 0 {
				late++
			}
		}
	}
	q := func(v []float64, p float64) float64 {
		if len(v) == 0 {
			return 0
		}
		s := append([]float64(nil), v...)
		sort.Float64s(s)
		return s[min(len(s)-1, int(p*float64(len(s))))]
	}
	sum := map[string]any{
		"kind": "summary", "label": *flagLabel, "mode": *flagMode, "rounds": *flagRounds,
		"answers": answers, "answers_late": lateAnswers, "addresses": addrs, "addresses_late": late,
		"probe_timeouts": timeouts, "failures": failures.Load(),
		"need_p50": q(need, .5), "need_p90": q(need, .9), "need_p99": q(need, .99), "need_max": q(need, 1),
		"ready_p50": q(ready, .5), "ready_p99": q(ready, .99), "ready_max": q(ready, 1),
		"dns_p50": q(dnsMs, .5), "dns_p90": q(dnsMs, .9), "dns_max": q(dnsMs, 1),
		"wall_s": time.Since(start).Seconds(),
	}
	emit(sum)
	logf("SUMMARY %s mode=%s: answers %d, released before every address was in the chip: %d (%.2f%%); addresses %d, not in the chip at release: %d (%.2f%%); probe timeouts %d; failures %d",
		*flagLabel, *flagMode, answers, lateAnswers, pct(lateAnswers, answers), addrs, late, pct(late, addrs), timeouts, failures.Load())
	logf("SUMMARY %s time still missing at release, per answer: p50 %.1f p90 %.1f p99 %.1f max %.1f ms; dns p50 %.1f p90 %.1f max %.1f ms",
		*flagLabel, q(need, .5), q(need, .9), q(need, .99), q(need, 1), q(dnsMs, .5), q(dnsMs, .9), q(dnsMs, 1))
	if failures.Load() > 0 {
		os.Exit(3)
	}
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}
