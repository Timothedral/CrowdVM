package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/spf13/cobra"
)

func (a *App) diagnosticsCmd() *cobra.Command {
	var since string
	cmd := &cobra.Command{
		Use: "diagnostics", Aliases: []string{"diag"}, Short: "What the network link, nodes, boots and transfers did", Args: cobra.NoArgs,
		Long: `Summarize what the server recorded: how full its network link was and with what,
how long small messages took to each node, what sandboxes used of what they
booked, and how long boots and snapshot transfers took. With --json (or piped)
it prints the records themselves, one JSON object per line.`,
		Example: "  crowdvm admin diagnostics --since 7d\n  crowdvm admin diagnostics --since 24h --json > diagnostics.jsonl",
		RunE: a.withClient(func(cmd *cobra.Command, c *client.Client, args []string) error {
			rc, err := c.AdminDiagnostics(cmd.Context(), since)
			if err != nil {
				return unsupported(err, "diagnostics")
			}
			defer rc.Close()
			if a.jsonOut {
				_, err := io.Copy(a.Out, rc)
				return err
			}
			var d diagSummary
			sc := bufio.NewScanner(rc)
			sc.Buffer(nil, 1<<20)
			for sc.Scan() {
				var r client.Object
				if json.Unmarshal(sc.Bytes(), &r) == nil {
					d.add(r)
				}
			}
			if err := sc.Err(); err != nil {
				return err
			}
			d.print(a.Out)
			return nil
		}),
	}
	cmd.Flags().StringVar(&since, "since", "24h", "how far back, e.g. 6h or 7d (30 days are kept)")
	return cmd
}

type samples []float64

func (v samples) at(p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return v[int(float64(len(v)-1)*p)]
}

func (v samples) mean() float64 {
	var sum float64
	for _, x := range v {
		sum += x
	}
	return sum / float64(max(len(v), 1))
}

type diagTraffic struct{ n, up, down, relayed float64 }

type diagNode struct {
	ping, vcpu, mem, cpu samples // vcpu, mem: booked share of what it lends, in %
}

type diagTransfer struct {
	n, failed, bytes, peer float64
	mbit                   samples
}

// diagSummary adds up the records of internal/server/diag.go.
type diagSummary struct {
	first, last                                              string
	minutes                                                  float64
	in, out, inPeak, outPeak                                 samples
	busy, full                                               float64
	traffic                                                  map[string]*diagTraffic
	nodes                                                    map[string]*diagNode
	cpuUsed, cpuBooked, memUsed, memBook, progUsed, progBook float64
	boots                                                    map[string]float64 // by result
	bootMs                                                   samples
	steps                                                    map[string]samples
	transfers                                                map[string]*diagTransfer
}

func num(m map[string]any, k string) float64 { v, _ := m[k].(float64); return v }

func entry[T any](m *map[string]*T, k string) *T {
	if *m == nil {
		*m = map[string]*T{}
	}
	if (*m)[k] == nil {
		(*m)[k] = new(T)
	}
	return (*m)[k]
}

func (d *diagSummary) add(r client.Object) {
	if d.last = s(r["t"]); d.first == "" {
		d.first = d.last
	}
	switch r["type"] {
	case "server":
		d.minutes++
		if nic := mapOf(r["nic"]); len(nic) > 0 {
			d.in, d.out = append(d.in, num(nic, "inMbit")), append(d.out, num(nic, "outMbit"))
			d.inPeak, d.outPeak = append(d.inPeak, num(nic, "inPeakMbit")), append(d.outPeak, num(nic, "outPeakMbit"))
		}
		link := mapOf(r["link"])
		d.busy += num(link, "busySec")
		d.full += num(link, "fullSec")
		for k, v := range mapOf(r["traffic"]) {
			t, m := entry(&d.traffic, k), mapOf(v)
			t.n, t.up, t.down, t.relayed = t.n+num(m, "n"), t.up+num(m, "up"), t.down+num(m, "down"), t.relayed+num(m, "relayed")
		}
	case "node":
		n := entry(&d.nodes, s(r["name"]))
		if p := mapOf(r["pingMs"]); len(p) > 0 {
			n.ping = append(n.ping, num(p, "p95"))
		}
		n.vcpu = append(n.vcpu, 100*num(r, "vcpuBooked")/max(num(r, "vcpuShared"), 1))
		n.mem = append(n.mem, 100*num(r, "memBookedMiB")/max(num(r, "memSharedMiB"), 1))
		if l := mapOf(r["load"]); len(l) > 0 {
			n.cpu = append(n.cpu, 100*num(l, "cpuBusy"))
		}
	case "sandbox":
		if _, ok := r["cpus_used"]; ok {
			d.cpuUsed, d.cpuBooked = d.cpuUsed+num(r, "cpus_used"), d.cpuBooked+num(r, "vcpu")
		}
		if _, ok := r["mem_MiB"]; ok {
			d.memUsed, d.memBook = d.memUsed+num(r, "mem_MiB"), d.memBook+num(r, "mem_booked_MiB")
		}
		if _, ok := r["programs_MiB"]; ok {
			d.progUsed, d.progBook = d.progUsed+num(r, "programs_MiB"), d.progBook+num(r, "mem_booked_MiB")
		}
	case "boot":
		if d.boots == nil {
			d.boots, d.steps = map[string]float64{}, map[string]samples{}
		}
		d.boots[s(r["result"])]++
		if r["result"] == "ok" {
			d.bootMs = append(d.bootMs, num(r, "ms"))
			for k := range mapOf(r["steps"]) {
				d.steps[k] = append(d.steps[k], num(mapOf(r["steps"]), k))
			}
		}
	case "transfer":
		t := entry(&d.transfers, s(r["kind"])+" "+s(r["direction"]))
		t.n++
		if r["failed"] == true {
			t.failed++
		}
		t.bytes += num(r, "bytes")
		t.peer += num(r, "fromPeer")
		if num(r, "ms") > 0 && num(r, "bytes") > 1<<20 {
			t.mbit = append(t.mbit, num(r, "bytes")*8/1000/num(r, "ms"))
		}
	}
}

func (d *diagSummary) print(w io.Writer) {
	if d.first == "" {
		fmt.Fprintln(w, "Nothing recorded yet. The server writes a record every minute.")
		return
	}
	fmt.Fprintf(w, "%s to %s, %.0f minutes recorded\n", d.first, d.last, d.minutes)
	if len(d.in) > 0 {
		fmt.Fprintf(w, "\nNetwork card of the server, all programs (Mbit/s)\n")
		row := func(name string, v, peak samples) []string {
			return []string{name, f1(v.mean()), f1(v.at(0.95)), f1(peak.at(1))}
		}
		table(w, "\tMEAN\tP95 MINUTE\tPEAK SECOND", [][]string{row("in", d.in, d.inPeak), row("out", d.out, d.outPeak)})
	}
	if d.minutes > 0 {
		fmt.Fprintf(w, "\nBulk transfers ran %.1f%% of the time; the link was full %.1f%%.\n", d.busy/d.minutes/0.6, d.full/d.minutes/0.6)
	}
	if len(d.traffic) > 0 {
		fmt.Fprintf(w, "\nTraffic of CrowdVM by purpose\n")
		var sum float64
		for _, t := range d.traffic {
			sum += t.up + t.down + t.relayed
		}
		names := slices.SortedFunc(maps.Keys(d.traffic), func(a, b string) int {
			x, y := d.traffic[a], d.traffic[b]
			return int(min(max(y.up+y.down+y.relayed-x.up-x.down-x.relayed, -1), 1))
		})
		var rows [][]string
		for _, k := range names {
			t := d.traffic[k]
			rows = append(rows, []string{k, fmt.Sprintf("%.0f", t.n), humanBytes(int64(t.up)), humanBytes(int64(t.down)), humanBytes(int64(t.relayed)), f1(100*(t.up+t.down+t.relayed)/max(sum, 1)) + "%"})
		}
		table(w, "PURPOSE\tCOUNT\tFROM NODES\tTO NODES\tCROSSED TWICE\tSHARE", rows)
	}
	if len(d.nodes) > 0 {
		fmt.Fprintf(w, "\nNodes (means; delay is the p95 of a minute)\n")
		var rows [][]string
		for _, k := range slices.Sorted(maps.Keys(d.nodes)) {
			n := d.nodes[k]
			rows = append(rows, []string{k, f1(n.vcpu.mean()) + "%", f1(n.mem.mean()) + "%", f1(n.cpu.mean()) + "%", f1(n.ping.at(0.5)) + " ms", f1(n.ping.at(0.95)) + " ms", f1(n.ping.at(1)) + " ms"})
		}
		table(w, "NODE\tCPU BOOKED\tMEMORY BOOKED\tCPU BUSY\tDELAY\tBAD MINUTES\tWORST", rows)
	}
	if d.cpuBooked > 0 {
		fmt.Fprintf(w, "\nSandboxes used %.0f%% of the CPU they booked", 100*d.cpuUsed/d.cpuBooked)
		if d.memBook > 0 {
			fmt.Fprintf(w, " and held %.0f%% of the memory", 100*d.memUsed/d.memBook)
		}
		if d.progBook > 0 {
			fmt.Fprintf(w, "; their programs used %.0f%% of it", 100*d.progUsed/d.progBook)
		}
		fmt.Fprintln(w, ".")
	}
	if len(d.boots) > 0 {
		fmt.Fprintf(w, "\nBoots: ")
		var l []string
		for _, k := range slices.Sorted(maps.Keys(d.boots)) {
			l = append(l, fmt.Sprintf("%.0f %s", d.boots[k], k))
		}
		fmt.Fprintln(w, strings.Join(l, ", "))
		rows := [][]string{{"all", secs(d.bootMs.at(0.5)), secs(d.bootMs.at(0.95)), secs(d.bootMs.at(1))}}
		for _, k := range []string{"wait", "source", "image", "snapshot", "prepare", "node", "guest"} {
			if v := d.steps[k]; len(v) > 0 {
				rows = append(rows, []string{k, secs(v.at(0.5)), secs(v.at(0.95)), secs(v.at(1))})
			}
		}
		if len(d.bootMs) > 0 {
			table(w, "STEP\tP50\tP95\tMAX", rows)
		}
	}
	if len(d.transfers) > 0 {
		fmt.Fprintf(w, "\nTransfers of nodes\n")
		var rows [][]string
		for _, k := range slices.Sorted(maps.Keys(d.transfers)) {
			t := d.transfers[k]
			rows = append(rows, []string{k, fmt.Sprintf("%.0f", t.n), fmt.Sprintf("%.0f", t.failed), humanBytes(int64(t.bytes)), humanBytes(int64(t.peer)), f1(t.mbit.at(0.5)) + " Mbit/s"})
		}
		table(w, "KIND\tCOUNT\tFAILED\tSIZE\tFROM A NODE NEARBY\tP50 SPEED", rows)
	}
}

func f1(v float64) string    { return fmt.Sprintf("%.1f", v) }
func secs(ms float64) string { return fmt.Sprintf("%.1f s", ms/1000) }
