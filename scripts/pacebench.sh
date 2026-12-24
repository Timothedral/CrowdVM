#!/usr/bin/env bash
# Measures small calls and the round trip next to bulk transfers between the
# server and what is behind its link (internal/mux/pacelab_test.go).
#   scripts/pacebench.sh [CASES] [MBIT_TO_SERVER,MBIT_FROM_SERVER] [RTT_MS]
# CASES: "down1 up4 both8,down1": each word gets network namespaces of its own
# (no root needed) and runs next to the others, JOBS=5 at a time; use JOBS=1 at
# 1000 Mbit/s. MBIT "vary" changes the link between 20 and 50 every 2 s;
# "stalls" is a 45 Mbit/s link that stops for 60 ms every 0.4 s, like powerline;
# "mixed" gives one peer in four 45 Mbit/s and the others 1000.
set -euo pipefail
cd "$(dirname "$0")/.."
bin=$(mktemp); trap 'rm -f "$bin"' EXIT
go test -c -o "$bin" ./internal/mux/
lab='
	export CROWDVM_PACELAB=$4 RTT=$3
	mount -t tmpfs none /run; mkdir /run/netns
	ip netns add P
	p() { ip netns exec P "$@"; }
	ip link add s0 type veth peer name p0 netns P
	ip addr add 10.9.0.1/24 dev s0; ip link set s0 up; ip link set lo up; p ip link set lo up
	for i in 11 12 13 14; do p ip addr add 10.9.0.$i/24 dev p0; done; p ip link set p0 up
	in=${2%,*} out=${2#*,}
	# A queue of 500 ms; below 500 Mbit/s one packet at a time, like a real card.
	shape() {
		local q="root netem delay $(awk "BEGIN{print $RTT/2}")ms limit $((${3:-50} * 42 + 100)) rate"
		p tc qdisc replace dev p0 $q $1mbit; tc qdisc replace dev s0 $q $2mbit
	}
	if [ "$in" = vary ] || [ "$in" = stalls ] || [ "$in" = mixed ] || [ "$in" -lt 500 ]; then ip link set s0 gso_max_segs 1; p ip link set p0 gso_max_segs 1; fi
	if [ "$in" = vary ]; then
		shape 20 20
		while :; do for r in 50 30 45 25 20; do sleep 2; shape $r $r; done; done & vary=$!
		trap "kill $vary" EXIT
	elif [ "$in" = stalls ]; then
		shape 45 45
		while :; do sleep 0.4; (RTT=120; shape 45 45); shape 45 45; done & vary=$!
		trap "kill $vary" EXIT
	elif [ "$in" = mixed ]; then
		for d in s0:dst p0:src; do
			n=env; [ $d = p0:src ] && n=p
			$n tc qdisc add dev ${d%:*} root handle 1: prio bands 2 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0
			$n tc qdisc add dev ${d%:*} parent 1:1 netem delay $(awk "BEGIN{print $RTT/2}")ms rate 1000mbit limit 40000
			$n tc qdisc add dev ${d%:*} parent 1:2 netem delay $(awk "BEGIN{print $RTT/2}")ms rate 45mbit limit 1900
			$n tc filter add dev ${d%:*} parent 1: protocol ip u32 match ip ${d#*:} 10.9.0.11 flowid 1:2
		done
	else
		shape $in $out $in
	fi
	"$1" -test.run "^TestPaceLab$" -test.timeout 100s | grep -v --line-buffered "^PASS"
'
# --kill-child: nothing outlives its lab.
tr ' ' '\n' <<<"${1:-down1 down4 down8 up1 up4 up8 both1 both4 both8}" |
	xargs -P "${JOBS:-5}" -I{} unshare -rnmpf --kill-child --mount-proc bash -ec "$lab" _ "$bin" "${2:-45}" "${3:-3}" {}
