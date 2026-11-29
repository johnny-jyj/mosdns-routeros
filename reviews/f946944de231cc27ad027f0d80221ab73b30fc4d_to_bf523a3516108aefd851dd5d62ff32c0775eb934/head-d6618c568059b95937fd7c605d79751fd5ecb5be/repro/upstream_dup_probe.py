#!/usr/bin/env python3
"""Ask the upstream resolver directly, without mosdns, the way mosdns does in a
cold burst, and count the reply codes.

Written to find out where a FORMERR reply came from. Under prefer_ipv4 and
prefer_probe a name whose A and AAAA are asked together reaches the upstream
as two A queries (the client's and the reference one) and one AAAA query, all
at the same moment, each from its own UDP socket, each with an EDNS0 OPT.
This script sends exactly that for every host in huawei_hosts.txt.

Sockets are bound to enp1s0f1np1, as all test traffic must be.

Usage: upstream_dup_probe.py [--rounds N] [--no-dup] [--server IP]
  --no-dup   control: one A and one AAAA per host, no duplicate A
"""
import argparse
import collections
import os
import socket
import struct
import threading
import time
from pathlib import Path

SO_BINDTODEVICE = 25
DEV = b"enp1s0f1np1\x00"
A, AAAA = 1, 28
RCODE = {0: "NOERROR", 1: "FORMERR", 2: "SERVFAIL", 3: "NXDOMAIN", 4: "NOTIMP", 5: "REFUSED"}


def build_query(name, qtype, tid):
    q = b"".join(bytes([len(lab)]) + lab.encode() for lab in name.rstrip(".").split(".") if lab)
    # RD set, one question, one additional record: OPT with a 1200 byte UDP size.
    header = struct.pack(">HHHHHH", tid, 0x0100, 1, 0, 0, 1)
    opt = b"\x00" + struct.pack(">HHIH", 41, 1200, 0, 0)
    return header + q + b"\x00" + struct.pack(">HH", qtype, 1) + opt


def ask(server, host, qtype, label, start, out):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, SO_BINDTODEVICE, DEV)
    s.settimeout(5)
    s.connect((server, 53))
    tid = struct.unpack(">H", os.urandom(2))[0]
    packet = build_query(host, qtype, tid)
    start.wait()
    t0 = time.perf_counter()
    try:
        s.send(packet)
        while True:
            data = s.recv(65535)
            if len(data) >= 12 and struct.unpack(">H", data[:2])[0] == tid:
                break
        flags, _, an = struct.unpack(">HHH", data[2:8])
        out.append((host, label, flags & 0xF, an, (time.perf_counter() - t0) * 1000))
    except (socket.timeout, OSError) as e:
        out.append((host, label, type(e).__name__, 0, (time.perf_counter() - t0) * 1000))
    finally:
        s.close()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rounds", type=int, default=20)
    ap.add_argument("--no-dup", action="store_true")
    ap.add_argument("--server", default="192.168.6.1")
    ap.add_argument("--gap", type=float, default=1.5, help="seconds between rounds")
    ap.add_argument("--slow-ms", type=float, default=400, help="report NOERROR replies slower than this")
    args = ap.parse_args()

    hosts = (Path(__file__).resolve().parent / "huawei_hosts.txt").read_text().split()
    plan = [(A, "A#1"), (AAAA, "AAAA")] if args.no_dup else [(A, "A#1"), (A, "A#2"), (AAAA, "AAAA")]
    print(f"server {args.server}  hosts {len(hosts)}  per host {[l for _, l in plan]}  rounds {args.rounds}")

    totals = collections.Counter()
    odd = []
    slow = []
    all_ms = []
    for rnd in range(1, args.rounds + 1):
        out, start, threads = [], threading.Event(), []
        for h in hosts:
            for qtype, label in plan:
                threads.append(threading.Thread(target=ask, args=(args.server, h, qtype, label, start, out)))
        for t in threads:
            t.start()
        time.sleep(0.2)
        stamp = time.strftime("%H:%M:%S")
        start.set()
        for t in threads:
            t.join()
        codes = collections.Counter(RCODE.get(r[2], str(r[2])) for r in out)
        totals.update(codes)
        all_ms.extend(r[4] for r in out if r[2] == 0)
        line = "  ".join(f"{k}={v}" for k, v in sorted(codes.items()))
        print(f"round {rnd:2d} {stamp}  {line}")
        for host, label, rcode, an, ms in out:
            if rcode == 0 and ms >= args.slow_ms:
                slow.append((rnd, host, label, ms))
                print(f"    SLOW     {label:5} {ms:7.1f} ms  {host}")
            if rcode != 0:
                odd.append((rnd, host, label, rcode, ms))
                print(f"    {RCODE.get(rcode, rcode)}  {label:5} {ms:7.1f} ms  {host}")
                for h2, l2, r2, an2, ms2 in out:
                    if h2 == host and l2 != label:
                        print(f"      same host, same round: {l2:5} {RCODE.get(r2, r2)} answers={an2} {ms2:7.1f} ms")
        time.sleep(args.gap)

    print("total  " + "  ".join(f"{k}={v}" for k, v in sorted(totals.items())))
    print(f"replies that were not NOERROR: {len(odd)} of {sum(totals.values())}")
    all_ms.sort()
    if all_ms:
        pct = lambda p: all_ms[int((len(all_ms) - 1) * p)]
        print(
            f"NOERROR latency ms: p50 {pct(0.5):.1f}  p99 {pct(0.99):.1f}  p99.9 {pct(0.999):.1f}  max {all_ms[-1]:.1f}"
            f"   slower than {args.slow_ms:.0f} ms: {len(slow)}"
        )


if __name__ == "__main__":
    main()
