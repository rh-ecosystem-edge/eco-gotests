//go:build unit_test

package mustgather

import (
	"crypto/rand"
	"crypto/rsa"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/core/network/internal/netconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestSwitchSSHClientConfigRequiresHostKeyConfig(t *testing.T) {
	t.Parallel()

	_, err := switchSSHClientConfig("user", "pass", &netconfig.NetworkConfig{})
	assert.Error(t, err)
}

func TestSwitchSSHClientConfigPinnedKey(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	publicKey, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	require.NoError(t, err)

	pinned := string(ssh.MarshalAuthorizedKey(publicKey))
	cfg := &netconfig.NetworkConfig{SwitchSSHHostKey: pinned}

	sshCfg, err := switchSSHClientConfig("user", "pass", cfg)
	require.NoError(t, err)

	addr := &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 830}

	require.NoError(t, sshCfg.HostKeyCallback("switch", addr, publicKey))

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	otherPublic, err := ssh.NewPublicKey(&otherKey.PublicKey)
	require.NoError(t, err)
	assert.Error(t, sshCfg.HostKeyCallback("switch", addr, otherPublic))
}

func TestSwitchSSHClientConfigKnownHosts(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	publicKey, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	require.NoError(t, err)

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	line := string(ssh.MarshalAuthorizedKey(publicKey))
	require.NoError(t, os.WriteFile(knownHosts, []byte("switch.example "+line), 0o600))

	cfg := &netconfig.NetworkConfig{SwitchKnownHosts: knownHosts}
	sshCfg, err := switchSSHClientConfig("user", "pass", cfg)
	require.NoError(t, err)

	addr := &net.TCPAddr{IP: net.ParseIP("10.0.0.2"), Port: 830}
	assert.Error(t, sshCfg.HostKeyCallback("unknown.example", addr, publicKey))
}
