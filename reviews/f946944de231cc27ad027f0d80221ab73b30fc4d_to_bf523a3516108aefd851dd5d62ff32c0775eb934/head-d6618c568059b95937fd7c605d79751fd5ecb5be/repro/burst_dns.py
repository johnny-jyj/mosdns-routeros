#!/usr/bin/env python3
"""Cold parallel DNS burst for the hosts in huawei_hosts.txt: A and AAAA only.

For every host an A and an AAAA query are sent to the local mosdns at the
same moment, each on its own socket, the way a browser does. Nothing is
connected afterwards. For each host this prints how long the A took, how
long the AAAA took, and how many AAAA records came back.

burst_hosts.py, which also connects, does not look at the AAAA reply.

Usage: burst_dns.py [server [port]]     (default 127.0.0.1 5353)
"""
import socket
import struct
import sys
import threading
import time
from pathlib import Path

here = Path(__file__).resolve().parent
SERVER = sys.argv[1] if len(sys.argv) > 1 else "127.0.0.1"
PORT = int(sys.argv[2]) if len(sys.argv) > 2 else 5353
TIMEOUT = 8.0
A, AAAA = 1, 28


def build_query(name, qtype, tid):
    q = b"".join(bytes([len(lab)]) + lab.encode() for lab in name.rstrip(".").split(".") if lab)
    return struct.pack(">HHHHHH", tid, 0x0100, 1, 0, 0, 0) + q + b"\x00" + struct.pack(">HH", qtype, 1)


def skip_name(data, off):
    while off < len(data):
        n = data[off]
        if n == 0:
            return off + 1
        if n & 0xC0 == 0xC0:
            return off + 2
        off += 1 + n
    return off


def count_answers(data, want):
    """Returns (rcode, number of answer records of type `want`)."""
    if len(data) < 12:
        return None, 0
    flags, qd, an = struct.unpack(">HHH", data[2:8])
    off = 12
    for _ in range(qd):
        off = skip_name(data, off) + 4
    n = 0
    for _ in range(an):
        off = skip_name(data, off)
        if off + 10 > len(data):
            break
        rtype, _, _, rdlen = struct.unpack(">HHIH", data[off : off + 10])
        off += 10 + rdlen
        if rtype == want:
            n += 1
    return flags & 0xF, n


def ask(host, qtype, tid, start, out):
    """One query on its own socket. Fires when `start` is set."""
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(TIMEOUT)
    s.connect((SERVER, PORT))
    packet = build_query(host, qtype, tid)
    start.wait()
    t0 = time.perf_counter()
    try:
        s.send(packet)
        while True:
            data = s.recv(65535)
            if len(data) >= 2 and struct.unpack(">H", data[:2])[0] == tid:
                break
        ms = (time.perf_counter() - t0) * 1000
        rcode, n = count_answers(data, qtype)
        out[(host, qtype)] = (ms, rcode, n)
    except (socket.timeout, OSError) as e:
        out[(host, qtype)] = ((time.perf_counter() - t0) * 1000, None, -1)
        out[(host, qtype, "err")] = type(e).__name__
    finally:
        s.close()


def main():
    hosts = (here / "huawei_hosts.txt").read_text().split()
    out = {}
    start = threading.Event()
    threads = []
    for i, h in enumerate(hosts):
        for qtype in (A, AAAA):
            tid = (0x1000 + 2 * i + (qtype == AAAA)) & 0xFFFF
            threads.append(threading.Thread(target=ask, args=(h, qtype, tid, start, out)))
    for t in threads:
        t.start()
    time.sleep(0.2)  # every thread is waiting on `start`
    print("burst start", time.strftime("%H:%M:%S"), "hosts", len(hosts), "server", f"{SERVER}:{PORT}")
    t0 = time.perf_counter()
    start.set()
    for t in threads:
        t.join()
    wall = (time.perf_counter() - t0) * 1000
    print(f"burst wall {wall:.0f} ms")

    print(f"{'A ms':>7} {'A n':>3} {'AAAA ms':>8} {'AAAA n':>6} {'rcode':>5}  host")
    rows = []
    for h in hosts:
        a_ms, _, a_n = out[(h, A)]
        q_ms, q_rcode, q_n = out[(h, AAAA)]
        rows.append((a_ms, a_n, q_ms, q_n, q_rcode, h))
    for a_ms, a_n, q_ms, q_n, q_rcode, h in sorted(rows, key=lambda r: -r[0]):
        note = ""
        if q_n > 0:
            note = "   <-- AAAA passed"
        elif q_n < 0:
            note = "   <-- AAAA " + out.get((h, AAAA, "err"), "error")
        if a_n < 0:
            note += "   <-- A " + out.get((h, A, "err"), "error")
        print(f"{a_ms:7.1f} {a_n:3d} {q_ms:8.1f} {q_n:6d} {str(q_rcode):>5}  {h}{note}")

    a = sorted(r[0] for r in rows)
    q = sorted(r[2] for r in rows)
    passed = sum(1 for r in rows if r[3] > 0)
    failed = sum(1 for r in rows if r[3] < 0 or r[1] < 0)
    with_a = [r for r in rows if r[1] > 0]
    slower = sum(1 for r in with_a if r[2] >= r[0])
    print(
        f"A    median {a[len(a)//2]:.1f} ms  max {a[-1]:.1f} ms\n"
        f"AAAA median {q[len(q)//2]:.1f} ms  max {q[-1]:.1f} ms\n"
        f"AAAA passed (non-empty) {passed} of {len(rows)}   errors {failed}\n"
        f"hosts with A whose AAAA was not faster than the A: {slower} of {len(with_a)}"
    )


if __name__ == "__main__":
    main()
