#!/usr/bin/env bash
# What a real mosdns binary does with right and wrong `prefer_probe` and
# `probe_done` lines: start, or refuse to start and say why.
#
# No router and no upstream are involved: the configurations have a hosts
# plugin and one sequence, and no server.
#
#   check_config_validation.sh <mosdns binary>
set -u
BIN=$1
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
cd "$W" || exit 2

mk() { # mk <name> <sequence lines>
	printf 'log:\n  level: info\nplugins:\n  - tag: h\n    type: hosts\n    args:\n      entries:\n        - "example.test 192.0.2.1"\n  - tag: seq\n    type: sequence\n    args:\n%s\n' "$2" >"$1.yaml"
}
mk ok1 '      - exec: prefer_probe ipv4
      - exec: $h
      - exec: probe_done'
mk ok2 '      - exec: prefer_probe ipv6 300ms
      - exec: $h
      - exec: probe_done'
mk ok3 '      - exec: "prefer_probe   ipv4   1.5s  "
      - exec: $h'
mk ok4 '      - exec: prefer_probe ipv4 4999ms
      - exec: $h
      - exec: probe_done'
mk ok5 '      - exec: prefer_probe ipv4 2s
      - exec: $h
      - exec: probe_done'
mk bad1 '      - exec: prefer_probe'
mk bad2 '      - exec: prefer_probe ipv5'
mk bad3 '      - exec: prefer_probe ipv4 500'
mk bad4 '      - exec: prefer_probe ipv4 0s'
mk bad5 '      - exec: prefer_probe ipv4 1s 2s'
mk bad6 '      - exec: prefer_probe ipv4
      - exec: probe_done now'
mk bad7 '      - exec: prefer_probe IPv4'
mk bad8 '      - exec: prefer_probe ipv4 5s'
mk bad9 '      - exec: prefer_probe ipv4 10s'
mk bad10 '      - exec: prefer_probe ipv6 1h'

for f in ok1 ok2 ok3 ok4 ok5 bad1 bad2 bad3 bad4 bad5 bad6 bad7 bad8 bad9 bad10; do
	# A configuration that loads keeps running; stop it after 3s (exit 124).
	timeout -s INT 3 "$BIN" start -c $f.yaml >$f.log 2>&1
	rc=$?
	if grep -q "all plugins are loaded" $f.log; then st=LOADED; else st=REFUSED; fi
	line=$(grep -E '^ +- exec: "?prefer_probe|probe_done [a-z]' $f.yaml | tail -1 | sed -E 's/^ +- exec: //')
	why=$(grep -m1 -oE 'prefer_probe[^"]*got [^}]*|probe_done takes[^}]*|prefer_probe: [^}]*' $f.log | sed 's/\\"/"/g')
	printf '%-6s %-8s exit=%-3s %-32s %s\n' $f $st $rc "[$line]" "$why"
done | sed 's/[[:space:]]*$//'
