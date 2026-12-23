// Package service installs crowdvm-node as a background service: a systemd
// user unit on Linux; on Windows an SCM service (automatic start, no
// logged-in user needed; elevation required) or, with LogonTask, a logon
// scheduled task of the current user.
package service

import (
	"errors"
	"strconv"
	"strings"
)

// ErrRestart ends a daemon whose owner asked for a restart on the local
// page; the service manager starts it again (RestartsOnExit, RunService).
var ErrRestart = errors.New("restarting (asked on the local page, or after an update)")

// Options for Install.
type Options struct {
	Exe     string   // absolute path of crowdvm-node
	Args    []string // e.g. ["run", "--data-dir", "..."]
	NoStart bool     // only write/register, don't enable+start
	DryRun  bool     // print what would be done
	// LogonTask (Windows): a logon scheduled task instead of a service.
	LogonTask bool
	// FDStore (Linux): keep the VMs' QMP and NIC sockets in the unit's fd
	// store. Install sets it when systemd keeps the store across a stop
	// (FileDescriptorStorePreserve, systemd 254+).
	FDStore bool
}

// Name of the unit / scheduled task.
const Name = "crowdvm-node"

// ErrNoTask: no logon task runs the node here.
var ErrNoTask = errors.New("no logon task")

// listenerPID finds the process that listens on a TCP port in the output of
// Windows' `netstat -ano`. Its words are translated, so a listener is known by
// its remote port 0.
func listenerPID(netstat, port string) (pid int, err error) {
	for _, l := range strings.Split(netstat, "\n") {
		f := strings.Fields(l)
		if len(f) != 5 || f[0] != "TCP" || !strings.HasSuffix(f[1], ":"+port) || !strings.HasSuffix(f[2], ":0") {
			continue
		}
		p, err := strconv.Atoi(f[4])
		if err != nil || p <= 4 || pid != 0 && p != pid {
			return 0, errors.New("cannot tell which process listens on port " + port)
		}
		pid = p
	}
	if pid == 0 {
		return 0, errors.New("no process listens on port " + port)
	}
	return pid, nil
}
