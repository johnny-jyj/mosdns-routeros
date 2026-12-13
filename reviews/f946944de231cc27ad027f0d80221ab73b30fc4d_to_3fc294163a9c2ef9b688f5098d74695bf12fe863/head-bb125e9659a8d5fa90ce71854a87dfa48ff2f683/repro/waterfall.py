#!/usr/bin/env python3
"""Browser-style waterfall: DNS, TCP, TLS, TTFB, body. Like the F12 network panel.

DNS to 127.0.0.1 is not bound to a device. TCP always uses enp1s0f1np1.
A and AAAA are sent together, the same way a browser does.
"""
import gzip
import re
import socket
import ssl
import struct
import sys
import threading
import time
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from html.parser import HTMLParser
from urllib.parse import urljoin, urlparse

SO_BINDTODEVICE = 25
DEV = b"enp1s0f1np1\x00"
UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)
CTX = ssl.create_default_context()
URL_RE = re.compile(rb"https?://[a-zA-Z0-9._~:/?#\[\]@!$&()*+,;=%-]{8,}")
CSS_URL_RE = re.compile(r"""url\(\s*['"]?([^'")]+)['"]?\s*\)""", re.I)
T0 = time.perf_counter()
WALL = time.strftime("%H:%M:%S")


def ms_since():
    return (time.perf_counter() - T0) * 1000


def build_query(name, qtype, tid):
    header = struct.pack(">HHHHHH", tid & 0xFFFF, 0x0100, 1, 0, 0, 0)
    q = b""
    for lab in name.rstrip(".").split("."):
        if not lab:
            continue
        q += bytes([len(lab)]) + lab.encode()
    return header + q + b"\x00" + struct.pack(">HH", qtype, 1)


def skip_name(data, off):
    jumped = False
    end = off
    for _ in range(40):
        if off >= len(data):
            break
        n = data[off]
        if n == 0:
            off += 1
            return off if not jumped else end
        if n & 0xC0 == 0xC0:
            if not jumped:
                end = off + 2
            off = ((n & 0x3F) << 8) | data[off + 1]
            jumped = True
            continue
        off += 1 + n
        if not jumped:
            end = off
    return end


def parse_a(data):
    if len(data) < 12:
        return []
    qd, an = struct.unpack(">HHHHHH", data[:12])[2:4]
    off = 12
    for _ in range(qd):
        off = skip_name(data, off) + 4
    ips = []
    for _ in range(an):
        off = skip_name(data, off)
        if off + 10 > len(data):
            break
        rtype, _, _, rdlen = struct.unpack(">HHIH", data[off : off + 10])
        rdata = data[off + 10 : off + 10 + rdlen]
        off += 10 + rdlen
        if rtype == 1 and len(rdata) == 4:
            ips.append(".".join(str(b) for b in rdata))
    return ips


def dns_query(server, port, name, qtype):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    if not server.startswith("127."):
        s.setsockopt(socket.SOL_SOCKET, SO_BINDTODEVICE, DEV)
    s.settimeout(8)
    t0 = time.perf_counter()
    try:
        s.sendto(build_query(name, qtype, int(time.time() * 1e6) ^ qtype), (server, port))
        data, _ = s.recvfrom(65535)
    except socket.timeout:
        return (time.perf_counter() - t0) * 1000, []
    finally:
        s.close()
    return (time.perf_counter() - t0) * 1000, (parse_a(data) if qtype == 1 else [])


DNS_CACHE = {}
DNS_LOCK = threading.Lock()
HOST_SEM = defaultdict(lambda: threading.Semaphore(6))


def resolve(server, port, host):
    key = (server, port, host)
    with DNS_LOCK:
        hit = DNS_CACHE.get(key)
    if hit is not None:
        return 0.0, hit, True
    box = {}

    def run(qt, label):
        box[label] = dns_query(server, port, host, qt)

    threads = [
        threading.Thread(target=run, args=(1, "A")),
        threading.Thread(target=run, args=(28, "AAAA")),
    ]
    for t in threads:
        t.start()
    threads[0].join(timeout=9)
    ms, ips = box.get("A", (0.0, []))
    with DNS_LOCK:
        DNS_CACHE[key] = ips
    return ms, ips, False


def tcp_retrans(sock):
    try:
        info = sock.getsockopt(socket.IPPROTO_TCP, socket.TCP_INFO, 64)
    except OSError:
        return None
    cur = info[2] if len(info) > 2 else 0
    total = struct.unpack_from("<I", info, 36)[0] if len(info) >= 40 else 0
    return cur, total


def recvall(sock, n, data):
    while len(data) < n and len(data) < 2_000_000:
        chunk = sock.recv(min(65536, n - len(data)))
        if not chunk:
            break
        data += chunk
    return data


def read_http(sock, want_body):
    sock.settimeout(8)
    buf = b""
    t0 = time.perf_counter()
    ttfb = None
    while b"\r\n\r\n" not in buf and len(buf) < 1_000_000:
        chunk = sock.recv(65536)
        if not chunk:
            break
        if ttfb is None:
            ttfb = (time.perf_counter() - t0) * 1000
        buf += chunk
    if b"\r\n\r\n" not in buf:
        raise TimeoutError("no http header")
    head, pending = buf.split(b"\r\n\r\n", 1)
    lines = head.decode("iso-8859-1", "replace").split("\r\n")
    parts = lines[0].split()
    code = int(parts[1]) if len(parts) > 1 and parts[1].isdigit() else 0
    headers = {}
    for line in lines[1:]:
        if ":" in line:
            k, v = line.split(":", 1)
            headers[k.strip().lower()] = v.strip()
    if not want_body:
        return headers, b"", code, ttfb or 0
    if "chunked" in headers.get("transfer-encoding", "").lower():
        data = pending
        out = b""
        while len(out) < 2_000_000:
            while b"\r\n" not in data:
                chunk = sock.recv(65536)
                if not chunk:
                    return headers, out, code, ttfb or 0
                data += chunk
            line, data = data.split(b"\r\n", 1)
            size = int(line.split(b";", 1)[0] or b"0", 16)
            if size == 0:
                break
            data = recvall(sock, size + 2, data)
            out += data[:size]
            data = data[size + 2 :]
        body = out
    elif headers.get("content-length", "").isdigit():
        need = min(int(headers["content-length"]), 2_000_000)
        body = recvall(sock, need, pending)
    else:
        body = pending
        while len(body) < 2_000_000:
            try:
                chunk = sock.recv(65536)
            except socket.timeout:
                break
            if not chunk:
                break
            body += chunk
    if "gzip" in headers.get("content-encoding", ""):
        try:
            body = gzip.decompress(body)
        except Exception:
            pass
    return headers, body, code, ttfb or 0


def fetch_one(server, port, url, kind):
    p = urlparse(url)
    host = p.hostname or ""
    port_n = p.port or (443 if p.scheme == "https" else 80)
    path = p.path or "/"
    if p.query:
        path += "?" + p.query
    row = {
        "t": ms_since(),
        "url": url,
        "kind": kind,
        "host": host,
        "dns_ms": None,
        "connect_ms": None,
        "tls_ms": None,
        "ttfb_ms": None,
        "body_ms": None,
        "code": None,
        "error": None,
        "ip": None,
        "nips": 0,
        "retrans": None,
        "cached_dns": False,
    }
    sem = HOST_SEM[host]
    sem.acquire()
    sock = None
    raw = None
    try:
        dns_ms, ips, cached = resolve(server, port, host)
        row["dns_ms"] = dns_ms
        row["cached_dns"] = cached
        row["nips"] = len(ips)
        if not ips:
            row["error"] = "no-A"
            return row, b""
        ip = ips[0]
        row["ip"] = ip
        raw = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        raw.setsockopt(socket.SOL_SOCKET, SO_BINDTODEVICE, DEV)
        raw.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        raw.settimeout(8)
        t0 = time.perf_counter()
        raw.connect((ip, port_n))
        row["connect_ms"] = (time.perf_counter() - t0) * 1000
        t1 = time.perf_counter()
        if p.scheme == "https":
            sock = CTX.wrap_socket(raw, server_hostname=host)
            raw = None
            row["tls_ms"] = (time.perf_counter() - t1) * 1000
            out = sock
        else:
            row["tls_ms"] = 0.0
            out = raw
            raw = None
            sock = out
        req = (
            f"GET {path} HTTP/1.1\r\nHost: {host}\r\nUser-Agent: {UA}\r\n"
            "Accept: */*\r\nAccept-Encoding: gzip\r\nConnection: close\r\n\r\n"
        )
        out.sendall(req.encode())
        want = kind in ("document", "js", "css")
        tb = time.perf_counter()
        headers, body, code, ttfb = read_http(out, want)
        row["ttfb_ms"] = ttfb
        row["body_ms"] = (time.perf_counter() - tb) * 1000
        row["code"] = code
        rt = tcp_retrans(out)
        if rt is not None:
            row["retrans"] = rt[1]
        if code in (301, 302, 303, 307, 308) and headers.get("location"):
            row["redirect"] = urljoin(url, headers["location"])
        return row, body if want else b""
    except Exception as e:
        row["error"] = type(e).__name__
        if sock is not None or raw is not None:
            rt = tcp_retrans(sock or raw)
            if rt is not None:
                row["retrans"] = rt[1]
        if row["dns_ms"] is None:
            row["dns_ms"] = 0
        return row, b""
    finally:
        for s in (sock, raw):
            if s is not None:
                try:
                    s.close()
                except Exception:
                    pass
        sem.release()


class Collector(HTMLParser):
    def __init__(self, base):
        super().__init__()
        self.base = base
        self.css = []
        self.js = []
        self.other = []

    def add(self, bucket, raw):
        if not raw or raw.startswith(("data:", "javascript:", "blob:", "#")):
            return
        absu = urljoin(self.base, raw.strip()).split("#", 1)[0]
        if urlparse(absu).scheme in ("http", "https"):
            bucket.append(absu)

    def handle_starttag(self, tag, attrs):
        d = {k.lower(): (v or "") for k, v in attrs if k}
        if tag == "link":
            rel = d.get("rel", "").lower()
            if "stylesheet" in rel or "preload" in rel or "modulepreload" in rel:
                self.add(self.css if "stylesheet" in rel else self.js, d.get("href"))
        elif tag == "script" and d.get("src"):
            self.add(self.js, d.get("src"))
        elif tag == "img":
            self.add(self.other, d.get("src") or d.get("data-src"))
        elif tag == "source":
            self.add(self.other, d.get("src"))


def unique(urls, limit):
    out = []
    seen = set()
    for u in urls:
        if not u or u in seen:
            continue
        seen.add(u)
        out.append(u)
        if len(out) >= limit:
            break
    return out


def run_batch(server, dnsport, urls, kind):
    rows = []
    bodies = {}
    if not urls:
        return rows, bodies
    with ThreadPoolExecutor(max_workers=32) as ex:
        futs = [ex.submit(fetch_one, server, dnsport, u, kind) for u in urls]
        for fut in as_completed(futs):
            row, body = fut.result()
            rows.append(row)
            if body:
                bodies[row["url"]] = body
    return rows, bodies


def discover_from_bodies(bodies, seen):
    found = []
    for blob in bodies.values():
        if not isinstance(blob, (bytes, bytearray)):
            continue
        text = blob.decode("utf-8", "replace")
        for m in CSS_URL_RE.findall(text):
            if m.startswith(("data:", "javascript:")):
                continue
            if m.startswith("http"):
                found.append(m.split("#", 1)[0])
        for raw in URL_RE.findall(blob):
            u = raw.decode("ascii", "ignore").rstrip(".,);'\"")
            found.append(u)
    per_host = defaultdict(int)
    wave = []
    for u in found:
        host = urlparse(u).hostname
        if not host or u in seen:
            continue
        if per_host[host] >= 1:
            continue
        per_host[host] += 1
        seen.add(u)
        wave.append(u)
        if len(wave) >= 40:
            break
    return wave


def load_page(server, dnsport, page):
    global DNS_CACHE, HOST_SEM, T0, WALL
    DNS_CACHE = {}
    HOST_SEM = defaultdict(lambda: threading.Semaphore(6))
    T0 = time.perf_counter()
    WALL = time.strftime("%H:%M:%S")
    row, body = fetch_one(server, dnsport, page, "document")
    rows = [row]
    html = body.decode("utf-8", "replace") if body else ""
    c = Collector(row.get("redirect") and urlparse(row["redirect"]).geturl() or page)
    # redirects of the document
    guard = 0
    while row.get("redirect") and guard < 4:
        guard += 1
        nxt = row["redirect"]
        row, body = fetch_one(server, dnsport, nxt, "document")
        rows.append(row)
        html = body.decode("utf-8", "replace") if body else html
        c = Collector(nxt)
    if html:
        try:
            c.feed(html)
        except Exception:
            pass
    css = unique(c.css, 30)
    js = unique(c.js, 40)
    other = unique(c.other, 20)
    t_doc = ms_since()
    css_rows, css_bodies = run_batch(server, dnsport, css, "css")
    js_rows, js_bodies = run_batch(server, dnsport, js, "js")
    other_rows, _ = run_batch(server, dnsport, other, "img")
    rows.extend(css_rows + js_rows + other_rows)
    t_first = ms_since()
    seen = set([page] + css + js + other)
    wave = discover_from_bodies({**css_bodies, **js_bodies, "doc": html.encode()}, seen)
    wave_rows, _ = run_batch(server, dnsport, wave, "discovered")
    rows.extend(wave_rows)
    t_all = ms_since()
    return {
        "wall": WALL,
        "doc": t_doc,
        "first": t_first,
        "all": t_all,
        "rows": rows,
        "n_css": len(css),
        "n_js": len(js),
        "n_img": len(other),
        "n_discovered": len(wave),
    }


def fmt(v):
    if v is None:
        return "   -"
    return f"{v:4.0f}"


def summarize(title, result):
    rows = result["rows"]
    print(
        f"\n======== {title}  start {result['wall']}\n"
        f"document done {result['doc']/1000:.2f}s | html subresources done {result['first']/1000:.2f}s | "
        f"plus hosts found in js/css {result['all']/1000:.2f}s\n"
        f"css {result['n_css']}  js {result['n_js']}  img {result['n_img']}  "
        f"discovered hosts {result['n_discovered']}  requests {len(rows)}"
    )
    print(
        f"{'t':>7} {'dns':>5} {'conn':>5} {'tls':>5} {'ttfb':>5} {'body':>5} "
        f"{'rtx':>4} {'ip':>2} {'st':>4} {'kind':<11} host"
    )
    for r in sorted(rows, key=lambda r: r["t"]):
        spent_mark = ""
        dns = r["dns_ms"] or 0
        conn = r["connect_ms"] or 0
        tls = r["tls_ms"] or 0
        if dns >= 300 or conn >= 300 or tls >= 300 or r["error"]:
            spent_mark = " <<"
        if r["error"]:
            spent_mark = " ERR " + r["error"]
        print(
            f"{r['t']:7.0f} {fmt(r['dns_ms'])} {fmt(r['connect_ms'])} {fmt(r['tls_ms'])} "
            f"{fmt(r['ttfb_ms'])} {fmt(r['body_ms'])} {fmt(r['retrans'])} {r['nips']:2d} "
            f"{str(r['code'] or '-'):>4} {r['kind']:<11} {r['host']}{spent_mark}"
        )
    hosts = defaultdict(list)
    for r in rows:
        hosts[r["host"]].append(r)
    print("-- per host: max dns, max connect, max tls, requests, errors --")
    ranked = sorted(hosts.items(), key=lambda kv: max((x["dns_ms"] or 0) for x in kv[1]), reverse=True)
    slow_hosts = 0
    for host, hs in ranked:
        md = max((x["dns_ms"] or 0) for x in hs)
        mc = max((x["connect_ms"] or 0) for x in hs)
        mt = max((x["tls_ms"] or 0) for x in hs)
        errs = sum(1 for x in hs if x["error"])
        if md >= 100 or mc >= 100 or mt >= 300 or errs:
            slow_hosts += 1
            print(f"  dns={md:6.0f} conn={mc:6.0f} tls={mt:6.0f} n={len(hs):2d} err={errs}  {host}")
    print(f"hosts {len(hosts)}  hosts with dns>=100 or conn>=100 or tls>=300 or error: {slow_hosts}")


def main():
    mode = sys.argv[1]
    page = sys.argv[2] if len(sys.argv) > 2 else "https://consumer.huawei.com/cn/mobileservices/mobilecloud/"
    if mode == "mosdns":
        server, port = "127.0.0.1", 5353
    elif mode == "gw6":
        server, port = "192.168.6.1", 53
    elif mode == "gw5":
        server, port = "192.168.5.1", 53
    else:
        raise SystemExit("usage: waterfall.py mosdns|gw6|gw5 [url]")
    summarize(f"{mode} {page}", load_page(server, port, page))


if __name__ == "__main__":
    main()
