package guest

// Boot stages: how many seconds after the kernel started each step of a boot
// was done. preinit prints every stage to the serial console as it happens
// (a boot that hangs shows where), and the agent prints all of them on one
// line once its API is up; the node adds that line to its log.

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/crowdvm/crowdvm/internal/proto"
)

const (
	stagesFile    = "/run/crowdvm/boot-stages"
	lastBootStage = "api"
)

// bootStage records that stage name of this boot is done.
func bootStage(name string) string {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts)
	s := fmt.Sprintf("%s %.2fs", name, float64(ts.Nano())/1e9)
	if f, err := os.OpenFile(stagesFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(s + "\n")
		f.Close()
	}
	return s
}

// reportBootStages prints the boot's stages to the console, once per boot
// (not again when the agent restarts).
func reportBootStages() {
	if b, _ := os.ReadFile(stagesFile); strings.Contains(string(b), lastBootStage+" ") {
		return
	}
	bootStage(lastBootStage)
	b, _ := os.ReadFile(stagesFile)
	if f, err := os.OpenFile("/dev/console", os.O_WRONLY|unix.O_NOCTTY, 0); err == nil {
		_, _ = f.WriteString(proto.BootStagesPrefix + strings.Join(strings.Split(strings.TrimSpace(string(b)), "\n"), ", ") + "\n")
		f.Close()
	}
}
