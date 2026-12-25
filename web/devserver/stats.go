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
	out, points, ahead := []M{}, []M{}, []M{}
	step := max(time.Duration(minutes)*time.Minute/240, time.Minute)
	from, until := now.Add(-time.Duration(minutes)*time.Minute), now.Add(min(time.Duration(minutes)*time.Minute/2, 12*time.Hour))
	at := func(i, threads int, t time.Time) (cpu float64) { // busy share of a node
		x := float64(t.Unix())/2400 + float64(i)*1.7
		return float64(threads) * min(max(0.38+0.25*math.Sin(x)+0.12*math.Sin(x*3.1)+0.05*math.Sin(x*17), 0.03), 0.97)
	}
	type sum struct{ cpu, vcpu, mem, booked, vms float64 }
	total := map[int64]*sum{}
	var end sum
	for i, n := range nodes {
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
		end = sum{0, end.vcpu + float64(booked), 0, end.booked + float64(mem), end.vms + float64(vms)}
		for t := from.Truncate(step); t.Before(now); t = t.Add(step) {
			p := total[t.UnixMilli()]
			if p == nil {
				p = &sum{}
				total[t.UnixMilli()] = p
			}
			share := math.Round(4*(0.5+0.5*math.Sin(float64(t.Unix())/5000+float64(i)))) / 4
			p.cpu, p.vcpu, p.mem, p.booked, p.vms = p.cpu+at(i, threads, t), p.vcpu+share*float64(booked), p.mem+used(t), p.booked+share*float64(mem), p.vms+math.Round(share*float64(vms))
		}
	}
	for t := from.Truncate(step); t.Before(now); t = t.Add(step) {
		if p := total[t.UnixMilli()]; p != nil {
			points = append(points, M{"at": ts(t), "cpu": p.cpu, "cpuSpare": 1.5, "vcpuBooked": p.vcpu, "memoryMiB": int(p.mem), "memoryBookedMiB": int(p.booked), "sandboxes": p.vms, "tasks": 2})
		}
	}
	for i := range int(end.vms) + 1 {
		left := 1 - float64(i)/max(end.vms, 1)
		ahead = append(ahead, M{"at": ts(now.Add(time.Duration(float64(until.Sub(now)) * math.Pow(float64(i)/(end.vms+1), 1.3)))),
			"vcpuBooked": int(end.vcpu * left), "memoryBookedMiB": int(end.booked * left), "sandboxes": int(end.vms) - i})
	}
	ok(w, 200, "stats", M{"at": ts(now), "from": ts(from), "until": ts(until), "stepSeconds": int(step.Seconds()), "nodes": out, "points": points, "ahead": ahead,
		"started": minutes / 25, "tasksStarted": minutes / 7, "waiting": 1})
}
