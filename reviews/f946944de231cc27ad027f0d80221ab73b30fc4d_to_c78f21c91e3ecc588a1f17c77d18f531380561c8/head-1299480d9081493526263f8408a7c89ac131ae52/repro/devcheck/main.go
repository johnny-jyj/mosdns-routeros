// devcheck drives the device checks of the fixes for the 2026-12-13 review.
// It is written for one test network (see dev_round.sh) and is not meant to
// be run elsewhere unchanged.
//
//	devcheck serve                      fake upstream on 127.0.0.1:5454
//	devcheck proxy                      TCP proxy 127.0.0.1:18728 -> router, with /cut and /allow on 127.0.0.1:18729
//	devcheck burst -from N -count K     K names at once, one new address each
//	devcheck q name...                  ask and print
//	devcheck rmbench -n N -chunk C      time /ip/route/remove in commands of C routes
//	devcheck rmbogus                    what a remove does when one id of the command does not exist
//
// rmbench and rmbogus log in to the switch with ROS_USER and ROS_PASS.
//
// Names for the fake upstream: every label "i<N>" adds 198.18.0.0+N, every
// label "i<N>n<K>" adds K addresses from there, every label "lit-a-b-c-d"
// adds a.b.c.d. Nothing else is ever answered with an address.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	ros "github.com/go-routeros/routeros/v3"
	"github.com/miekg/dns"
)

const (
	router  = "192.168.88.1:8728"
	comment = "mosdns-tmp-analyze"
	gateway = "192.168.8.1"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "mode?")
		os.Exit(2)
	}
	mode, args := os.Args[1], os.Args[2:]
	switch mode {
	case "serve":
		serve()
	case "proxy":
		proxy()
	case "burst":
		burst(args)
	case "q":
		for _, n := range args {
			ask(n, true)
		}
	case "rmbench":
		rmbench(args)
	case "rmbogus":
		rmbogus()
	default:
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
}

// --- fake upstream ---

func addrsOf(name string) []net.IP {
	var out []net.IP
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		switch {
		case strings.HasPrefix(l, "lit-"):
			if a, err := netip.ParseAddr(strings.ReplaceAll(l[4:], "-", ".")); err == nil && a.Is4() {
				out = append(out, a.AsSlice())
			}
		case strings.HasPrefix(l, "i"):
			spec, n := l[1:], 1
			if i := strings.IndexByte(spec, 'n'); i >= 0 {
				n, _ = strconv.Atoi(spec[i+1:])
				spec = spec[:i]
			}
			off, err := strconv.Atoi(spec)
			if err != nil || off < 0 || n < 1 || off+n > 1<<17 {
				continue
			}
			for k := 0; k < n; k++ {
				var b [4]byte
				binary.BigEndian.PutUint32(b[:], 198<<24|18<<16+uint32(off+k))
				out = append(out, net.IP(b[:]))
			}
		}
	}
	return out
}

func serve() {
	h := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(q)
		if len(q.Question) == 1 && q.Question[0].Qtype == dns.TypeA {
			for _, ip := range addrsOf(q.Question[0].Name) {
				m.Answer = append(m.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: ip,
				})
			}
		}
		_ = w.WriteMsg(m)
	})
	srv := &dns.Server{Addr: "127.0.0.1:5454", Net: "udp", Handler: h}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// --- TCP proxy in front of the router's API, to take the connection away ---

func proxy() {
	var mu sync.Mutex
	cut := false
	conns := map[net.Conn]struct{}{}
	ln, err := net.Listen("tcp", "127.0.0.1:18728")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			refused := cut
			mu.Unlock()
			if refused {
				_ = c.Close()
				continue
			}
			go func() {
				up, err := net.DialTimeout("tcp", router, 2*time.Second)
				if err != nil {
					_ = c.Close()
					return
				}
				mu.Lock()
				conns[c], conns[up] = struct{}{}, struct{}{}
				mu.Unlock()
				go func() { _, _ = io.Copy(up, c); _ = up.Close(); _ = c.Close() }()
				_, _ = io.Copy(c, up)
				_ = up.Close()
				_ = c.Close()
				mu.Lock()
				delete(conns, c)
				delete(conns, up)
				mu.Unlock()
			}()
		}
	}()
	http.HandleFunc("/cut", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		cut = true
		n := len(conns) / 2
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		fmt.Fprintf(w, "cut %d connection(s)\n", n)
	})
	http.HandleFunc("/allow", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		cut = false
		mu.Unlock()
		fmt.Fprintln(w, "allowed")
	})
	_ = http.ListenAndServe("127.0.0.1:18729", nil)
}

// --- queries ---

type result struct {
	name  string
	took  time.Duration
	rcode int
	n     int
	err   error
}

func ask(name string, print bool) result {
	c := &dns.Client{Net: "udp", Timeout: 8 * time.Second}
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), dns.TypeA)
	t0 := time.Now()
	r, _, err := c.Exchange(m, *dnsAddr)
	res := result{name: name, took: time.Since(t0), err: err, rcode: -1}
	if r != nil {
		res.rcode, res.n = r.Rcode, len(r.Answer)
	}
	if print {
		var as []string
		if r != nil {
			for _, rr := range r.Answer {
				if a, ok := rr.(*dns.A); ok {
					as = append(as, a.A.String())
				}
			}
		}
		fmt.Printf("%-40s %7.1f ms rcode=%d answers=%v err=%v\n", name, float64(res.took)/1e6, res.rcode, as, err)
	}
	return res
}

var dnsAddr = flag.String("dns", "127.0.0.1:5353", "mosdns")

func burst(args []string) {
	fs := flag.NewFlagSet("burst", flag.ExitOnError)
	from := fs.Int("from", 0, "first address offset")
	count := fs.Int("count", 100, "names")
	per := fs.Int("per", 1, "addresses per name")
	conc := fs.Int("conc", 0, "queries in flight; 0: all at once")
	tag := fs.String("tag", "b", "label")
	_ = fs.Parse(args)
	sem := make(chan struct{}, max(*conc, 1))
	res := make([]result, *count)
	var wg sync.WaitGroup
	drops0 := udpRcvbufErrors()
	t0 := time.Now()
	for j := 0; j < *count; j++ {
		wg.Add(1)
		if *conc > 0 {
			sem <- struct{}{}
		}
		go func(j int) {
			defer wg.Done()
			res[j] = ask(fmt.Sprintf("%s.i%dn%d.%d.dev.test", *tag, *from+j**per, *per, t0.UnixNano()), false)
			if *conc > 0 {
				<-sem
			}
		}(j)
	}
	wg.Wait()
	wall := time.Since(t0)
	var ms []float64
	bad, slow := 0, 0
	for _, r := range res {
		if r.err != nil || r.rcode != dns.RcodeSuccess || r.n != *per {
			bad++
		}
		if r.took >= 2500*time.Millisecond {
			slow++
		}
		ms = append(ms, float64(r.took)/1e6)
	}
	sort.Float64s(ms)
	pc := func(p float64) float64 { return ms[min(len(ms)-1, int(p*float64(len(ms))))] }
	fmt.Printf("%s: %d names, wall %.2fs; answer ms min %.0f p50 %.0f p90 %.0f max %.0f; over 2.5s: %d; failed or wrong: %d; datagrams the kernel dropped at a full socket meanwhile: %d\n",
		*tag, *count, wall.Seconds(), ms[0], pc(0.5), pc(0.9), ms[len(ms)-1], slow, bad, udpRcvbufErrors()-drops0)
}

// udpRcvbufErrors is the host's count of UDP datagrams dropped because the
// receiving socket's buffer was full (Udp: RcvbufErrors in /proc/net/snmp).
// A burst of hundreds of queries in one instant can overflow the buffer of
// the server's single socket; such a query never reaches mosdns and has
// nothing to do with what is being tested.
func udpRcvbufErrors() int {
	b, err := os.ReadFile("/proc/net/snmp")
	if err != nil {
		return -1
	}
	var names []string
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || f[0] != "Udp:" {
			continue
		}
		if names == nil {
			names = f
			continue
		}
		for i, n := range names {
			if n == "RcvbufErrors" && i < len(f) {
				v, _ := strconv.Atoi(f[i])
				return v
			}
		}
	}
	return -1
}

// --- remove timing, straight on the API ---

func dial() *ros.Client {
	c, err := ros.Dial(router, os.Getenv("ROS_USER"), os.Getenv("ROS_PASS"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	return c
}

func addRoutes(c *ros.Client, base, n int) []string {
	ids := make([]string, 0, n)
	for k := 0; k < n; k++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], 198<<24|18<<16+uint32(base+k))
		r, err := c.Run("/ip/route/add", "=dst-address="+net.IP(b[:]).String()+"/32", "=gateway="+gateway, "=comment="+comment)
		if err != nil {
			fmt.Fprintln(os.Stderr, "add:", err)
			os.Exit(1)
		}
		ids = append(ids, r.Done.Map["ret"])
	}
	return ids
}

func rmbench(args []string) {
	fs := flag.NewFlagSet("rmbench", flag.ExitOnError)
	n := fs.Int("n", 256, "routes")
	chunk := fs.Int("chunk", 64, "routes per remove command")
	base := fs.Int("base", 120000, "first address offset")
	_ = fs.Parse(args)
	c := dial()
	defer c.Close()
	t0 := time.Now()
	ids := addRoutes(c, *base, *n)
	addTook := time.Since(t0)
	var per []float64
	t0 = time.Now()
	for len(ids) > 0 {
		k := min(len(ids), *chunk)
		t1 := time.Now()
		if _, err := c.Run("/ip/route/remove", "=numbers="+strings.Join(ids[:k], ",")); err != nil {
			fmt.Fprintln(os.Stderr, "remove:", err)
			os.Exit(1)
		}
		per = append(per, float64(time.Since(t1))/1e6)
		ids = ids[k:]
	}
	total := time.Since(t0)
	sort.Float64s(per)
	fmt.Printf("n=%d: add %.1f ms/route; remove in commands of %d: %d commands, total %.2fs = %.1f ms/route; one command min %.0f median %.0f max %.0f ms\n",
		*n, float64(addTook)/1e6/float64(*n), *chunk, len(per), total.Seconds(), float64(total)/1e6/float64(*n), per[0], per[len(per)/2], per[len(per)-1])
}

func rmbogus() {
	c := dial()
	defer c.Close()
	ids := addRoutes(c, 121000, 3)
	_, err := c.Run("/ip/route/remove", "=numbers="+ids[0]+",*FFFFFF0,"+ids[2])
	fmt.Printf("remove of [%s, *FFFFFF0 (no such route), %s] -> err=%v\n", ids[0], ids[2], err)
	r, err := c.Run("/ip/route/print", "?comment="+comment, "=.proplist=.id,dst-address")
	if err != nil {
		fmt.Fprintln(os.Stderr, "print:", err)
		os.Exit(1)
	}
	left := map[string]bool{}
	for _, s := range r.Re {
		left[s.Map[".id"]] = true
	}
	fmt.Printf("still on the router: first=%v middle(%s)=%v last=%v\n", left[ids[0]], ids[1], left[ids[1]], left[ids[2]])
	var rest []string
	for _, id := range ids {
		if left[id] {
			rest = append(rest, id)
		}
	}
	if len(rest) > 0 {
		if _, err := c.Run("/ip/route/remove", "=numbers="+strings.Join(rest, ",")); err != nil {
			fmt.Fprintln(os.Stderr, "cleanup:", err)
			os.Exit(1)
		}
	}
	fmt.Println("cleaned up")
}
