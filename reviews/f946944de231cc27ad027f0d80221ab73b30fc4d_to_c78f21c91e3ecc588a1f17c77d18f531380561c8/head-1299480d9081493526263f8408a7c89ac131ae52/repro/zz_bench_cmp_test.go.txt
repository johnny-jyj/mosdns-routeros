package routeros

// Benchmarks used to compare the code before and after the fixes of the
// 2026-12-13 review. Compiled into both trees through a build overlay.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-routeros/routeros/v3/proto"
	"go.uber.org/zap"
)

// A new address on every call, wait:true, in-memory backend: what the plugin
// itself adds to a query that has to write a route.
func BenchmarkCmpExecMiss(b *testing.B) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 1 << 30})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	r := &RouterOS{logger: zap.NewNop(), cl: newClient(clientConfig{}, zap.NewNop()), pool: p, defGw: a, wait: true, onExit: "keep"}
	cmpSetWait(r, time.Second) // the field has another name before and after, see bench.sh
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v := uint32(i) + 1<<24
		qc := queryWithAddrs([]netip.Addr{netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})})
		if err := r.Exec(ctx, qc); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	r.opsWG.Wait()
}

type cmpSrv struct{ ln net.Listener }

func newCmpSrv(b *testing.B) *cmpSrv {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go cmpServe(c)
		}
	}()
	return &cmpSrv{ln: ln}
}

func cmpWord(br *bufio.Reader) (string, error) {
	c, err := br.ReadByte()
	if err != nil {
		return "", err
	}
	n, more := int(c), 0
	switch {
	case c&0x80 == 0:
	case c&0xC0 == 0x80:
		n, more = int(c&^0xC0), 1
	case c&0xE0 == 0xC0:
		n, more = int(c&^0xE0), 2
	default:
		n, more = int(c&^0xF0), 3
	}
	for i := 0; i < more; i++ {
		x, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		n = n<<8 | int(x)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func cmpServe(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	w := proto.NewWriter(c)
	var id atomic.Uint32
	for {
		word, tag := "", ""
		for {
			x, err := cmpWord(br)
			if err != nil {
				return
			}
			if x == "" {
				break
			}
			if word == "" {
				word = x
			} else if strings.HasPrefix(x, ".tag=") {
				tag = x[5:]
			}
		}
		w.BeginSentence()
		w.WriteWord("!done")
		if word == "/ip/route/add" {
			w.WriteWord(fmt.Sprintf("=ret=*%X", id.Add(1)))
		}
		if tag != "" {
			w.WriteWord(".tag=" + tag)
		}
		if w.EndSentence() != nil {
			return
		}
	}
}

func cmpClient(b *testing.B) *client {
	s := newCmpSrv(b)
	cl := newClient(clientConfig{address: s.ln.Addr().String(), username: "u", timeout: 2 * time.Second, comment: "bench"}, zap.NewNop())
	if err := cl.Connect(); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = cl.Close() })
	return cl
}

// One add after the other through the real client over loopback, answered
// at once: the client's own cost per command, watchdog included.
func BenchmarkCmpClientAdd(b *testing.B) {
	cl := cmpClient(b)
	dst := netip.MustParsePrefix("10.0.0.1/32")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := cl.AddRoute(dst, gwA); err != nil {
			b.Fatal(err)
		}
	}
}

// The same with 16 commands in flight.
func BenchmarkCmpClientAddParallel(b *testing.B) {
	cl := cmpClient(b)
	dst := netip.MustParsePrefix("10.0.0.1/32")
	b.ReportAllocs()
	b.SetParallelism(1)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := cl.AddRoute(dst, gwA); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
