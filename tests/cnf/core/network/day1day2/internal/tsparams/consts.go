package tsparams

const (
	// LabelSuite represents Day1Day2 label that can be used for test cases selection.
	LabelSuite = "day1day2"
	// LabelBrexNmstate selects the br-ex configure-ovs to nmstate migration test.
	LabelBrexNmstate = "brex-nmstate"
)

// NmstateTemplateText is the NMState capture policy for the br-ex migration.
// Go fills in the uplink name. NMState evaluates the capture expressions on the worker.
const NmstateTemplateText = `capture:
  base-iface: interfaces.name=={{ printf "%q" . }}
  new-iface: capture.base-iface | interfaces.ipv4.forwarding:=null
  base-iface-routes: routes.running.next-hop-interface=={{ printf "%q" . }}
  bridge-routes: capture.base-iface-routes | routes.running.next-hop-interface:="br-ex"
desired:
  routes:
    config: "{{ "{{ capture.bridge-routes.routes.running }}" }}"
  interfaces:
  - name: br-ex
    type: ovs-interface
    state: up
    mac-address: "{{ "{{ capture.new-iface.interfaces.0.mac-address }}" }}"
    ipv4: "{{ "{{ capture.new-iface.interfaces.0.ipv4 }}" }}"
    ipv6: "{{ "{{ capture.new-iface.interfaces.0.ipv6 }}" }}"
    mtu: "{{ "{{ capture.new-iface.interfaces.0.mtu }}" }}"
  - name: br-ex
    type: ovs-bridge
    state: up
    bridge:
      options:
        mcast-snooping-enable: false
      port:
      - name: {{ printf "%q" . }}
      - name: br-ex
`
