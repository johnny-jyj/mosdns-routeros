/*
 * Copyright (C) 2020-2022, IrineSistiana
 *
 * This file is part of mosdns.
 *
 * mosdns is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * mosdns is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IrineSistiana/mosdns/v5/pkg/dnsutils"
	"github.com/IrineSistiana/mosdns/v5/pkg/pool"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type dummyEchoNetConn struct {
	net.Conn
	rErrProb float64
	rLatency time.Duration
	wErrProb float64

	closeOnce   sync.Once
	closeNotify chan struct{}
}

func newDummyEchoNetConn(rErrProb float64, rLatency time.Duration, wErrProb float64) NetConn {
	c1, c2 := net.Pipe()
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer c1.Close()
		defer c2.Close()
		for {
			m, readErr := dnsutils.ReadRawMsgFromTCP(c2)
			if m != nil {
				go func() {
					defer pool.ReleaseBuf(m)
					if rLatency > 0 {
						t := time.NewTimer(rLatency)
						defer t.Stop()
						select {
						case <-t.C:
						case <-ctx.Done():
							return
						}
					}
					latency := time.Millisecond * time.Duration(rand.Intn(20))
					time.Sleep(latency)
					_, _ = dnsutils.WriteRawMsgToTCP(c2, *m)
				}()
			}
			if readErr != nil {
				return
			}
		}
	}()
	return &dummyEchoNetConn{
		Conn:        c1,
		rErrProb:    rErrProb,
		rLatency:    rLatency,
		wErrProb:    wErrProb,
		closeNotify: make(chan struct{}),
	}
}

func probTrue(p float64) bool {
	return rand.Float64() < p
}

func (d *dummyEchoNetConn) Read(p []byte) (n int, err error) {
	if probTrue(d.rErrProb) {
		return 0, errors.New("read err")
	}
	return d.Conn.Read(p)
}

func (d *dummyEchoNetConn) Write(p []byte) (n int, err error) {
	if probTrue(d.wErrProb) {
		return 0, errors.New("write err")
	}
	return d.Conn.Write(p)
}

func (d *dummyEchoNetConn) Close() error {
	d.closeOnce.Do(func() {
		close(d.closeNotify)
	})
	return d.Conn.Close()
}

func Test_dnsConn_exchange(t *testing.T) {
	idleTimeout := time.Millisecond * 100

	tests := []struct {
		name       string
		rErrProb   float64
		rLatency   time.Duration
		wErrProb   float64
		connClosed bool // connection is closed before calling exchange()
		wantMsg    bool
		wantErr    bool
	}{
		{
			name:     "normal",
			rErrProb: 0,
			rLatency: 0,
			wErrProb: 0,
			wantMsg:  true, wantErr: false,
		},
		{
			name:     "write err",
			rErrProb: 0,
			rLatency: 0,
			wErrProb: 1,
			wantMsg:  false, wantErr: true,
		},
		{
			name:     "read err",
			rErrProb: 1,
			rLatency: 0,
			wErrProb: 0,
			wantMsg:  false, wantErr: true,
		},
		{
			name:     "read timeout",
			rErrProb: 0,
			rLatency: idleTimeout * 3,
			wErrProb: 0,
			wantMsg:  false, wantErr: true,
		},
		{
			name:       "connection closed",
			rErrProb:   0,
			rLatency:   0,
			wErrProb:   0,
			connClosed: true,
			wantMsg:    false, wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			c := newDummyEchoNetConn(tt.rErrProb, tt.rLatency, tt.wErrProb)
			defer c.Close()
			ioOpts := TraditionalDnsConnOpts{
				WithLengthHeader: true, // TODO: Test false as well
				IdleTimeout:      idleTimeout,
			}
			dc := NewDnsConn(ioOpts, c)

			if tt.connClosed {
				dc.Close()
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*100)
			defer cancel()
			q := new(dns.Msg)
			q.SetQuestion("test.", dns.TypeA)
			queryPayload, err := q.Pack()
			r.NoError(err)

			rec, closed := dc.ReserveNewQuery()
			r.Equal(tt.connClosed, closed)
			if rec == nil {
				return
			}

			respPayload, err := rec.ExchangeReserved(ctx, queryPayload)
			if tt.wantErr {
				r.Error(err)
			} else {
				r.NoError(err)
			}

			if tt.wantMsg {
				r.NotNil(respPayload)
				r.True(bytes.Equal(queryPayload, *respPayload))

				// test idle timeout
				time.Sleep(idleTimeout + time.Millisecond*20)
				runtime.Gosched()
				r.True(dc.IsClosed(), "connection should be closed due to idle timeout")
			} else {
				r.Nil(respPayload)
			}
		})
	}
}

// TODO: 测试 maxconcurrentquery。

func Test_dnsConn_exchange_race(t *testing.T) {
	r := require.New(t)
	wg := new(sync.WaitGroup)
	for i := 0; i < 1024; i++ {
		c := newDummyEchoNetConn(0.5, time.Millisecond*20, 0.5)
		ioOpts := TraditionalDnsConnOpts{
			WithLengthHeader: true, // TODO: Test false as well
			IdleTimeout:      time.Millisecond * 50,
		}
		dc := NewDnsConn(ioOpts, c)
		for j := 0; j < 24; j++ {
			if dc.IsClosed() {
				break
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*100)
				defer cancel()
				q := new(dns.Msg)
				q.SetQuestion("test.", dns.TypeA)
				queryPayload, err := q.Pack()
				r.NoError(err)

				rec, closed := dc.ReserveNewQuery()
				if closed {
					return
				}
				if rec != nil {
					_, _ = rec.ExchangeReserved(ctx, queryPayload)
				}
			}()
		}
	}
	wg.Wait()
}

// exchangeOnce reserves one query on dc and exchanges q.
func exchangeOnce(ctx context.Context, dc *TraditionalDnsConn, q []byte) (*[]byte, error) {
	rec, closed := dc.ReserveNewQuery()
	if rec == nil {
		return nil, fmt.Errorf("cannot reserve a query (closed: %v)", closed)
	}
	return rec.ExchangeReserved(ctx, q)
}

func packTestQuery(t testing.TB, name string) []byte {
	q := new(dns.Msg)
	q.SetQuestion(name, dns.TypeA)
	payload, err := q.Pack()
	require.NoError(t, err)
	return payload
}

// handoffConn is a NetConn whose peer answers at once: what is written comes
// back, copies times. Write returns only after readLoop has read those
// replies, dealt with them and come back for the next read.
//
// It makes "the reply is dealt with before exchange starts to wait for it"
// the order of every exchange. On a real socket that order needs the reply
// to arrive within the few instructions exchange runs between its Write and
// its select, which is rare but happens (Test_dnsConn_udpFastReply).
type handoffConn struct {
	copies int

	mu         sync.Mutex
	cond       *sync.Cond
	pending    [][]byte // replies readLoop has not read yet
	readerIdle bool     // readLoop is in Read and there is nothing to read
	closed     bool
	writeCalls int
}

func newHandoffConn(copies int) *handoffConn {
	c := &handoffConn{copies: copies}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *handoffConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	c.writeCalls++
	for i := 0; i < c.copies; i++ {
		c.pending = append(c.pending, append([]byte(nil), p...))
	}
	c.readerIdle = false
	c.cond.Broadcast()
	for !c.closed && !(len(c.pending) == 0 && c.readerIdle) {
		c.cond.Wait()
	}
	return len(p), nil
}

// Read returns bytes of one reply only, like a datagram socket. A reply may
// be read in pieces, like a stream.
func (c *handoffConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.pending) == 0 {
		if c.closed {
			return 0, net.ErrClosed
		}
		c.readerIdle = true
		c.cond.Broadcast()
		c.cond.Wait()
	}
	n := copy(p, c.pending[0])
	if c.pending[0] = c.pending[0][n:]; len(c.pending[0]) == 0 {
		c.pending = c.pending[1:]
	}
	return n, nil
}

func (c *handoffConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.cond.Broadcast()
	return nil
}

func (c *handoffConn) writes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeCalls
}

func (c *handoffConn) SetDeadline(time.Time) error      { return nil }
func (c *handoffConn) SetReadDeadline(time.Time) error  { return nil }
func (c *handoffConn) SetWriteDeadline(time.Time) error { return nil }

// A reply that readLoop deals with before exchange has started to wait for
// it must still reach exchange. It used to be thrown away: a udp query then
// got its answer from the resend one second later, a tcp query never.
//
// When the peer answers twice, the second reply finds the first one still
// waiting for exchange. It is dropped; readLoop must not wait.
func Test_dnsConn_replyBeforeExchangeWaits(t *testing.T) {
	for _, tt := range []struct {
		name             string
		withLengthHeader bool
		copies           int
	}{
		{name: "udp", withLengthHeader: false, copies: 1},
		{name: "tcp", withLengthHeader: true, copies: 1},
		{name: "udp answered twice", withLengthHeader: false, copies: 2},
		{name: "tcp answered twice", withLengthHeader: true, copies: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			c := newHandoffConn(tt.copies)
			dc := NewDnsConn(TraditionalDnsConnOpts{
				WithLengthHeader: tt.withLengthHeader,
				IdleTimeout:      time.Minute,
			}, c)
			defer dc.Close()

			for i := 1; i <= 100; i++ {
				payload := packTestQuery(t, fmt.Sprintf("q%d.test.", i))
				// Long enough for a udp resend to show up as a second write.
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*1500)
				var resp *[]byte
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					resp, err = exchangeOnce(ctx, dc, payload)
				}()
				select {
				case <-done:
				case <-time.After(time.Second * 10):
					// The write does not return: readLoop is not reading.
					r.FailNow("exchange is stuck", "query %d", i)
				}
				cancel()
				r.NoError(err, "query %d: the reply was there before exchange waited for it", i)
				r.True(bytes.Equal(payload, *resp), "query %d", i)
				pool.ReleaseBuf(resp)
				r.Equal(i, c.writes(), "query %d was written more than once", i)
			}
			r.Zero(dc.queueLen())
		})
	}
}

// newUDPEchoServer answers every datagram by sending it back copies times.
// received counts the datagrams that reached it.
func newUDPEchoServer(t testing.TB, copies int) (addr string, received *atomic.Int64) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { pc.Close() })

	received = new(atomic.Int64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			received.Add(1)
			for i := 0; i < copies; i++ {
				_, _ = pc.WriteTo(buf[:n], from)
			}
		}
	}()
	return pc.LocalAddr().String(), received
}

func dialUDPEchoServer(t testing.TB, addr string) *TraditionalDnsConn {
	c, err := net.Dial("udp4", addr)
	require.NoError(t, err)
	dc := NewDnsConn(TraditionalDnsConnOpts{
		WithLengthHeader:   false,
		IdleTimeout:        time.Minute,
		MaxConcurrentQuery: 4096,
	}, c)
	t.Cleanup(func() { dc.Close() })
	return dc
}

// The same over real sockets: a server on the loopback answers faster than
// any real upstream, so a reply sometimes arrives before exchange waits for
// it. No query may need the one-second resend to get its answer.
func Test_dnsConn_udpFastReply(t *testing.T) {
	addr, received := newUDPEchoServer(t, 1)
	dc := dialUDPEchoServer(t, addr)

	const rounds, perRound = 16, 64
	var slowest atomic.Int64
	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		for i := 0; i < perRound; i++ {
			payload := packTestQuery(t, fmt.Sprintf("r%d-q%d.test.", round, i))
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second*3)
				defer cancel()
				start := time.Now()
				resp, err := exchangeOnce(ctx, dc, payload)
				elapsed := time.Since(start)
				if err != nil {
					t.Errorf("exchange failed after %s: %v", elapsed, err)
					return
				}
				if !bytes.Equal(payload, *resp) {
					t.Errorf("reply does not match its query")
				}
				pool.ReleaseBuf(resp)
				for {
					old := slowest.Load()
					if int64(elapsed) <= old || slowest.CompareAndSwap(old, int64(elapsed)) {
						break
					}
				}
			}()
		}
		wg.Wait()
	}

	queries := int64(rounds * perRound)
	t.Logf("queries %d, datagrams at the server %d, slowest exchange %s", queries, received.Load(), time.Duration(slowest.Load()))
	if got := received.Load(); got != queries {
		t.Errorf("%d queries reached the server as %d datagrams: %d were resent because their first reply was thrown away", queries, got, got-queries)
	}
}

// Replies nobody takes: the server answers every query twice, and a quarter
// of the callers have given up before they ask. Such replies must neither be
// handed to another query nor stall readLoop, and every query must leave the
// queue.
func Test_dnsConn_udpUnclaimedReplies(t *testing.T) {
	addr, _ := newUDPEchoServer(t, 2)
	dc := dialUDPEchoServer(t, addr)

	// Fewer queries in total than there are qids. This connection never
	// reuses a qid, so a reply can only belong to the query it matches.
	const workers, perWorker = 32, 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				payload := packTestQuery(t, fmt.Sprintf("w%d-q%d.test.", w, i))
				ctx, cancel := context.WithTimeout(context.Background(), time.Second*3)
				gaveUp := i%4 == 3
				if gaveUp {
					cancel()
				}
				resp, err := exchangeOnce(ctx, dc, payload)
				cancel()
				if err != nil {
					if !gaveUp {
						t.Errorf("exchange failed: %v", err)
					}
					continue
				}
				// A caller that gave up may still get its reply, if it was
				// already there.
				if !bytes.Equal(payload, *resp) {
					t.Errorf("got the reply of another query")
				}
				pool.ReleaseBuf(resp)
			}
		}()
	}
	wg.Wait()
	require.Zero(t, dc.queueLen())
	require.False(t, dc.IsClosed())
}

// The queue of a connection: a query takes one reply, and whoever removes
// the query gets it.
func Test_dnsConn_queue(t *testing.T) {
	r := require.New(t)
	dc := NewDnsConn(TraditionalDnsConnOpts{IdleTimeout: time.Minute}, newLoopConn())
	defer dc.Close()
	notified := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}

	qid, c := dc.addQueueC()
	r.NotNil(c)
	r.Equal(1, dc.queueLen())
	r.False(notified(c))

	// The first reply is kept for the query, whether it waits for it or not.
	first, second := pool.GetBuf(dnsHeaderLen), pool.GetBuf(dnsHeaderLen)
	notify := dc.setQueueResp(qid, first)
	r.NotNil(notify, "the first reply was not taken")
	select {
	case notify <- struct{}{}:
	default:
		r.FailNow("the query cannot be notified while it is not waiting")
	}
	// A second one is not.
	r.Nil(dc.setQueueResp(qid, second), "a second reply was taken")
	// Nor is a reply to a query that is not in the queue.
	r.Nil(dc.setQueueResp(qid+1, second), "a reply to an unknown query was taken")
	pool.ReleaseBuf(second)

	r.True(notified(c))
	r.False(notified(c))
	r.Same(first, dc.deleteQueueC(qid), "removing the query did not return its reply")
	pool.ReleaseBuf(first)
	r.Zero(dc.queueLen())

	// The query is gone: nothing to return, and a late reply is not taken.
	r.Nil(dc.deleteQueueC(qid))
	late := pool.GetBuf(dnsHeaderLen)
	r.Nil(dc.setQueueResp(qid, late), "a reply to a removed query was taken")
	pool.ReleaseBuf(late)

	// A query that got no reply.
	qid, _ = dc.addQueueC()
	r.Nil(dc.deleteQueueC(qid))
	r.Zero(dc.queueLen())
}

// loopConn hands every written datagram straight back to the reader without
// a socket in between, so that a benchmark measures exchange and readLoop
// and little else.
type loopConn struct {
	ch        chan *[]byte
	closeOnce sync.Once
	closed    chan struct{}
}

func newLoopConn() *loopConn {
	return &loopConn{ch: make(chan *[]byte, 4096), closed: make(chan struct{})}
}

func (c *loopConn) Write(p []byte) (int, error) {
	bp := pool.GetBuf(len(p))
	copy(*bp, p)
	select {
	case c.ch <- bp:
		return len(p), nil
	case <-c.closed:
		pool.ReleaseBuf(bp)
		return 0, net.ErrClosed
	}
}

func (c *loopConn) Read(p []byte) (int, error) {
	select {
	case bp := <-c.ch:
		n := copy(p, *bp)
		pool.ReleaseBuf(bp)
		return n, nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *loopConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *loopConn) SetDeadline(time.Time) error      { return nil }
func (c *loopConn) SetReadDeadline(time.Time) error  { return nil }
func (c *loopConn) SetWriteDeadline(time.Time) error { return nil }

// Benchmark_dnsConn_exchange measures one udp exchange on a shared
// connection, alone and from GOMAXPROCS goroutines at once.
//
//	mem:  the reply comes back in memory (loopConn)
//	udp:  the reply comes from a server on the loopback
func Benchmark_dnsConn_exchange(b *testing.B) {
	opts := TraditionalDnsConnOpts{
		WithLengthHeader:   false,
		IdleTimeout:        time.Minute,
		MaxConcurrentQuery: 4096,
	}
	conns := []struct {
		name string
		dial func(b *testing.B) NetConn
	}{
		{name: "mem", dial: func(b *testing.B) NetConn { return newLoopConn() }},
		{name: "udp", dial: func(b *testing.B) NetConn {
			addr, _ := newUDPEchoServer(b, 1)
			c, err := net.Dial("udp4", addr)
			require.NoError(b, err)
			return c
		}},
	}
	payload := packTestQuery(b, "bench.test.")
	one := func(b *testing.B, dc *TraditionalDnsConn) {
		resp, err := exchangeOnce(context.Background(), dc, payload)
		if err != nil {
			b.Error(err)
			return
		}
		pool.ReleaseBuf(resp)
	}

	for _, conn := range conns {
		b.Run(conn.name, func(b *testing.B) {
			dc := NewDnsConn(opts, conn.dial(b))
			defer dc.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				one(b, dc)
			}
		})
		b.Run(conn.name+"_parallel", func(b *testing.B) {
			dc := NewDnsConn(opts, conn.dial(b))
			defer dc.Close()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					one(b, dc)
				}
			})
		})
	}
}
