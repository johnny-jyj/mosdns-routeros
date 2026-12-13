//go:build linux

// A rewrite of ../chipcheck with the test network's device, addresses and
// gateways as options instead of defaults. It made the rounds whose labels
// start with "tool-" in evidence/device. The probing is the same; the output
// format differs. It was written for the same test network and has been run
// nowhere else: read ../../measuring-hw-delay.md before using either.
//
// It measures what the routeros plugin's hw_delay has to cover: when a
// wait:true DNS answer is released to the client, is every /32 of that
// answer already forwarded by the new gateway, and if not, how many
// milliseconds were still missing.
//
// It is three things in one process:
//
//   - a fake upstream DNS server for the mosdns under test. A test name
//     carries its own answer (see names.go) and every address is inside
//     198.18.0.0/15, so the plugin writes routes for unused addresses only.
//   - a client that asks mosdns for new names, one at a time or 25 at once.
//   - a prober. The moment an answer arrives it sends UDP datagrams with a
//     small TTL to every address in it, one per millisecond, the first one
//     immediately. The TTL runs out at the gateway the switch chip forwards
//     to, which returns ICMP time exceeded; nothing travels further. The
//     sequence number of a probe is its destination port, so every ICMP
//     error says which probe it answers. An address counts as forwarded by
//     the new route from the first probe that the gateway under test
//     answered. Silence and replies from anybody else never count.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"
)

var (
	flagDNS      = flag.String("dns", "127.0.0.1:5353", "address of the mosdns under test")
	flagListen   = flag.String("listen", "127.0.0.1:5454", "address the fake upstream listens on; mosdns must forward to it")
	flagGateway  = flag.String("gateway", "", "gateway the routes of the plugin under test point to (required)")
	flagTTL      = flag.Int("ttl", 2, "hop at which that gateway is, seen from this host (2: the switch is the only hop in between)")
	flagDev      = flag.String("dev", "", "bind the probes to this network device (needed when the default route of this host does not lead to the switch)")
	flagSrc      = flag.String("src", "", "source address of the probes")
	flagMode     = flag.String("mode", "single", "single: one new name at a time; burst: 25 new names at once")
	flagRounds   = flag.Int("rounds", 300, "names (single) or bursts (burst)")
	flagGap      = flag.Duration("gap", 100*time.Millisecond, "pause between rounds")
	flagBase     = flag.Int("base", 1024, "first address offset inside 198.18.0.0/15; a run uses up to 64 addresses per burst or 4 per name from here")
	flagInterval = flag.Duration("interval", time.Millisecond, "probe interval")
	flagUpDelay  = flag.Duration("updelay", 3*time.Millisecond, "answer delay of the fake upstream (uniform between half and one and a half of it)")
	flagOut      = flag.String("out", "", "write one JSON line per answer to this file")
)

const (
	basePort = 33434 // probe n goes to port basePort+n
	soEEICMP = 2     // SO_EE_ORIGIN_ICMP
	icmpTTLX = 11    // ICMP time exceeded
)

// ---------- fake upstream ----------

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
	IP string `json:"ip"`
	// ReadyMs is when the first probe that the gateway answered was sent,
	// counted from the release of the DNS answer; -1 if none was. FirstSeq
	// is that probe's number: 0 means the route was already in use when the
	// answer was released.
	ReadyMs  float64 `json:"ready_ms"`
	FirstSeq int     `json:"first_seq"`
	// Replies that did not come from the gateway under test, i.e. the path
	// the address took before, and when the last probe they answered was
	// sent.
	OtherSeen   int     `json:"other_seen"`
	OtherLastMs float64 `json:"other_last_ms"`
	Sent        int     `json:"sent"`
	Timeout     bool    `json:"timeout,omitempty"`
	Err         string  `json:"err,omitempty"`

	others map[netip.Addr]int // who those replies came from
}

type prober struct {
	dev      string
	src      *[4]byte
	gateway  [4]byte
	ttl      int
	interval time.Duration
	max      int // probes per address before giving up
}

func (p *prober) socket() (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	fail := func(err error) (int, error) { syscall.Close(fd); return -1, err }
	if p.dev != "" {
		if err := syscall.BindToDevice(fd, p.dev); err != nil {
			return fail(fmt.Errorf("bind to device %s: %w", p.dev, err))
		}
	}
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_TTL, p.ttl); err != nil {
		return fail(err)
	}
	// ICMP errors for an unconnected UDP socket are only delivered through
	// the error queue.
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_RECVERR, 1); err != nil {
		return fail(err)
	}
	if p.src != nil {
		if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: *p.src}); err != nil {
			return fail(fmt.Errorf("bind: %w", err))
		}
	}
	return fd, nil
}

// probe sends one probe per interval to ip, the first one right now, until
// the gateway answers one. rel is the moment the DNS answer was released;
// the times in the result are relative to it. With keepFor > 0 it goes on
// probing for that long after the gateway's first reply and returns how many
// more replies the gateway sent (to see whether it rate limits its ICMP).
func (p *prober) probe(ip netip.Addr, rel time.Time, keepFor time.Duration) (res probeResult, sustained int) {
	res = probeResult{IP: ip.String(), ReadyMs: -1, FirstSeq: -1, OtherLastMs: -1, others: map[netip.Addr]int{}}
	fd, err := p.socket()
	if err != nil {
		res.Err = err.Error()
		return
	}
	defer syscall.Close(fd)

	dst := syscall.SockaddrInet4{Addr: ip.As4()}
	sent := make([]time.Time, 0, 128)
	first, lastOther := -1, -1
	var firstAt time.Time
	buf := make([]byte, 512)
	oob := make([]byte, 512)
	payload := []byte("hwdelay-check")

	drain := func() {
		for {
			_, oobn, _, from, err := syscall.Recvmsg(fd, buf, oob, syscall.MSG_ERRQUEUE|syscall.MSG_DONTWAIT)
			if err != nil {
				return
			}
			// from is where the probe was going: it names the probe.
			sa, ok := from.(*syscall.SockaddrInet4)
			if !ok || sa.Addr != dst.Addr {
				continue
			}
			seq := sa.Port - basePort
			if seq < 0 || seq >= len(sent) {
				continue
			}
			cmsgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
			if err != nil {
				continue
			}
			for _, c := range cmsgs {
				// struct sock_extended_err (16 bytes: errno, origin, type,
				// code, ...) followed by the sockaddr_in of the host that
				// sent the ICMP error, its address at offset 20.
				if c.Header.Level != syscall.IPPROTO_IP || c.Header.Type != syscall.IP_RECVERR || len(c.Data) < 24 {
					continue
				}
				if c.Data[4] != soEEICMP || c.Data[5] != icmpTTLX {
					continue
				}
				var from4 [4]byte
				copy(from4[:], c.Data[20:24])
				if from4 == p.gateway {
					if firstAt.IsZero() {
						firstAt = time.Now()
					} else if keepFor > 0 {
						sustained++
					}
					if first < 0 || seq < first {
						first = seq
					}
					continue
				}
				res.OtherSeen++
				res.others[netip.AddrFrom4(from4)]++
				if seq > lastOther {
					lastOther = seq
				}
			}
		}
	}

	send := func(seq int) {
		dst.Port = basePort + seq
		sent = append(sent, time.Now())
		for try := 0; try < 4; try++ {
			// A pending ICMP error is reported once by the next call on the
			// socket; the retry then goes out.
			if err := syscall.Sendto(fd, payload, 0, &dst); err == nil || err == syscall.EAGAIN {
				return
			}
		}
	}

	// After the gateway's first reply keep reading for a moment: the reply
	// to an earlier probe may still be on its way and would move first down.
	const grace = 8 * time.Millisecond
	for seq := 0; ; seq++ {
		drain()
		if !firstAt.IsZero() && time.Since(firstAt) >= grace+keepFor {
			break
		}
		if firstAt.IsZero() || keepFor > 0 {
			if seq >= p.max {
				res.Timeout = firstAt.IsZero()
				break
			}
			send(seq)
		}
		if d := time.Until(rel.Add(time.Duration(seq+1) * p.interval)); d > 0 {
			time.Sleep(d)
		}
	}
	res.Sent = len(sent)
	if first >= 0 {
		res.FirstSeq = first
		res.ReadyMs = ms(sent[first].Sub(rel))
	}
	if lastOther >= 0 {
		res.OtherLastMs = ms(sent[lastOther].Sub(rel))
	}
	return
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// ---------- client ----------

type answerRec struct {
	Mode  string  `json:"mode"`
	Round int     `json:"round"`
	Name  string  `json:"name"`
	DNSMs float64 `json:"dns_ms"`
	Err   string  `json:"err,omitempty"`
	// NeedMs is the largest ReadyMs of the answer: how much longer it should
	// have been held. Late counts its addresses that were not yet forwarded
	// by the gateway when it was released.
	NeedMs float64       `json:"need_ms"`
	Late   int           `json:"late"`
	Probes []probeResult `json:"probes"`
}

func query(server, name string) (ips []netip.Addr, rel time.Time, took time.Duration, err error) {
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	b, err := m.Pack()
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	conn, err := net.Dial("udp", server)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	start := time.Now()
	if _, err = conn.Write(b); err != nil {
		return nil, time.Time{}, 0, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	rel = time.Now()
	took = rel.Sub(start)
	if err != nil {
		return nil, rel, took, err
	}
	r := new(dns.Msg)
	if err = r.Unpack(buf[:n]); err != nil {
		return nil, rel, took, err
	}
	for _, rr := range r.Answer {
		if a, ok := rr.(*dns.A); ok {
			if ip, ok := netip.AddrFromSlice(a.A.To4()); ok {
				ips = append(ips, ip)
			}
		}
	}
	return ips, rel, took, nil
}

func (p *prober) resolveAndProbe(mode string, round int, spec nameSpec) answerRec {
	rec := answerRec{Mode: mode, Round: round, Name: spec.name}
	ips, rel, took, err := query(*flagDNS, spec.name)
	rec.DNSMs = ms(took)
	if err != nil {
		rec.Err = err.Error()
		return rec
	}
	if len(ips) != spec.n {
		rec.Err = fmt.Sprintf("got %d addresses, want %d", len(ips), spec.n)
		return rec
	}
	rec.Probes = make([]probeResult, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec.Probes[i], _ = p.probe(ip, rel, 0)
		}()
	}
	wg.Wait()
	for _, pr := range rec.Probes {
		if pr.Timeout || pr.Err != "" {
			rec.Err = "probe of " + pr.IP + ": " + pr.Err
			if pr.Timeout {
				rec.Err = "probe of " + pr.IP + ": the gateway never answered"
			}
			continue
		}
		if pr.FirstSeq != 0 {
			rec.Late++
		}
		rec.NeedMs = max(rec.NeedMs, pr.ReadyMs)
	}
	return rec
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "hwdelay-check: "+format+"\n", a...)
	os.Exit(2)
}

func main() {
	flag.Parse()
	gw, err := netip.ParseAddr(*flagGateway)
	if err != nil || !gw.Is4() {
		fatalf("-gateway must be the IPv4 gateway of the routeros plugin under test")
	}
	if *flagTTL < 1 || *flagInterval <= 0 || *flagRounds < 1 || *flagBase < 16 {
		fatalf("-ttl and -rounds must be at least 1, -interval positive, -base at least 16")
	}
	perRound := 4
	if *flagMode == "burst" {
		perRound = burstStride
	} else if *flagMode != "single" {
		fatalf("-mode must be single or burst")
	}
	if *flagBase+8+*flagRounds*perRound >= testSize {
		fatalf("-base %d with %d rounds does not fit into 198.18.0.0/15", *flagBase, *flagRounds)
	}
	p := &prober{dev: *flagDev, gateway: gw.As4(), ttl: *flagTTL, interval: *flagInterval, max: int(3 * time.Second / *flagInterval)}
	if *flagSrc != "" {
		src, err := netip.ParseAddr(*flagSrc)
		if err != nil || !src.Is4() {
			fatalf("-src must be an IPv4 address")
		}
		a := src.As4()
		p.src = &a
	}
	logf := func(format string, a ...any) {
		fmt.Printf("%s "+format+"\n", append([]any{time.Now().Format("15:04:05.000")}, a...)...)
	}

	srv, err := serveUpstream(*flagListen, *flagUpDelay)
	if err != nil {
		fatalf("fake upstream: %v", err)
	}
	defer srv.Shutdown()

	var out *os.File
	if *flagOut != "" {
		if out, err = os.Create(*flagOut); err != nil {
			fatalf("%v", err)
		}
		defer out.Close()
	}
	run := fmt.Sprintf("x%d", time.Now().Unix()%1000000)
	base := *flagBase

	// Before any route: the address used next must not reach the gateway
	// under test, and somebody else on the path must answer the probes.
	// Otherwise the probes cannot tell the two paths apart.
	cal := testName("cal", base, 1, 0, 0, run)
	{
		pre := *p
		pre.max = 40
		res, _ := pre.probe(answerFor(cal.name)[0], time.Now(), 0)
		switch {
		case res.Err != "":
			fatalf("cannot probe: %s", res.Err)
		case res.FirstSeq >= 0:
			fatalf("%s already reaches %s without a new route. Either routes of an earlier run are still there "+
				"(restart the mosdns under test, or use another -base), or 198.18.0.0/15 is routed to %s anyway and this test cannot work.",
				res.IP, gw, gw)
		case res.OtherSeen == 0:
			fatalf("no ICMP time exceeded came back for %s with TTL %d. Check -ttl, -dev and -src, and that the hop the default route leads to answers.", res.IP, *flagTTL)
		}
		who := make([]string, 0, len(res.others))
		for a, n := range res.others {
			who = append(who, fmt.Sprintf("%s (%d)", a, n))
		}
		sort.Strings(who)
		logf("without a route, %s is answered by %v", res.IP, who)
	}
	// With a route: the gateway has to answer about every probe. If it rate
	// limits its ICMP errors, its silence would look like a route that is
	// not in the chip yet.
	{
		ips, rel, took, err := query(*flagDNS, cal.name)
		if err != nil || len(ips) != 1 {
			fatalf("the query for %s through %s failed (%v, %d addresses). Is mosdns running, and does it forward to %s?", cal.name, *flagDNS, err, len(ips), *flagListen)
		}
		const window = 300 * time.Millisecond
		res, sustained := p.probe(ips[0], rel, window)
		if res.FirstSeq < 0 {
			fatalf("%s never answered for %s after mosdns returned it. Is -gateway the gateway of the plugin, and does the plugin write the route?", gw, res.IP)
		}
		want := int(window / *flagInterval)
		logf("with a route (dns %.0f ms), %s answered %d of about %d probes in %s", ms(took), gw, sustained, want, window)
		if sustained < want/2 {
			fatalf("%s rate limits its ICMP errors, which would hide the moment the chip switches. On a Linux gateway: sysctl -w net.ipv4.icmp_ratelimit=0 (and restore it afterwards).", gw)
		}
		base += 8
	}

	var all []answerRec
	var mu sync.Mutex
	collect := func(rec answerRec) {
		mu.Lock()
		defer mu.Unlock()
		all = append(all, rec)
		if out != nil {
			b, _ := json.Marshal(rec)
			out.Write(append(b, '\n'))
		}
	}
	switch *flagMode {
	case "single":
		// One name after the other, with 1, 2 or 4 addresses.
		counts := []int{1, 2, 4, 1, 1, 2}
		o := base
		for r := 0; r < *flagRounds; r++ {
			n := counts[r%len(counts)]
			collect(p.resolveAndProbe("single", r, testName("s", o, n, 0, r, run)))
			o += n
			if (r+1)%100 == 0 {
				logf("%d names done", r+1)
			}
			time.Sleep(*flagGap)
		}
	case "burst":
		for r := 0; r < *flagRounds; r++ {
			var wg sync.WaitGroup
			for _, s := range burstNames(run, r, base+r*burstStride) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					collect(p.resolveAndProbe("burst", r, s))
				}()
			}
			wg.Wait()
			if (r+1)%20 == 0 {
				logf("%d bursts done", r+1)
			}
			time.Sleep(*flagGap)
		}
	}

	// ---------- summary ----------
	var need, dnsMs []float64
	worst := map[int]float64{} // per round
	addrs, late, failed := 0, 0, 0
	for _, rec := range all {
		if rec.Err != "" {
			failed++
			if failed <= 5 {
				fmt.Printf("failed: %s: %s\n", rec.Name, rec.Err)
			}
			continue
		}
		need = append(need, rec.NeedMs)
		dnsMs = append(dnsMs, rec.DNSMs)
		addrs += len(rec.Probes)
		if rec.Late > 0 {
			late++
		}
		worst[rec.Round] = max(worst[rec.Round], rec.NeedMs)
	}
	if len(need) == 0 {
		fatalf("no answer could be measured (%d failed)", failed)
	}
	sort.Float64s(need)
	sort.Float64s(dnsMs)
	q := func(v []float64, p float64) float64 { return v[min(len(v)-1, int(p*float64(len(v))))] }
	fmt.Printf("\nmode %s: %d answers, %d addresses\n", *flagMode, len(need), addrs)
	fmt.Printf("answers released before every address was forwarded by %s: %d (%.2f%%)\n", gw, late, 100*float64(late)/float64(len(need)))
	fmt.Printf("time still missing at release, per answer: median %.1f ms, p99 %.1f ms, largest %.1f ms\n", q(need, .5), q(need, .99), need[len(need)-1])
	if *flagMode == "burst" {
		any, over50, over100 := 0, 0, 0
		for _, w := range worst {
			if w >= 1 {
				any++
			}
			if w > 50 {
				over50++
			}
			if w > 100 {
				over100++
			}
		}
		fmt.Printf("bursts with such an answer: %d of %d; with one that missed more than 50 ms: %d, more than 100 ms: %d\n", any, len(worst), over50, over100)
	}
	fmt.Printf("dns time: median %.0f ms, largest %.0f ms\n", q(dnsMs, .5), dnsMs[len(dnsMs)-1])
	if failed > 0 {
		fmt.Printf("%d answers could not be measured\n", failed)
		os.Exit(1)
	}
}
