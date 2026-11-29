#!/usr/bin/env python3
"""Ask the upstream resolver directly, the way mosdns's UDP upstream does:
many queries multiplexed on ONE socket, told apart by their IDs only.

Under prefer_ipv4 and prefer_probe a name asked for A and AAAA together
reaches the upstream as two A queries with the same question (the client's
and the reference one) and one AAAA query. mosdns sends them from the same
UDP socket. This script does the same for every host in huawei_hosts.txt and
reports queries that got no reply within a second, which is when mosdns
resends (pkg/upstream/transport/conn_traditional.go), and queries that got
none at all.

upstream_dup_probe.py sends the same questions from one socket per query.

Usage: upstream_same_socket_probe.py [--rounds N] [--gap S] [--server IP] [--no-dup]
"""
import argparse
import collections
import socket
import struct
import time
from pathlib import Path

SO_BINDTODEVICE = 25
DEV = b"enp1s0f1np1\x00"
A, AAAA = 1, 28


def build_query(name, qtype, tid):
    q = b"".join(bytes([len(lab)]) + lab.encode() for lab in name.rstrip(".").split(".") if lab)
    header = struct.pack(">HHHHHH", tid, 0x0100, 1, 0, 0, 1)
    opt = b"\x00" + struct.pack(">HHIH", 41, 1200, 0, 0)
    return header + q + b"\x00" + struct.pack(">HH", qtype, 1) + opt


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rounds", type=int, default=40)
    ap.add_argument("--gap", type=float, default=2.0)
    ap.add_argument("--server", default="192.168.6.1")
    ap.add_argument("--no-dup", action="store_true", help="control: one A and one AAAA per host")
    ap.add_argument("--wait", type=float, default=3.0, help="seconds to wait for replies")
    args = ap.parse_args()

    hosts = (Path(__file__).resolve().parent / "huawei_hosts.txt").read_text().split()
    plan = [(A, "A#1"), (AAAA, "AAAA")] if args.no_dup else [(A, "A#1"), (A, "A#2"), (AAAA, "AAAA")]
    print(f"server {args.server}  one socket for all  per host {[l for _, l in plan]}  rounds {args.rounds}")

    totals = collections.Counter()
    for rnd in range(1, args.rounds + 1):
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.setsockopt(socket.SOL_SOCKET, SO_BINDTODEVICE, DEV)
        s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 1 << 20)
        s.connect((args.server, 53))
        pending = {}
        tid = 1000 * (rnd % 60)
        packets = []
        for h in hosts:
            for qtype, label in plan:
                tid += 1
                pending[tid] = (h, label)
                packets.append(build_query(h, qtype, tid))
        t0 = time.perf_counter()
        for p in packets:
            s.send(p)
        got = {}
        s.settimeout(0.05)
        while pending.keys() - got.keys() and time.perf_counter() - t0 < args.wait:
            try:
                data = s.recv(65535)
            except socket.timeout:
                continue
            if len(data) < 12:
                continue
            rid = struct.unpack(">H", data[:2])[0]
            if rid in pending and rid not in got:
                got[rid] = ((time.perf_counter() - t0) * 1000, struct.unpack(">H", data[2:4])[0] & 0xF)
        s.close()

        late = [(pending[i], got[i][0]) for i in got if got[i][0] >= 1000]
        missing = [pending[i] for i in pending if i not in got]
        errors = [(pending[i], got[i][1]) for i in got if got[i][1] != 0]
        totals["sent"] += len(pending)
        totals["answered within 1s"] += sum(1 for i in got if got[i][0] < 1000)
        totals["answered after 1s"] += len(late)
        totals["no reply"] += len(missing)
        totals["rcode != 0"] += len(errors)
        if late or missing or errors:
            print(f"round {rnd:3d} {time.strftime('%H:%M:%S')}")
            for (h, label), ms in late:
                print(f"    late      {label:5} {ms:7.0f} ms  {h}")
            for h, label in missing:
                others = ", ".join(
                    f"{pending[i][1]} {got[i][0]:.0f}ms" if i in got else f"{pending[i][1]} none"
                    for i in pending
                    if pending[i][0] == h and pending[i][1] != label
                )
                print(f"    NO REPLY  {label:5} within {args.wait:.0f}s  {h}   (same host: {others})")
            for (h, label), rc in errors:
                print(f"    rcode {rc}   {label:5} {h}")
        time.sleep(args.gap)

    print("total  " + "  ".join(f"{k}={v}" for k, v in totals.items()))


if __name__ == "__main__":
    main()
