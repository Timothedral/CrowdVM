package main

// Mocks for the account, organization and admin pages.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

func accountRoutes(mux *http.ServeMux) {
	A := func(pattern string, h func(http.ResponseWriter, *http.Request, *user)) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/v1"+path, authed(h))
	}

	// account
	primary := "password"
	connections := func(u *user) M {
		list := []M{}
		if u.Password != "" {
			list = append(list, M{"login": u.Login, "method": "password", "primary": primary == "password"})
		}
		if u.Email != "" {
			list = append(list, M{"address": u.Email, "method": "email", "primary": primary == "email"})
		}
		return M{"connections": list, "primary": primary, "notificationEmail": u.Email}
	}
	A("GET /account/connections", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "account.connections", connections(u))
	})
	A("PUT /account/connections/primary", func(w http.ResponseWriter, r *http.Request, u *user) {
		primary = str(body(r), "method")
		ok(w, 200, "account.connections", connections(u))
	})
	A("DELETE /account/connections/{method}", func(w http.ResponseWriter, r *http.Request, u *user) {
		if r.PathValue("method") == "email" {
			u.Email, primary = "", "password"
		} else {
			u.Password, primary = "", "email"
		}
		ok(w, 200, "account.connections", connections(u))
	})
	A("POST /account/close", func(w http.ResponseWriter, r *http.Request, u *user) {
		u.Closed = true
		ok(w, 200, "account.closed", M{"stoppedSandboxes": 2})
	})
	A("POST /account/reopen", func(w http.ResponseWriter, r *http.Request, u *user) {
		u.Closed = false
		ok(w, 200, "account.reopened", M{"purged": false})
	})
	A("POST /account/erase", func(w http.ResponseWriter, r *http.Request, u *user) { ok(w, 200, "account.erased", nil) })

	// organizations
	A("DELETE /orgs/{org}", func(w http.ResponseWriter, r *http.Request, u *user) {
		if r.PathValue("org") == "team_acme" && len(members) > 1 {
			fail(w, 409, "org_has_members", "Remove the other members first.")
			return
		}
		orgs = without(orgs, "id", r.PathValue("org"))
		ok(w, 200, "org.deleted", nil)
	})
	A("POST /orgs/{org}/transfer", func(w http.ResponseWriter, r *http.Request, u *user) {
		to := str(body(r), "user")
		for _, m := range members {
			if m["login"] == to {
				m["role"] = "owner"
			} else if m["id"] == u.ID {
				m["role"] = "member"
			}
		}
		for _, o := range orgs {
			if o["id"] == r.PathValue("org") {
				o["role"] = "member"
			}
		}
		ok(w, 200, "org.transferred", nil)
	})

	// admin
	credits := map[string]float64{"acct_demo": 184.6, "acct_sam": 42.5, "acct_old": -3.25}
	users["old"] = &user{ID: "acct_old", Login: "former-contractor-render-team-berlin-01", Display: "", Password: "x", Email: "former-contractor-render-team-berlin-01@example.com", Suspended: true, Created: ago(300 * 24 * time.Hour)}
	admins := map[string]bool{"acct_demo": true}
	find := func(id string) *user {
		for _, x := range users {
			if x.ID == id {
				return x
			}
		}
		return &user{}
	}
	A("GET /admin/users", func(w http.ResponseWriter, r *http.Request, u *user) {
		list := []M{}
		for _, x := range users {
			m := userJSON(x)
			m["isAdmin"], m["credits"], m["activeSandboxes"] = admins[x.ID], credits[x.ID], 0
			if x.Login == "demo" {
				m["activeSandboxes"] = len(sandboxes)
			}
			list = append(list, m)
		}
		slices.SortFunc(list, func(a, b M) int { return strings.Compare(a["createdAt"].(string), b["createdAt"].(string)) })
		ok(w, 200, "admin.users", M{"users": list})
	})
	A("POST /admin/users", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		l := str(b, "username")
		if l == "" || len(str(b, "password")) < 8 {
			fail(w, 400, "invalid_user", "A username and a password of at least 8 characters are required.")
			return
		}
		users[l] = &user{ID: "acct_" + l, Login: l, Display: l, Password: str(b, "password"), Email: str(b, "email"), Created: time.Now()}
		admins["acct_"+l] = b["admin"] == true
		credits["acct_"+l], _ = b["credits"].(float64)
		ok(w, 201, "admin.user_created", nil)
	})
	A("PATCH /admin/users/{id}", func(w http.ResponseWriter, r *http.Request, u *user) {
		b, x := body(r), find(r.PathValue("id"))
		if v, has := b["admin"].(bool); has {
			admins[x.ID] = v
		}
		if v, has := b["disabled"].(bool); has {
			x.Suspended = v
		}
		ok(w, 200, "admin.user_updated", nil)
	})
	A("POST /admin/users/{id}/credits", func(w http.ResponseWriter, r *http.Request, u *user) {
		n, _ := body(r)["amount"].(float64)
		credits[r.PathValue("id")] += n
		ok(w, 200, "admin.credits_granted", nil)
	})
	policies := map[string]M{}
	A("GET /admin/policies/{wallet}", func(w http.ResponseWriter, r *http.Request, u *user) {
		p := M{"allowedSizes": nil}
		for k, v := range policies[r.PathValue("wallet")] {
			p[k] = v
		}
		p["effective"] = M{"maxActive": 10, "startsPerMinute": 20, "startsPerHour": nil, "startsPerDay": nil}
		ok(w, 200, "admin.policy", M{"policy": p})
	})
	A("PUT /admin/policies/{wallet}", func(w http.ResponseWriter, r *http.Request, u *user) {
		policies[r.PathValue("wallet")] = body(r)
		ok(w, 200, "admin.policy", nil)
	})
	codes := []M{
		{"id": "ic_1", "prefix": "cvi_9sd21kfa", "note": "for the lab team", "uses": 5, "maxUses": 5, "createdAt": ts(ago(50 * time.Hour)), "expiresAt": ts(ago(-90 * time.Hour)), "revokedAt": nil},
		{"id": "ic_2", "prefix": "cvi_k20dmx71", "note": "", "uses": 0, "maxUses": 1, "createdAt": ts(ago(5 * time.Hour)), "expiresAt": ts(ago(-140 * time.Hour)), "revokedAt": nil},
	}
	if emptyAcct {
		codes = nil
	}
	A("GET /admin/invite-codes", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "admin.invite_codes", M{"inviteCodes": codes})
	})
	A("POST /admin/invite-codes", func(w http.ResponseWriter, r *http.Request, u *user) {
		b := body(r)
		ttl, _ := b["ttlSeconds"].(float64)
		codes = append(codes, M{"id": fmt.Sprintf("ic_%d", len(codes)+1), "prefix": "cvi_new81kxz", "note": b["note"], "uses": 0, "maxUses": b["maxUses"], "createdAt": ts(time.Now()),
			"expiresAt": ts(time.Now().Add(time.Duration(ttl) * time.Second)), "revokedAt": nil})
		ok(w, 201, "admin.invite_code_created", M{"code": "cvi_new81kxz0a9s8d7f6g5h4j3k", "signupUrl": "http://" + r.Host + "/signup?invite=cvi_new81kxz0a9s8d7f6g5h4j3k"})
	})
	A("DELETE /admin/invite-codes/{id}", func(w http.ResponseWriter, r *http.Request, u *user) {
		for _, c := range codes {
			if c["id"] == r.PathValue("id") {
				c["revokedAt"] = ts(time.Now())
			}
		}
		ok(w, 200, "admin.invite_code_revoked", nil)
	})
	retention := M{"mode": "enforce", "olderHours": 24, "stoppedDays": 14, "lastRunAt": ts(ago(3 * time.Hour)), "lastReport": M{"mode": "enforce", "expiredSandboxes": 1, "olderSnapshots": 12}}
	A("GET /admin/retention", func(w http.ResponseWriter, r *http.Request, u *user) {
		ok(w, 200, "retention.config", M{"retention": retention})
	})
	A("PUT /admin/retention", func(w http.ResponseWriter, r *http.Request, u *user) {
		for k, v := range body(r) {
			retention[k] = v
		}
		ok(w, 200, "retention.config", M{"retention": retention})
	})
}
