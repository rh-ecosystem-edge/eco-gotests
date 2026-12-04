// Package brexnmstateenv builds the MachineConfig payload that moves br-ex to nmstate.
// The nmstate file is named after the node's short hostname. configure-ovs
// skips a node only after that file is applied and /etc/nmstate/openshift/applied exists.
package brexnmstateenv

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/klog/v2"
)

const (
	// Bridge is the OVN external bridge.
	Bridge = "br-ex"
	// NmstateInterface is the NetworkManager connection nmstate creates for the bridge.
	NmstateInterface = Bridge + "-if"
	// NMStateDir holds per-node nmstate files read at boot.
	NMStateDir = "/etc/nmstate/openshift"
	// ForceRebootPath is outside the rebootless /etc/nmstate tree so MCO reboots the pool.
	ForceRebootPath = "/etc/force-reboot"
	// RoleLabel is the MachineConfigPool selector key.
	RoleLabel = "machineconfiguration.openshift.io/role"

	autoRouteMetric = 48
	ipv6RouteMetric = 1024
	routeTable      = 254
	fileMode        = 420 // 0644
	mcNamePrefix    = "99-brex-nmstate-"
	restoreUnitName = "brex-nmstate-restore.service"
	restoreUnitPath = "/etc/systemd/system/" + restoreUnitName
	nmConnDir       = "/etc/NetworkManager/system-connections"
)

// Address is one address configured on br-ex.
type Address struct {
	IP     string `yaml:"ip"`
	Prefix int    `yaml:"prefix-length"`
}

// Config is the live br-ex state written into the nmstate file.
type Config struct {
	MAC         string
	MTU         int
	Uplink      string
	IPv4        []Address
	IPv6        []Address
	IPv4Gateway string
	IPv6Gateway string
}

// FilePath is the nmstate file configure-ovs matches with hostname -s.
func FilePath(shortHost string) string {
	return NMStateDir + "/" + shortHost + ".yml"
}

// MachineConfigName returns the MachineConfig name for a node short hostname.
func MachineConfigName(shortHost string) (string, error) {
	klog.V(90).Infof("Building MachineConfig name for host %s", shortHost)

	if err := safeNodeToken(shortHost); err != nil {
		return "", err
	}

	return mcNamePrefix + strings.ToLower(shortHost), nil
}

// NonPatchPorts returns br-ex ports that are not OVN patch ports.
// A port name must be safe to interpolate into a host command.
func NonPatchPorts(listPorts string) ([]string, error) {
	klog.V(90).Infof("Selecting non-patch %s ports", Bridge)

	var ports []string

	for _, line := range strings.Split(listPorts, "\n") {
		port := strings.TrimSpace(line)
		if port == "" || port == Bridge || strings.HasPrefix(port, "patch") {
			continue
		}

		if err := safeNodeToken(port); err != nil {
			return nil, err
		}

		ports = append(ports, port)
	}

	return ports, nil
}

// YAML renders the nmstate document applied on the migrated node.
func YAML(cfg Config) ([]byte, error) {
	klog.V(90).Infof("Rendering nmstate config for uplink %s", cfg.Uplink)

	if cfg.Uplink == "" || cfg.MTU == 0 || len(cfg.IPv4) == 0 || cfg.IPv4Gateway == "" {
		return nil, fmt.Errorf("br-ex config is missing the uplink, mtu, ipv4 address, or ipv4 gateway")
	}

	metric := autoRouteMetric
	brex := iface{
		Name: Bridge, Type: "ovs-interface", State: "up", MAC: cfg.MAC, MTU: cfg.MTU,
		IPv4: enabledIP(cfg.IPv4, &metric, false),
		IPv6: disabledIP(),
	}

	if len(cfg.IPv6) > 0 {
		brex.IPv6 = enabledIP(cfg.IPv6, &metric, true)
	}

	doc := nmDoc{
		Routes: routes{Config: routeConfig(cfg)},
		Interfaces: []iface{
			{
				Name: cfg.Uplink, Type: "ethernet", State: "up", MTU: cfg.MTU,
				IPv4: disabledIP(), IPv6: disabledIP(),
			},
			brex,
			{
				Name: Bridge, Type: "ovs-bridge", State: "up",
				Bridge: &bridge{
					Options: bridgeOptions{McastSnoopingEnable: false},
					Port:    []port{{Name: cfg.Uplink}, {Name: Bridge}},
				},
			},
		},
	}

	return yaml.Marshal(doc)
}

// Ignition is the MachineConfig spec.config for the nmstate file plus a reboot trigger.
func Ignition(nmstatePath, body string) []byte {
	klog.V(90).Infof("Rendering ignition config for %s", nmstatePath)

	encoded := "data:text/plain;charset=utf-8;base64," + base64.StdEncoding.EncodeToString([]byte(body))
	empty := "data:text/plain;charset=utf-8;base64,"

	return []byte(fmt.Sprintf(
		`{"ignition":{"version":"3.5.0"},"storage":{"files":[`+
			`{"path":%q,"mode":%d,"overwrite":true,"contents":{"source":%q}},`+
			`{"path":%q,"mode":%d,"overwrite":true,"contents":{"source":%q}}]}}`,
		nmstatePath, fileMode, encoded, ForceRebootPath, fileMode, empty))
}

type nmDoc struct {
	Routes     routes  `yaml:"routes"`
	Interfaces []iface `yaml:"interfaces"`
}

type routes struct {
	Config []route `yaml:"config"`
}

type route struct {
	Destination      string `yaml:"destination"`
	NextHopInterface string `yaml:"next-hop-interface"`
	NextHopAddress   string `yaml:"next-hop-address"`
	Metric           int    `yaml:"metric,omitempty"`
	TableID          int    `yaml:"table-id"`
}

type iface struct {
	Name   string  `yaml:"name"`
	Type   string  `yaml:"type"`
	State  string  `yaml:"state"`
	MAC    string  `yaml:"mac-address,omitempty"`
	MTU    int     `yaml:"mtu,omitempty"`
	IPv4   *ipFam  `yaml:"ipv4,omitempty"`
	IPv6   *ipFam  `yaml:"ipv6,omitempty"`
	Bridge *bridge `yaml:"bridge,omitempty"`
}

type ipFam struct {
	Enabled         bool      `yaml:"enabled"`
	DHCP            *bool     `yaml:"dhcp,omitempty"`
	Autoconf        *bool     `yaml:"autoconf,omitempty"`
	Address         []Address `yaml:"address,omitempty"`
	AutoRouteMetric *int      `yaml:"auto-route-metric,omitempty"`
}

type bridge struct {
	Options bridgeOptions `yaml:"options"`
	Port    []port        `yaml:"port"`
}

type bridgeOptions struct {
	McastSnoopingEnable bool `yaml:"mcast-snooping-enable"`
}

type port struct {
	Name string `yaml:"name"`
}

// ParseAddresses reads `ip -j addr` output and keeps addresses that belong in the nmstate file.
func ParseAddresses(raw string) (ipv4, ipv6 []Address, err error) {
	klog.V(90).Infof("Parsing %s addresses", Bridge)

	var links []struct {
		AddrInfo []struct {
			Family    string `json:"family"`
			Local     string `json:"local"`
			Prefixlen int    `json:"prefixlen"`
		} `json:"addr_info"`
	}

	if err = json.Unmarshal([]byte(raw), &links); err != nil {
		return nil, nil, fmt.Errorf("parse ip addr: %w", err)
	}

	for _, link := range links {
		for _, info := range link.AddrInfo {
			if !keepIP(info.Local) {
				continue
			}

			address := Address{IP: info.Local, Prefix: info.Prefixlen}
			if info.Family == "inet" {
				ipv4 = append(ipv4, address)

				continue
			}

			if info.Family == "inet6" {
				ipv6 = append(ipv6, address)
			}
		}
	}

	return ipv4, ipv6, nil
}

// ParseGateway reads `ip -j route` output and returns the default gateway via br-ex.
func ParseGateway(raw string) (string, error) {
	klog.V(90).Infof("Parsing default gateway via %s", Bridge)

	var routes []struct {
		Dst     string `json:"dst"`
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
	}

	if err := json.Unmarshal([]byte(raw), &routes); err != nil {
		return "", fmt.Errorf("parse ip route: %w", err)
	}

	for _, route := range routes {
		if route.Dst == "default" && route.Dev == Bridge && route.Gateway != "" {
			return route.Gateway, nil
		}
	}

	return "", fmt.Errorf("no default route via %s", Bridge)
}

// RestoreCommand returns a host command that arms a oneshot for the next boot.
// The oneshot runs before NetworkManager, writes the original uplink keyfile back, then
// removes the nmstate br-ex files the MachineConfig does not own so configure-ovs recreates br-ex.
func RestoreCommand(shortHost, uplink, keyfile string) (string, error) {
	klog.V(90).Infof("Building configure-ovs restore command for host %s uplink %s", shortHost, uplink)

	if err := safeNodeToken(shortHost); err != nil {
		return "", err
	}

	if err := safeNodeToken(uplink); err != nil {
		return "", err
	}

	if strings.TrimSpace(keyfile) == "" {
		return "", fmt.Errorf("uplink keyfile is empty")
	}

	// %% survives systemd specifier substitution and reaches the shell as %s.
	// The keyfile is replaced before nmstate files are removed. A failed write leaves those files
	// in place, and parentheses keep "|| true" on restorecon so it cannot hide that failure.
	keyPath := nmConnDir + "/" + uplink + ".nmconnection"
	keyNew := keyPath + ".new"
	script := "printf %%s " + base64.StdEncoding.EncodeToString([]byte(keyfile)) +
		" | base64 -d > " + keyNew + " && " +
		"chmod 600 " + keyNew + " && " +
		"mv -f " + keyNew + " " + keyPath + " && " +
		"(restorecon " + keyPath + " || true) && " +
		"rm -f " + NMStateDir + "/applied " + NMStateDir + "/formatted " + FilePath(shortHost) +
		" /etc/nmstate/" + shortHost + ".yml /etc/nmstate/" + shortHost + ".applied " +
		nmConnDir + "/br-ex-if.nmconnection " + nmConnDir + "/br-ex-br.nmconnection " +
		nmConnDir + "/br-ex-port.nmconnection " + nmConnDir + "/" + uplink + "-port.nmconnection && " +
		"rm -f " + restoreUnitPath + " /etc/systemd/system/NetworkManager.service.wants/" + restoreUnitName + " && " +
		"(systemctl daemon-reload || true)"

	unit := "[Unit]\nDescription=Restore configure-ovs br-ex after nmstate migration\n" +
		"DefaultDependencies=no\nAfter=systemd-remount-fs.service local-fs.target\n" +
		"Before=NetworkManager.service nmstate-configuration.service\n" +
		"[Service]\nType=oneshot\nExecStart=/bin/sh -c '" + script + "'\n" +
		"[Install]\nWantedBy=NetworkManager.service\n"

	encoded := base64.StdEncoding.EncodeToString([]byte(unit))

	return "printf %s " + encoded + " | base64 -d > " + restoreUnitPath +
		" && chmod 644 " + restoreUnitPath +
		" && (restorecon " + restoreUnitPath + " || true)" +
		" && systemctl daemon-reload && systemctl enable " + restoreUnitName, nil
}

func safeNodeToken(value string) error {
	if value == "" {
		return fmt.Errorf("refusing empty node token")
	}

	for _, char := range value {
		if !isTokenChar(char) {
			return fmt.Errorf("refusing unsafe node token %q", value)
		}
	}

	return nil
}

func isTokenChar(char rune) bool {
	switch {
	case char >= 'a' && char <= 'z':
	case char >= 'A' && char <= 'Z':
	case char >= '0' && char <= '9':
	case char == '-' || char == '_' || char == '.':
	default:
		return false
	}

	return true
}

// keepIP reports whether the address belongs in the nmstate file.
// Link-local addresses and the OVN reserved fd69::/16 prefix are added by ovnkube after migration.
func keepIP(address string) bool {
	parsed := net.ParseIP(address)
	if parsed == nil {
		return false
	}

	if parsed.IsLinkLocalUnicast() {
		return false
	}

	if parsed.To4() == nil && strings.HasPrefix(strings.ToLower(address), "fd69:") {
		return false
	}

	return true
}

func routeConfig(cfg Config) []route {
	ipv4Route := route{
		Destination: "0.0.0.0/0", NextHopInterface: Bridge,
		NextHopAddress: cfg.IPv4Gateway, TableID: routeTable,
	}

	// No global IPv6 address leaves IPv6 disabled on br-ex. nmstate rejects a route on that interface.
	if cfg.IPv6Gateway == "" || len(cfg.IPv6) == 0 {
		return []route{ipv4Route}
	}

	return []route{ipv4Route, {
		Destination: "::/0", NextHopInterface: Bridge,
		NextHopAddress: cfg.IPv6Gateway, Metric: ipv6RouteMetric, TableID: routeTable,
	}}
}

func disabledIP() *ipFam {
	return &ipFam{Enabled: false}
}

func enabledIP(addresses []Address, metric *int, ipv6 bool) *ipFam {
	off := false
	fam := &ipFam{Enabled: true, DHCP: &off, Address: addresses, AutoRouteMetric: metric}

	if ipv6 {
		fam.Autoconf = &off
	}

	return fam
}
