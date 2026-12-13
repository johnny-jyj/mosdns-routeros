package main

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Every address the fake upstream returns is inside 198.18.0.0/15, the range
// reserved for benchmarking (RFC 2544). The plugin under test therefore only
// ever writes routes for addresses nobody uses.
const (
	testNet  = 0xC6120000 // 198.18.0.0
	testSize = 1 << 17    // /15
)

// A test name carries its own answer in one label: i<offset>n<count>o<rot>
// resolves to <count> consecutive addresses starting at 198.18.0.0+<offset>,
// with the record order rotated by <rot>. The fake upstream is stateless.
var nameRE = regexp.MustCompile(`(?:^|\.)i(\d+)n(\d+)o(\d+)\.`)

// answerFor returns the addresses of a test name, or nil if name is not one.
func answerFor(name string) []netip.Addr {
	m := nameRE.FindStringSubmatch(strings.ToLower(name))
	if m == nil {
		return nil
	}
	off, err1 := strconv.Atoi(m[1])
	n, err2 := strconv.Atoi(m[2])
	rot, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil || n < 1 || n > 16 || off < 1 || off+n >= testSize {
		return nil
	}
	out := make([]netip.Addr, n)
	for i := range out {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(testNet+off+(i+rot)%n))
		out[i] = netip.AddrFrom4(b)
	}
	return out
}

type nameSpec struct {
	name string
	n    int // addresses in the answer
}

func testName(tag string, off, n, rot, round int, run string) nameSpec {
	return nameSpec{fmt.Sprintf("%s.i%dn%do%d.r%d.%s.hwdelay.test.", tag, off, n, rot, round, run), n}
}

// burstAddrs is how many distinct addresses one burst uses, and burstStride
// how far apart the bursts are placed in the test range.
const (
	burstAddrs  = 41
	burstStride = 64
)

// burstNames lays out one burst at address offset off: 25 names, 41 distinct
// addresses, which is what opening one page with many third-party hosts looks
// like. Five names share one set of four addresses in different record
// orders, two names share one address, the other 18 have 1, 2 or 4 addresses
// of their own.
func burstNames(run string, round, off int) []nameSpec {
	var out []nameSpec
	for k := 0; k < 5; k++ {
		out = append(out, testName(fmt.Sprintf("a%d", k), off, 4, k%4, round, run))
	}
	for k := 0; k < 2; k++ {
		out = append(out, testName(fmt.Sprintf("b%d", k), off+4, 1, 0, round, run))
	}
	o := off + 5
	for k, n := range []int{1, 2, 4, 1, 2, 2, 1, 2, 4, 1, 2, 2, 1, 2, 4, 1, 2, 2} {
		out = append(out, testName(fmt.Sprintf("c%d", k), o, n, 0, round, run))
		o += n
	}
	return out
}
