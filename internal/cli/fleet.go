package cli

import (
	"strconv"
	"strings"

	"github.com/crowdvm/crowdvm/internal/client"
)

const fleetHelp = "prefix=NAME_PREFIX,label=KEY=VALUE,max=N,vcpus=N,ttl=DURATION (prefix or label required)"

// parseFleet reads --fleet: prefix=farm-,label=job=7,max=4,vcpus=16,ttl=8h.
func parseFleet(spec string) (*client.Fleet, error) {
	if spec == "" {
		return nil, nil
	}
	f := &client.Fleet{}
	for _, part := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		var err error
		switch {
		case !ok:
			return nil, usagef("--fleet wants KEY=VALUE pairs, got %q", part)
		case k == "prefix":
			f.NamePrefix = v
		case k == "label":
			lk, lv, ok := strings.Cut(v, "=")
			if !ok || lk == "" {
				return nil, usagef("--fleet label wants label=KEY=VALUE, got %q", part)
			}
			if f.Labels == nil {
				f.Labels = map[string]string{}
			}
			f.Labels[lk] = lv
		case k == "max":
			f.MaxActive, err = strconv.Atoi(v)
		case k == "vcpus":
			f.MaxVCPUs, err = strconv.Atoi(v)
		case k == "ttl":
			f.TTL = v
		default:
			return nil, usagef("--fleet: unknown key %q (use prefix, label, max, vcpus or ttl)", k)
		}
		if err != nil {
			return nil, usagef("--fleet %s wants a number, got %q", k, v)
		}
	}
	if f.NamePrefix == "" && len(f.Labels) == 0 {
		return nil, usagef("--fleet needs prefix=... or label=KEY=VALUE")
	}
	return f, nil
}

// fleetIgnored reports a create whose fleet the server dropped without an
// error, as servers before 0.1.4 do.
func fleetIgnored(req *client.CreateSandboxRequest, res *client.CreateSandboxResponse, created, del string) error {
	if req.Fleet == nil || res.Fleet != nil {
		return nil
	}
	return &client.Error{Code: "not_supported", Message: "this server is too old for --fleet: " + created +
		" created with an ordinary key, which cannot manage other sandboxes; delete " + del + ", update the server and run this again"}
}
