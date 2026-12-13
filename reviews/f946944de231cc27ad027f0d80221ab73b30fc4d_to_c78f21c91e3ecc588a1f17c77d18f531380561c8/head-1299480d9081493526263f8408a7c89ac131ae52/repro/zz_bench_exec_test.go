package routeros

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"go.uber.org/zap"
)

// BenchmarkExecHit1/4 as they are in routeros_test.go after the fix, for the
// tree before the fix, which does not have them. Compiled in through a build
// overlay by bench.sh.

// Exec on an answer whose routes are all in the pool: the path every repeated
// query takes.
func benchExecHit(b *testing.B, n int) {
	f := newFake()
	p := newPool(f, zap.NewNop(), poolConfig{maxDyn: 100})
	a, _ := p.gateway(gwA)
	p.finishStatic()
	ips := make([]netip.Addr, n)
	for i := range ips {
		ips[i] = netip.AddrFrom4([4]byte{1, 1, 1, byte(i + 1)})
	}
	acts, rm := p.Learn(ips, a)
	p.Apply(acts, rm)
	r := &RouterOS{logger: zap.NewNop(), pool: p, defGw: a, wait: true, timeout: time.Second}
	qc := queryWithAddrs(ips)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.Exec(ctx, qc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecHit1(b *testing.B) { benchExecHit(b, 1) }
func BenchmarkExecHit4(b *testing.B) { benchExecHit(b, 4) }
