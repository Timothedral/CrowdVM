#!/usr/bin/env bash
# Times `crowdvm new` end to end (test/e2e/bootbench_test.go).
#   scripts/bootbench.sh [RTT_MS]     RTT_MS: round trip to the server, for the
#                                     node, the guest and the CLI (default 0)
# CROWDVM_BOOTBENCH, _MBPS, _BIN and _CMD: see the test. Runs in a network
# namespace of its own (no root needed); needs KVM and image v4.
set -euo pipefail
cd "$(dirname "$0")/.."
rtt=${1:-0}
export CROWDVM_E2E=1 CROWDVM_BOOTBENCH=${CROWDVM_BOOTBENCH:-5} CROWDVM_BOOTBENCH_PORT=18420 # and the 3 after it
export CROWDVM_E2E_IMAGE=${CROWDVM_E2E_IMAGE:-$HOME/.local/share/crowdvm-dev/images/ubuntu-24.04-crowdvm-v4.qcow2}
go test -c -o "${TMPDIR:-/tmp}/bootbench.e2e.test" ./test/e2e/
cd test/e2e
# prio, not the root qdisc: only packets to or from the servers' ports wait.
unshare -n --map-current-user --keep-caps bash -c '
	set -e
	ip link set lo up
	if [ "$1" != 0 ]; then
		half=$(awk "BEGIN{print $1/2}")
		tc qdisc add dev lo root handle 1: prio bands 4 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0
		tc qdisc add dev lo parent 1:4 handle 40: netem delay "${half}ms" limit 100000
		for m in "dport" "sport"; do
			tc filter add dev lo parent 1: protocol ip u32 match ip protocol 6 0xff match ip $m '"$CROWDVM_BOOTBENCH_PORT"' 0xfffc flowid 1:4
		done
	fi
	exec "$2" -test.run "${3:-TestBootBench}" -test.v -test.timeout 40m' _ "$rtt" "${TMPDIR:-/tmp}/bootbench.e2e.test" "${BENCH_RUN:-TestBootBench}"
