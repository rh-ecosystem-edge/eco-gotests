package mustgather

import (
	"bytes"
	"errors"
	"fmt"
	"net"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netconfig"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const errSwitchSSHHostKeyNotConfigured = "switch SSH host key not configured " +
	"(set ECO_CNF_CORE_NET_SWITCH_KNOWN_HOSTS or " +
	"ECO_CNF_CORE_NET_SWITCH_SSH_HOST_KEY)"

func switchSSHClientConfig(user, password string, cfg *netconfig.NetworkConfig) (*ssh.ClientConfig, error) {
	if cfg == nil {
		return nil, fmt.Errorf("network config is nil")
	}

	if cfg.SwitchKnownHosts != "" {
		hostKeyCallback, err := knownhosts.New(cfg.SwitchKnownHosts)
		if err != nil {
			return nil, fmt.Errorf("load switch known_hosts %q: %w", cfg.SwitchKnownHosts, err)
		}

		return &ssh.ClientConfig{
			User:            user,
			Auth:            []ssh.AuthMethod{ssh.Password(password)},
			HostKeyCallback: hostKeyCallback,
		}, nil
	}

	if cfg.SwitchSSHHostKey != "" {
		expected, _, _, _, err := ssh.ParseAuthorizedKey([]byte(cfg.SwitchSSHHostKey))
		if err != nil {
			return nil, fmt.Errorf("parse switch SSH host key: %w", err)
		}

		return &ssh.ClientConfig{
			User: user,
			Auth: []ssh.AuthMethod{ssh.Password(password)},
			HostKeyCallback: func(hostname string, _ net.Addr, key ssh.PublicKey) error {
				if bytes.Equal(key.Marshal(), expected.Marshal()) {
					return nil
				}

				return fmt.Errorf("switch host key mismatch for %s", hostname)
			},
		}, nil
	}

	return nil, errors.New(errSwitchSSHHostKeyNotConfigured)
}
