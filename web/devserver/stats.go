package main

import (
	"math"
	"net/http"
	"strconv"
	"time"
)

// statsMock answers GET /stats: a working day of the online nodes.
func statsMock(w http.ResponseWriter, r *http.Request, _ *user) {
	minutes, _ := strconv.Atoi(r.URL.Query().Get("minutes"))
	if minutes == 0 {
		minutes = 60
	}
	pick, now := r.URL.Query().Get("node"), time.Now()
	out, points, machines, byNode := []M{}, []M{}, []M{}, M{}
	step := max(time.Duration(minutes)*time.Minute/240, time.Minute)
	from := now.Add(-time.Duration(minutes) * time.Minute)
	at := func(i, threads int, t time.Time) (cpu float64) { // busy share of a node
		x := float64(t.Unix())/2400 + float64(i)*1.7
		return float64(threads) * min(max(0.38+0.25*math.Sin(x)+0.12*math.Sin(x*3.1)+0.05*math.Sin(x*17), 0.03), 0.97)
	}
	type sum struct{ cpu, vcpu, mem, booked, vms float64 }
	total := map[int64]*sum{}
	for i, n := range nodes {
		machines = append(machines, M{"id": n["id"], "name": n["name"]})
		if n["online"] != true {
			continue
		}
		info, use := n["info"].(M), n["usage"].(M)
		capacity := info["capacity"].(M)
		threads, memory := capacity["vcpu"].(int), capacity["memoryMiB"].(int)
		if cpu, ok := info["benchmark"].(M)["cpu"].(M); ok {
			threads = cpu["threads"].(int)
		}
		booked, mem, vms := use["vcpu"].(int), use["memoryMiB"].(int), use["vms"].(int)
		used := func(t time.Time) float64 { return float64(memory) * (0.35 + 0.4*at(i+3, 1, t)) }
		out = append(out, M{"id": n["id"], "name": n["name"], "known": true, "threads": threads, "cpu": at(i, threads, now), "cpuSpare": float64(i%3) * 0.8,
			"vcpuBooked": booked, "vcpuLent": capacity["vcpu"], "memoryMiB": int(used(now)), "memoryTotalMiB": memory, "memoryBookedMiB": mem, "memoryLentMiB": memory, "sandboxes": vms, "tasks": i % 3})
		if pick != "" && pick != n["id"] {
			continue
		}
		var cpus, mems, boxes []float64
		for t := from.Truncate(step); t.Before(now); t = t.Add(step) {
			p := total[t.UnixMilli()]
			if p == nil {
				p = &sum{}
				total[t.UnixMilli()] = p
			}
			share := math.Round(4*(0.5+0.5*math.Sin(float64(t.Unix())/5000+float64(i)))) / 4
			p.cpu, p.vcpu, p.mem, p.booked, p.vms = p.cpu+at(i, threads, t), p.vcpu+share*float64(booked), p.mem+used(t), p.booked+share*float64(mem), p.vms+math.Round(share*float64(vms))
			cpus, mems, boxes = append(cpus, at(i, threads, t)), append(mems, used(t)), append(boxes, math.Round(share*float64(vms)))
		}
		byNode[n["id"].(string)] = M{"cpu": cpus, "memoryMiB": mems, "sandboxes": boxes}
	}
	for t := from.Truncate(step); t.Before(now); t = t.Add(step) {
		if p := total[t.UnixMilli()]; p != nil {
			points = append(points, M{"at": ts(t), "cpu": p.cpu, "cpuSpare": 1.5, "vcpuBooked": p.vcpu, "memoryMiB": int(p.mem), "memoryBookedMiB": int(p.booked), "sandboxes": p.vms, "tasks": 2})
		}
	}
	ok(w, 200, "stats", M{"at": ts(now), "from": ts(from), "stepSeconds": int(step.Seconds()), "nodes": out, "points": points, "machines": machines, "byNode": byNode,
		"started": minutes / 25, "tasksStarted": minutes / 7, "waiting": 1})
}
