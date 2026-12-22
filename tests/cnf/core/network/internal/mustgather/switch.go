package mustgather

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Juniper/go-netconf/netconf"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netinittools"
	"golang.org/x/crypto/ssh"
	"k8s.io/klog/v2"
)

const (
	switchDialTimeout     = 15 * time.Second
	switchCommandTimeout  = 30 * time.Second
	errSwitchCommandTimed = "switch command timed out"
)

// switchShowCommands are operational show commands. JustAfterEach runs before AfterEach
// restores the switch, so this is the failed configuration.
var switchShowCommands = []string{
	"show interfaces terse",
	"show lacp interfaces",
	"show vlans",
	"show bgp summary",
	"show configuration interfaces | display set",
}

func collectSwitch(report types.SpecReport, dumpDir string) {
	if !types.SpecStateFailureStates.Is(report.State) || dumpDir == "" || NetConfig == nil {
		return
	}

	host, err := NetConfig.GetSwitchIP()
	if err != nil {
		return
	}

	user, err := NetConfig.GetSwitchUser()
	if err != nil {
		return
	}

	password, err := NetConfig.GetSwitchPass()
	if err != nil {
		return
	}

	// Same auth as the other CNF network Junos helpers: IP/user/pass only.
	session, err := dialSwitchNetconfSession(
		net.JoinHostPort(host, "830"),
		netconf.SSHConfigPassword(user, password),
		switchDialTimeout,
	)
	if err != nil {
		klog.V(logLevel).Infof("Switch session failed, skipping switch logs: %v", err)

		return
	}

	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			klog.V(logLevel).Infof("Failed to close switch session: %v", closeErr)
		}
	}()

	dir := filepath.Join(dumpDir, strings.ReplaceAll(report.FullText(), " ", "_"), "switch")
	if err = os.MkdirAll(dir, 0o755); err != nil {
		klog.V(logLevel).Infof("Failed to create switch log dir: %v", err)

		return
	}

	for _, command := range switchShowCommands {
		output, cmdErr := runSwitchCommand(session, command)
		if cmdErr == nil {
			path := filepath.Join(dir, switchLogName(command))
			if writeErr := os.WriteFile(path, []byte(output), 0o644); writeErr != nil {
				klog.V(logLevel).Infof("Failed to write %s: %v", path, writeErr)
			}

			continue
		}

		klog.V(logLevel).Infof("Switch command %q failed: %v", command, cmdErr)

		path := filepath.Join(dir, switchLogName(command))
		if writeErr := os.WriteFile(path, []byte(cmdErr.Error()), 0o644); writeErr != nil {
			klog.V(logLevel).Infof("Failed to write %s: %v", path, writeErr)
		}

		if errors.Is(cmdErr, errSwitchCommandTimeout) {
			break
		}
	}
}

var errSwitchCommandTimeout = errors.New(errSwitchCommandTimed)

func runSwitchCommand(session *netconf.Session, command string) (string, error) {
	type execResult struct {
		reply *netconf.RPCReply
		err   error
	}

	results := make(chan execResult, 1)

	go func() {
		reply, err := session.Exec(netconf.RawMethod(fmt.Sprintf("<command format=\"text\">%s</command>", command)))
		results <- execResult{reply: reply, err: err}
	}()

	select {
	case res := <-results:
		if res.err != nil {
			return "", res.err
		}

		if len(res.reply.Errors) > 0 {
			return "", errors.New(res.reply.Errors[0].Message)
		}

		return res.reply.Data, nil
	case <-time.After(switchCommandTimeout):
		if closeErr := session.Close(); closeErr != nil {
			klog.V(logLevel).Infof("Failed to close switch session after command timeout: %v", closeErr)
		}

		return "", fmt.Errorf("%w after %s: %q", errSwitchCommandTimeout, switchCommandTimeout, command)
	}
}

func switchLogName(command string) string {
	name := strings.ToLower(command)
	name = strings.ReplaceAll(name, " | ", "_")
	name = strings.ReplaceAll(name, " ", "_")

	return name + ".log"
}

// dialSwitchNetconfSession dials NETCONF under one absolute deadline, then clears it for later RPCs.
func dialSwitchNetconfSession(
	target string, config *ssh.ClientConfig, timeout time.Duration,
) (*netconf.Session, error) {
	deadline := time.Now().Add(timeout)

	conn, err := (&net.Dialer{Deadline: deadline}).Dial("tcp", target)
	if err != nil {
		return nil, fmt.Errorf("switch tcp dial: %w", err)
	}

	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("switch dial deadline: %w", err)
	}

	session, err := netconf.NewSSHSession(conn, config)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("switch netconf session: %w", err)
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = session.Close()

		return nil, fmt.Errorf("switch clear dial deadline: %w", err)
	}

	return session, nil
}
