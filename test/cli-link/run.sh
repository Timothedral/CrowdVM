#!/bin/bash
# Old and new CLI against old and new guest agent on a bad link, in network
# namespaces (no root, no VM, nothing leaves this computer).
#
#   test/cli-link/run.sh faults [BASE]   table of the faults (about 2 min)
#   FAULTS="refuse9m silent9m" test/cli-link/run.sh faults   10 min each
#   test/cli-link/run.sh time [BASE]     `exec true` at 0, 50, 200 ms round trip
#
# BASE is the revision to compare with (default origin/stable).
set -u
here=$(cd "$(dirname "$0")" && pwd); repo=$(cd "$here/../.." && pwd)

# --- one case, inside its own user, mount, network and process namespace ---
if [ "${1-}" = case ]; then
  B=$2 cli=$3 guest=$4 name=$5 rtt=${6-20} D=$(mktemp -d "$2/case.XXXXXX")
  export CROWDVM_CONFIG_DIR=$D/cfg CROWDVM_API_BASE=http://10.99.0.1:8420/api/v1 CROWDVM_API_KEY=cvm_test CROWDVM_NO_BROWSER=1
  mkdir -p "$D/cfg" "$D/home" "$D/data/tmp" "$D/out"
  ip link set lo up
  unshare -n sleep 1000 > /dev/null 2>&1 & srv=$!
  sleep 0.2
  in_srv() { nsenter -t $srv -n "$@"; }
  ip link add c type veth peer name s netns $srv
  ip addr add 10.99.0.2/24 dev c; ip link set c up
  in_srv ip link set lo up; in_srv ip addr add 10.99.0.1/24 dev s; in_srv ip link set s up
  tc qdisc add dev c root netem delay ${rtt}ms limit 100000 # one way holds all of the round trip
  in_srv tc qdisc add dev s root netem delay 0ms limit 100000
  echo 'export TAR_OPTIONS=--no-same-owner' > "$D/home/.profile" # one uid here
  # The guest agent sees its home and /tmp where a sandbox has them.
  echo '{"sandboxId":"bx_link0001","token":"tok"}' > "$D/guest.json"
  in_srv unshare -m bash -c "mount -t tmpfs none /home; mkdir /home/user; mount --bind $D/home /home/user; mount --bind $D/data/tmp /tmp
    exec $B/$([ $cli = ssh ] && echo new || echo $guest)/crowdvm-guest --config $D/guest.json --home /home/user --data-dir $D/data --unprivileged --listen 127.0.0.1:7070" > "$D/guest.log" 2>&1 &
  link() { in_srv "$B/cli-link" -dev s "$@" > "$D/link.log" 2>&1 & }
  cvm() { timeout -s INT 900 "$B/$cli/crowdvm" "$@" > "$D/stdout" 2> "$D/stderr"; code=$?; }
  X=bx_link0001 T0=
  begin() { in_srv bash -c 'until (: < /dev/tcp/127.0.0.1/7070) 2>/dev/null; do sleep 0.1; done'; sleep 0.3; T0=$(date +%s%N); }
  command='echo x >> /home/user/ran; echo start; sleep SECS; echo end; exit 7'
  ran() { cat "$D/home/ran" 2>/dev/null | wc -l; }
  # good WANTCODE: the right exit code, all output, run exactly once
  verdict=LOST
  check() { sleep 2; [ "$code" = 7 ] && [ "$(cat "$D/stdout")" = $'start\nend' ] && [ "$(ran)" = 1 ] && verdict=ok; note="exit $code, ran $(ran)x, output: $(tr '\n' ' ' < "$D/stdout")"; }
  case $name in
  cut)       link -fault cut -after 2s -for 26s; begin; cvm exec $X --timeout 0 "${command/SECS/30}"; check;;
  refuse)    link -fault refuse -for 25s; begin; cvm exec $X --timeout 90 "${command/SECS/35}"; check;;
  ended)     link -fault refuse -for 25s; begin; cvm exec $X --timeout 15 "${command/SECS/8}"; check;;
  502)       link -fault 502 -for 25s; begin; cvm exec $X --timeout 90 "${command/SECS/35}"; check;;
  silent)    link -fault silent -for 40s; begin; cvm exec $X --timeout 90 "${command/SECS/20}"; check;;
  away)      link -fault refuse -after 0s -for 20s; begin; cvm exec $X --timeout 60 "${command/SECS/1}"; check;;
  dropstart) link -fault drop-start; begin; cvm exec $X --timeout 60 "${command/SECS/1}"; check
             # A 0.1.4 guest cannot tell whether it ran: the right end is to say so.
             [ $guest = old ] && [ "$code" = 125 ] && [ "$(ran)" -le 1 ] && grep -q unknown "$D/stderr" && verdict=ok;;
  sleep)     link -fault refuse -for 10s; begin
             "$B/$cli/crowdvm" exec $X --timeout 0 "${command/SECS/20}" > "$D/stdout" 2> "$D/stderr" & p=$!
             sleep 2; kill -STOP $p; sleep 25; kill -CONT $p; wait $p; code=$?; check;;
  gone)      link -fault refuse -for 1000s; begin; CROWDVM_PATIENCE=5 cvm exec $X --timeout 90 "${command/SECS/12}"; sleep 8
             [ "$code" = 125 ] && [ "$(ran)" = 1 ] && verdict=ok; note="exit $code: $(tail -n1 "$D/stderr" | cut -c1-150)";;
  refuse9m)  link -fault refuse -for 9m; begin; cvm exec $X --timeout 0 "${command/SECS/60}"; check;;
  silent9m)  link -fault silent -for 9m; begin; cvm exec $X --timeout 0 "${command/SECS/60}"; check;;
  push)      mkdir "$D/up"; for i in 1 2 3; do head -c 8000000 /dev/urandom > "$D/up/$i"; done
             link -fault cutonce; begin; cvm push $X "$D/up" --to /home/user/up; diff -r "$D/up" "$D/home/up" > /dev/null 2>&1 && [ $code = 0 ] && verdict=ok
             note="exit $code: $(tail -n1 "$D/stderr" | cut -c1-120)";;
  new)       link -fault drop-create; begin; cvm new --json=false; n=$(grep -c CREATED "$D/link.log")
             [ $code = 0 ] && [ "$n" = 1 ] && [ "$(cat "$D/stdout")" = $X ] && verdict=ok; note="exit $code, created $n: $(tail -n1 "$D/stderr" | cut -c1-120)";;
  delete)    link; begin; cvm delete $X --yes; [ $code = 0 ] && verdict=ok; note="exit $code";;
  wait|waitcut|until) # how long after the end of the job does the wait return?
             [ $name = waitcut ] && f="-fault cut -after 1s -for 60s"; link ${f-}; begin; j='sleep 12; date +%s%N > /home/user/ended; echo end; exit 7'
             cvm exec $X --detach --json=false "$j"; pid=$(cat "$D/stdout")
             if [ $name = until ]; then cvm wait $X --until 'test -e /home/user/ended'; want=0; else cvm wait $X "$pid"; want=7; fi
             now=$(date +%s%N); if [ $code = $want ]; then verdict=ok; note="exit $code, $(((now-$(cat "$D/home/ended"))/1000000)) ms after the end"; else note="exit $code"; fi;;
  late|lateuntil) # --timeout runs out while the link is away
             link -fault refuse -after 1s -for 60s; begin; cvm exec $X --detach --json=false "sleep 60"; pid=$(cat "$D/stdout"); a=$(date +%s)
             if [ $name = late ]; then cvm wait $X "$pid" --timeout 8; else cvm wait $X --until false --timeout 8; fi
             a=$(($(date +%s)-a)); [ $code = 124 ] && [ $a -le 14 ] && verdict=ok; note="exit $code after ${a}s of --timeout 8";;
  time) if [ $cli = ssh ]; then # for comparison: a new connection, and one kept open
               ssh-keygen -qt ed25519 -N '' -f "$D/key"; cp "$D/key.pub" "$D/auth"; uid=1000
               printf 'ListenAddress 10.99.0.1\nPort 2222\nHostKey %s/key\nAuthorizedKeysFile %s/auth\nStrictModes no\nUsePAM no\nPidFile none\n' "$D" "$D" > "$D/sshd.conf"
               in_srv unshare -U --map-user=$uid --map-group=$uid /usr/bin/sshd -D -e -f "$D/sshd.conf" > "$D/sshd.log" 2>&1 & sleep 1
               me=$(unshare -U --map-user=$uid --map-group=$uid id -un)
               o="-F none -p 2222 -i $D/key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o BatchMode=yes"
               [ "$guest" = open ] && o="$o -S $D/mux" && ssh $o -MNf $me@10.99.0.1 > /dev/null 2>&1
               cvm() { ssh $o $me@10.99.0.1 true > /dev/null 2> "$D/stderr"; code=$?; }
             fi
             link; begin
             for i in $(seq 11); do a=$(date +%s%N); cvm exec $X true; [ $code = 0 ] || echo "exec failed: $(cat "$D/stderr")" >&2; b=$(date +%s%N); [ $i = 1 ] || echo $(((b-a)/1000)); done |
               sort -n | awk '{v[NR]=$1} END {printf "%.1f %.1f %.1f", v[int((NR+1)/2)]/1000, v[1]/1000, v[NR]/1000}' > "$D/ms"
             read -r med lo hi < "$D/ms"; n=$(grep -c "/api/v1/" "$D/link.log")
             printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$rtt" "$cli" "$guest" "$med" "$lo" "$hi" "$((n / 11))"; exit;;
  esac
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$name" "$cli" "$guest" "$verdict" "$((($(date +%s%N)-T0)/1000000000))s" "$note"
  exit
fi

mode=${1:-faults} base=${2:-origin/stable}
B=$(mktemp -d /var/tmp/cvm-link.XXXX); [ -n "${KEEP-}" ] && echo "kept: $B" >&2 || trap 'rm -rf "$B"' EXIT
export GOFLAGS=-p=4 CGO_ENABLED=0
mkdir -p "$B/old" "$B/new" "$B/src"
git -C "$repo" archive "$base" | tar -x -C "$B/src"
(cd "$B/src" && nice -n 19 go build -o "$B/old/" ./cmd/crowdvm ./cmd/crowdvm-guest) || exit 1
(cd "$repo" && nice -n 19 go build -o "$B/new/" ./cmd/crowdvm ./cmd/crowdvm-guest && go build -o "$B/cli-link" ./test/cli-link) || exit 1
one() { unshare -rnmpf --kill-child --mount-proc --propagation private bash "$here/run.sh" case "$B" "$@"; }
export -f one; export B here

if [ "$mode" = time ]; then
  # Round trips = slope of the fastest run from 0 to 200 ms: a busy computer does not change that.
  printf 'round trip\tCLI\tguest\tmedian ms\tmin\tmax\trequests\n'
  for rtt in 0 50 200; do for cg in "old old" "new old" "old new" "new new" "ssh new-conn" "ssh open"; do echo "$cg time $rtt"; done; done |
    xargs -P 6 -I{} bash -c 'one {}' | sort -t$'\t' -k2,3 -k1,1n | tee "$B/time"
  awk -F'\t' '$1==0 {a[$2" "$3]=$5} $1==200 {printf "%s: %.1f round trips\n", $2" "$3, ($5-a[$2" "$3])/200}' "$B/time"
  exit
fi
printf 'fault\tCLI\tguest\tresult\ttook\tdetail\n'
for f in ${FAULTS:-cut refuse ended 502 silent away dropstart sleep gone push new delete wait waitcut until late lateuntil}; do
  for cg in "old old" "new old" "old new" "new new"; do echo "$cg $f"; done
done | xargs -P 30 -I{} bash -c 'one {}' | sort -k1,1 -k2,2r -k3,3r
