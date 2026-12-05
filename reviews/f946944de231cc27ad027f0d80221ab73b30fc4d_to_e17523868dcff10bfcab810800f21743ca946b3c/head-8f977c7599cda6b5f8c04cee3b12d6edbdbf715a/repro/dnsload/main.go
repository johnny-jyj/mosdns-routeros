// dnsload sends a fixed number of DNS queries to a server from several
// sockets at once and reports throughput, latency and what came back.
//
// It is used to compare two mosdns configurations on the paths every query
// takes once names are cached: nothing it asks for should reach an upstream,
// so the hosts must have been resolved through the server before.
//
// With -pid it also reports the CPU time the server process spent per
// thousand queries.
//
//	dnsload -hosts ../huawei_hosts.txt -qtype mix -n 200000 -c 32 -pid 1234
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func buildQuery(name string, qtype uint16) []byte {
	b := make([]byte, 12, 64)
	b[2] = 0x01 // RD
	b[5] = 1    // QDCOUNT
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if label == "" {
			continue
		}
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0)
	b = binary.BigEndian.AppendUint16(b, qtype)
	b = binary.BigEndian.AppendUint16(b, 1)
	return b
}

// cpuTicks returns utime+stime of a process, in clock ticks (100 per second).
func cpuTicks(pid int) (int64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(raw)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:]) // f[0] is field 3
	if len(f) < 13 {
		return 0, fmt.Errorf("short stat line")
	}
	utime, _ := strconv.ParseInt(f[11], 10, 64)
	stime, _ := strconv.ParseInt(f[12], 10, 64)
	return utime + stime, nil
}

type stats struct {
	lat                                []time.Duration
	timeouts, withAnswers, empty, errs int
	rcodes                             map[int]int
}

func main() {
	server := flag.String("server", "127.0.0.1:5353", "server address")
	hostsFile := flag.String("hosts", "huawei_hosts.txt", "file with one host per line")
	qtypeArg := flag.String("qtype", "mix", "A, AAAA or mix")
	total := flag.Int64("n", 100000, "number of queries")
	conc := flag.Int("c", 32, "sockets")
	pid := flag.Int("pid", 0, "server pid, to report its CPU time")
	label := flag.String("label", "", "printed with the result")
	slow := flag.Duration("ge", 0, "also count the replies that took at least this long")
	flag.Parse()

	raw, err := os.ReadFile(*hostsFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	hosts := strings.Fields(string(raw))
	var queries [][]byte
	for _, h := range hosts {
		if *qtypeArg == "A" || *qtypeArg == "mix" {
			queries = append(queries, buildQuery(h, 1))
		}
		if *qtypeArg == "AAAA" || *qtypeArg == "mix" {
			queries = append(queries, buildQuery(h, 28))
		}
	}
	if len(queries) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to ask")
		os.Exit(1)
	}

	var ticks0 int64
	if *pid != 0 {
		if ticks0, err = cpuTicks(*pid); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	var next atomic.Int64
	results := make([]stats, *conc)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			st := &results[w]
			st.rcodes = map[int]int{}
			conn, err := net.Dial("udp", *server)
			if err != nil {
				st.errs++
				return
			}
			defer conn.Close()
			buf := make([]byte, 4096)
			var id uint16 = uint16(w) << 8
			for {
				i := next.Add(1) - 1
				if i >= *total {
					return
				}
				q := append([]byte(nil), queries[i%int64(len(queries))]...)
				id++
				binary.BigEndian.PutUint16(q, id)
				t0 := time.Now()
				if _, err := conn.Write(q); err != nil {
					st.errs++
					continue
				}
				for {
					_ = conn.SetReadDeadline(t0.Add(2 * time.Second))
					n, err := conn.Read(buf)
					if err != nil {
						st.timeouts++
						break
					}
					if n < 12 || binary.BigEndian.Uint16(buf) != id {
						continue // a late reply to an earlier query
					}
					st.lat = append(st.lat, time.Since(t0))
					st.rcodes[int(buf[3]&0xF)]++
					if binary.BigEndian.Uint16(buf[6:]) > 0 {
						st.withAnswers++
					} else {
						st.empty++
					}
					break
				}
			}
		}(w)
	}
	wg.Wait()
	wall := time.Since(start)

	var all stats
	all.rcodes = map[int]int{}
	for i := range results {
		all.lat = append(all.lat, results[i].lat...)
		all.timeouts += results[i].timeouts
		all.withAnswers += results[i].withAnswers
		all.empty += results[i].empty
		all.errs += results[i].errs
		for k, v := range results[i].rcodes {
			all.rcodes[k] += v
		}
	}
	sort.Slice(all.lat, func(i, j int) bool { return all.lat[i] < all.lat[j] })
	pct := func(p float64) time.Duration {
		if len(all.lat) == 0 {
			return 0
		}
		return all.lat[int(float64(len(all.lat)-1)*p)]
	}
	us := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e3 }

	fmt.Printf("%s qtype=%s n=%d c=%d wall=%.2fs qps=%.0f\n", *label, *qtypeArg, *total, *conc, wall.Seconds(), float64(len(all.lat))/wall.Seconds())
	fmt.Printf("  latency us: p50=%.0f p90=%.0f p99=%.0f max=%.0f", us(pct(0.50)), us(pct(0.90)), us(pct(0.99)), us(pct(1)))
	if *slow > 0 {
		// lat is sorted.
		n := len(all.lat) - sort.Search(len(all.lat), func(i int) bool { return all.lat[i] >= *slow })
		fmt.Printf(" ge=%d", n)
	}
	fmt.Println()
	fmt.Printf("  replies=%d with_answers=%d empty=%d timeouts=%d errors=%d rcodes=%v\n",
		len(all.lat), all.withAnswers, all.empty, all.timeouts, all.errs, all.rcodes)
	if *pid != 0 {
		ticks1, err := cpuTicks(*pid)
		if err == nil && len(all.lat) > 0 {
			cpu := float64(ticks1-ticks0) / 100
			fmt.Printf("  server cpu: %.2fs total, %.2f ms per 1000 queries\n", cpu, cpu*1e6/float64(len(all.lat)))
		}
	}
}
