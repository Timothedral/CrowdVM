package main

// Mocks for the settings pages: environments in every state, git hosts, sign-ins, webhook deliveries,
// telemetry and CI. Shapes copied from internal/server. "bad" in a webhook or collector URL makes it fail.

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// envView adds what the server derives from an environment: effective and warning.
func envView(e M) M {
	m := M{}
	for k, v := range e {
		m[k] = v
	}
	is := func(k string) bool { return e[k] == true }
	on := !is("safeForThirdParties")
	m["effective"] = M{"passGithub": on && is("passGithub"), "passSecrets": on && is("passSecrets"), "passSandboxCredentials": on && is("passSandboxCredentials"),
		"passAgentsCredentials": (on && is("passAgentsCredentials")) || (!on && is("proxyAiCredentials")), "proxyAiCredentials": !on && is("proxyAiCredentials")}
	vars, repos := str(e, "envContents") != "", len(e["selectedRepositories"].([]M)) > 0
	switch {
	case !on && (vars || repos):
		m["warning"] = "This environment is safe for third parties: its variables, secret files and repositories reach no sandbox."
	case !is("passSecrets") && vars:
		m["warning"] = "The Secrets toggle is off: variables and secret files reach no sandbox."
	case !is("passGithub") && repos:
		m["warning"] = "The GitHub repositories toggle is off: repositories are not cloned and setup scripts do not run."
	}
	return m
}

func envRepos(v any) []M {
	out := []M{}
	list, _ := v.([]any)
	for _, x := range list {
		r, _ := x.(map[string]any)
		id := str(r, "repositoryId")
		name := strings.TrimSuffix(id[strings.LastIndex(id, "//")+1:], ".git")
		out = append(out, M{"databaseId": id, "id": id, "url": id, "fullName": strings.TrimPrefix(name, "/"), "baseBranch": cmp.Or(str(r, "baseBranch"), "main"), "setupScript": str(r, "setupScript"), "setupBlocking": r["setupBlocking"] == true})
	}
	return out
}

func credCatalog() []M {
	out := []M{}
	add := func(kind string, ids ...string) {
		for _, id := range ids {
			out = append(out, M{"id": id, "kind": kind, "getUrl": "https://example.com/" + id})
		}
	}
	add("api-key", "anthropic-api-key", "openai-api-key", "openrouter-api-key", "llmgateway-api-key", "deepseek-api-key", "moonshot-api-key", "mistral-api-key", "xai-api-key", "opencode-api-key")
	add("sign-in", "claude-subscription", "chatgpt-subscription", "kimi-subscription", "mistral-vibe-subscription", "grok-subscription")
	add("bedrock", "claude-bedrock", "codex-bedrock")
	return out
}

func settingsRoutes(mux *http.ServeMux) {
	A := func(pattern string, f func(http.ResponseWriter, *http.Request, *user)) {
		method, p, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/v1"+p, authed(f))
	}
	hours := func(n float64) any { return ts(ago(time.Duration(n * float64(time.Hour)))) }

	// Environments: one with everything, one that withholds its content, one of an organization.
	for _, r := range envs[0]["selectedRepositories"].([]M) {
		r["databaseId"], r["private"], r["setupBlocking"] = r["id"], r["setupScript"] != nil, r["setupScript"] != nil
		r["fullName"] = strings.TrimSuffix(strings.SplitN(str(r, "url"), "/", 4)[3], ".git")
	}
	envs[0]["registryLogins"] = []M{{"registry": "ghcr.io", "username": "acme-bot", "password": "x"}}
	envs[1]["passSecrets"] = false
	envs = append(envs, M{"id": "0b6f7d1e-0000-4000-8000-000000000004", "name": "acme-shared", "isDefault": true, "latestVersionNumber": 1, "passGithub": true, "passSecrets": true,
		"envContents": "", "secretFiles": []M{}, "selectedRepositories": []M{}, "owner": M{"id": "team_acme", "kind": "org"}, "access": M{"restricted": true, "members": []string{"acct_kai"}},
		"versions": []M{{"id": "v1o", "versionNumber": 1, "sandboxCount": 0, "createdAt": hours(50)}}})
	profiles[1]["access"] = M{"restricted": false, "members": []string{}}

	sources := []M{}
	if !emptyAcct {
		sources = append(sources, M{"id": "src_1", "name": "git.lan", "kind": "gitea", "baseUrl": "https://git.lan", "token": "gto_…4f2a", "createdAt": hours(400)})
	}
	A("GET /repos/sources", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "git_source.list", M{"sources": sources})
	})
	A("POST /repos/sources", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		t := str(b, "token")
		s := M{"id": fmt.Sprintf("src_%d", time.Now().UnixNano()), "name": cmp.Or(str(b, "name"), str(b, "kind")), "kind": b["kind"], "baseUrl": cmp.Or(str(b, "baseUrl"), "https://github.com"), "token": "…" + t[max(0, len(t)-4):], "createdAt": hours(0)}
		sources = append(sources, s)
		ok(w, 201, "git_source.created", M{"source": s})
	})
	A("DELETE /repos/sources/{sid}", func(w http.ResponseWriter, r *http.Request, u *user) {
		sources = without(sources, "id", r.PathValue("sid"))
		ok(w, 200, "git_source.deleted", nil)
	})

	// Sign-ins and saved accounts.
	A("PUT /credential-profiles/{pid}/sign-ins/{cred}", profMut(func(p M, r *http.Request) {
		c, b := r.PathValue("cred"), body(r)
		p["connected"] = append(removeStr(p["connected"].([]string), c), c)
		if p["accounts"] == nil {
			p["accounts"] = M{}
		}
		acc := p["accounts"].(M)
		list, _ := acc[c].([]M)
		if b["keepCurrent"] != true {
			list = nil
		}
		for _, a := range list {
			a["active"] = false
		}
		acc[c] = append(list, M{"id": fmt.Sprintf("acc%d", len(list)+1), "label": cmp.Or(str(b, "label"), "account"), "active": true})
	}))
	A("PUT /credential-profiles/{pid}/accounts/{cred}/{acc}/active", profMut(func(p M, r *http.Request) {
		for _, a := range p["accounts"].(M)[r.PathValue("cred")].([]M) {
			a["active"] = a["id"] == r.PathValue("acc")
		}
	}))
	A("DELETE /credential-profiles/{pid}/accounts/{cred}/{acc}", profMut(func(p M, r *http.Request) {
		acc := p["accounts"].(M)
		acc[r.PathValue("cred")] = without(acc[r.PathValue("cred")].([]M), "id", r.PathValue("acc"))
	}))
	profiles[0]["connected"] = append(profiles[0]["connected"].([]string), "claude-subscription")
	profiles[0]["accounts"].(M)["claude-subscription"] = []M{{"id": "s1", "label": "work account", "active": true}, {"id": "s2", "label": "private", "active": false}}

	// Webhook deliveries.
	if !emptyAcct {
		hooks = append(hooks, M{"id": "wh_bad", "name": nil, "url": "http://old-server.building-c.lan:9000/hooks/bad/notify-the-whole-team", "events": []string{"sandbox.error", "sandbox.degraded", "sandbox.recovered"}, "createdAt": hours(90), "updatedAt": hours(90)})
	}
	log := map[string][]M{}
	deliver := func(id, url, event string, at any) M {
		d := M{"id": time.Now().UnixNano(), "eventId": fmt.Sprintf("evt_%x", time.Now().UnixNano()), "event": event, "payload": M{"type": event, "sandbox": M{"id": "bx_w3x8n1tv", "name": "flaky-test-hunt", "state": "ready"}},
			"status": "delivered", "attempts": 1, "maxAttempts": 8, "httpStatus": 200, "error": nil, "nextRetryAt": nil, "lastAttemptAt": at, "createdAt": at}
		if strings.Contains(url, "bad") {
			d["status"], d["httpStatus"], d["error"], d["attempts"] = "failed", nil, "dial tcp: lookup old-server.building-c.lan: no such host", 8
		}
		log[id] = append([]M{d}, log[id]...)
		return d
	}
	for _, h := range hooks {
		for i := 5; i > 0; i-- {
			deliver(str(h, "id"), str(h, "url"), []string{"sandbox.ready", "sandbox.archived", "sandbox.error"}[i%3], hours(float64(i)))
		}
		if strings.Contains(str(h, "url"), "bad") {
			p := log[str(h, "id")][1]
			p["status"], p["attempts"], p["nextRetryAt"] = "pending", 3, ts(time.Now().Add(9*time.Minute))
		}
	}
	A("GET /webhooks/{hid}/deliveries", func(w http.ResponseWriter, r *http.Request, u *user) {
		list := orEmpty(log[r.PathValue("hid")])
		if r.URL.Query().Get("limit") == "1" && len(list) > 1 {
			list = list[:1]
		}
		ok(w, 200, "webhook.deliveries", M{"deliveries": list})
	})
	A("POST /webhooks/{hid}/test", func(w http.ResponseWriter, r *http.Request, u *user) {
		for _, h := range hooks {
			if h["id"] == r.PathValue("hid") {
				d := deliver(str(h, "id"), str(h, "url"), "webhook.test", hours(0))
				ok(w, 200, "webhook.test", M{"test": M{"ok": d["error"] == nil, "status": d["httpStatus"], "message": cmp.Or(str(d, "error"), "HTTP 200 OK"), "eventId": d["eventId"]}})
				return
			}
		}
		fail(w, 404, "not_found", "No such webhook.")
	})

	// Telemetry.
	var tel any
	if !emptyAcct {
		tel = M{"endpoint": "http://otel-collector.lan:4318", "headers": []string{"Authorization"}, "lastExportAt": ts(ago(20 * time.Second)), "lastError": nil, "createdAt": hours(200)}
	}
	A("GET /telemetry", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "telemetry.info", M{"telemetry": tel})
	})
	A("DELETE /telemetry", func(w http.ResponseWriter, r *http.Request, u *user) { tel = nil; ok(w, 200, "telemetry.deleted", nil) })
	A("PUT /telemetry", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		names := []string{}
		hs, _ := b["headers"].(map[string]any)
		for k := range hs {
			names = append(names, k)
		}
		t := M{"endpoint": b["endpoint"], "headers": names, "lastExportAt": hours(0), "lastError": nil, "createdAt": hours(0)}
		test := M{"ok": true, "status": 200, "message": "HTTP 200"}
		if strings.Contains(str(b, "endpoint"), "bad") {
			t["lastExportAt"], test = nil, M{"ok": false, "status": 401, "message": "missing or wrong authorization header"}
			t["lastError"] = M{"status": 401, "message": test["message"], "at": hours(0)}
		}
		tel = t
		ok(w, 200, "telemetry.updated", M{"telemetry": t, "test": test})
	})

	// CI: linked with jobs in every state; -empty starts unlinked and "Connect" links it.
	linked := !emptyAcct
	job := func(id int, state, name string, h float64) M {
		j := M{"id": fmt.Sprintf("ci_%d", id), "repo": "acme/web", "runId": id, "jobName": name, "workflowName": "CI", "headBranch": "main", "headSha": "4f2a91c07d", "htmlUrl": "https://github.com/acme/web/actions", "label": "crowdvm-large",
			"machineClass": "large", "state": state, "error": nil, "sandboxId": "bx_w3x8n1tv", "sandboxState": "deleted", "queuedAt": hours(h), "runStartedAt": hours(h), "finishedAt": hours(h - .1), "waitSeconds": 14, "runSeconds": 312, "costDollars": 0.174}
		return j
	}
	jobs := []M{job(9, "running", "e2e", .1), job(8, "queued", "deploy-preview", .02), job(7, "failure", "unit (node 22, ubuntu, long matrix entry name)", 2), job(6, "success", "lint", 2), job(5, "refused", "docs", 5), job(4, "success", "unit", 26), job(3, "cancelled", "e2e", 30), job(2, "failed", "release", 50)}
	jobs[0]["runSeconds"], jobs[0]["finishedAt"], jobs[0]["sandboxState"], jobs[0]["costDollars"] = nil, nil, "running", nil
	jobs[1]["runSeconds"], jobs[1]["sandboxId"], jobs[1]["sandboxState"], jobs[1]["runStartedAt"], jobs[1]["waitSeconds"], jobs[1]["costDollars"] = nil, nil, nil, nil, nil, nil
	jobs[2]["sandboxState"], jobs[2]["headBranch"] = "kept", "feature/checkout-retry-with-exponential-backoff"
	jobs[4]["error"], jobs[4]["repo"], jobs[4]["sandboxId"] = "acme/docs is public. Allow public repositories with `crowdvm ci public --allow`.", "acme/docs", nil
	jobs[7]["error"] = "No node had room for `crowdvm-xlarge` within 30 minutes."
	link := M{"id": "cil_1", "accountLogin": "acme", "accountType": "Organization", "teamId": nil, "allowPublicRepos": false, "publicRepoUsers": []string{}, "manageUrl": "https://github.com/acme", "repositories": []M{
		{"fullName": "acme/docs", "private": false, "htmlUrl": "https://github.com/acme/docs", "status": "public-blocked", "jobs7d": 1, "lastState": "refused", "lastAt": hours(5), "lastError": jobs[4]["error"]},
		{"fullName": "acme/infra", "private": true, "htmlUrl": "https://github.com/acme/infra", "status": "no-jobs", "jobs7d": 0, "lastState": nil, "lastAt": nil, "lastError": nil},
		{"fullName": "acme/web", "private": true, "htmlUrl": "https://github.com/acme/web", "status": "ok", "jobs7d": 7, "lastState": "running", "lastAt": hours(.1), "lastError": nil}}}
	A("GET /ci", func(w http.ResponseWriter, r *http.Request, u *user) {
		var perDay []M
		for i := 6; i >= 0; i-- {
			d := M{"day": time.Now().UTC().AddDate(0, 0, -i).Format("2006-01-02"), "success": 0, "failure": 0, "other": 0}
			if linked {
				d["success"], d["failure"], d["other"] = 3+i*2%5, i%2, i%3/2
			}
			perDay = append(perDay, d)
		}
		q, counts, list := r.URL.Query(), map[string]int{"all": 0, "active": 0, "failed": 0}, []M{}
		insts, problems := []M{}, []M{}
		stats := M{"costDollars": 0, "jobs": 0, "running": 0, "successRate": nil, "medianRunSeconds": nil, "medianWaitSeconds": nil, "perDay": perDay}
		if linked {
			for _, j := range jobs {
				if repo := q.Get("repo"); repo != "" && repo != j["repo"] {
					continue
				}
				kind := map[any]string{"running": "active", "queued": "active", "failure": "failed", "failed": "failed", "refused": "failed"}[j["state"]]
				counts["all"]++
				if kind != "" {
					counts[kind]++
				}
				if st := q.Get("state"); st == "all" || st == kind {
					list = append(list, j)
				}
			}
			insts = append(insts, link)
			for _, i := range []int{4, 7} {
				problems = append(problems, M{"jobId": jobs[i]["id"], "repo": jobs[i]["repo"], "message": jobs[i]["error"], "at": jobs[i]["queuedAt"], "count": i - 3})
			}
			stats = M{"costDollars": 1.92, "jobs": 8, "running": 1, "successRate": .5, "medianRunSeconds": 312, "medianWaitSeconds": 14, "perDay": perDay}
		}
		next := any("install")
		if linked {
			next = nil
		}
		ok(w, 200, "ci.overview", M{"counts": counts, "installations": insts, "jobs": list, "pendingLinks": []M{}, "stats": stats,
			"setup": M{"complete": linked, "next": next, "problems": problems, "steps": []M{
				{"id": "install", "title": "Connect GitHub with a token", "detail": "Run `crowdvm ci connect --token <GitHub token>`.", "done": linked},
				{"id": "repositories", "title": "Repositories visible to the token", "detail": "0 repositories.", "done": linked},
				{"id": "workflow", "title": "Use runs-on: crowdvm in a workflow", "detail": "runs-on: crowdvm (or crowdvm-small, -large, -xlarge).", "done": linked},
				{"id": "first-pass", "title": "A job passed", "detail": "The first green job on CrowdVM.", "done": linked}}}})
	})
	findJob := func(id string) M {
		for _, j := range jobs {
			if j["id"] == id {
				return j
			}
		}
		return nil
	}
	A("GET /ci/jobs/{jid}", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "ci.job", M{"job": findJob(r.PathValue("jid"))})
	})
	A("GET /ci/jobs/{jid}/logs", func(w http.ResponseWriter, r *http.Request, u *user) {
		log := ""
		if j := findJob(r.PathValue("jid")); j != nil && j["state"] != "queued" {
			log = strings.Repeat("ok   src/checkout/service.test.ts (12 tests) 84ms\n", 30) + "Listening for Jobs\nRunning job: " + str(j, "jobName") + "\n"
		}
		ok(w, 200, "ci.job_logs", M{"log": log})
	})
	A("POST /ci/connect", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		if str(b, "token") == "" && str(b, "linkId") == "" {
			fail(w, 400, "invalid_token", "Paste a GitHub token.")
			return
		}
		linked = true
		ok(w, 200, "ci.linked", M{"link": M{"id": "cil_1", "accountLogin": cmp.Or(str(b, "account"), "acme"), "confirmRequired": false}})
	})
	A("POST /ci/public", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		link["allowPublicRepos"] = b["allow"]
		link["publicRepoUsers"] = strings.FieldsFunc(str(b, "users"), func(c rune) bool { return c == ',' || c == ' ' || c == '\n' })
		ok(w, 200, "ci.public", nil)
	})
	A("DELETE /ci/links/{lid}", func(w http.ResponseWriter, r *http.Request, u *user) { linked = false; ok(w, 200, "ci.unlinked", nil) })
}
