package labtest

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// The gateways run zebra-rs, every other node FRR.

// IsGateway reports whether node runs zebra-rs.
func IsGateway(node string) bool { return strings.HasPrefix(node, "gw-") }

// Vtyctl runs a zebra-rs show command on a gateway.
func (l Lab) Vtyctl(node, command string) (string, error) {
	return l.Exec(node, "vtyctl", "show", command)
}

// VtyctlJSON runs a zebra-rs show command and decodes its JSON output into v.
func (l Lab) VtyctlJSON(node, command string, v any) error {
	out, err := l.Exec(node, "vtyctl", "show", "-j", command)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("%s: decode %q: %w", node, command, err)
	}
	return nil
}

// ZebraConfig returns a gateway's running configuration as "set" lines.
func (l Lab) ZebraConfig(node string) (string, error) {
	return l.Vtyctl(node, "show running-config formal")
}

// ZebraApply commits "set" and "delete" lines on a gateway, all or none.
func (l Lab) ZebraApply(node string, lines ...string) error {
	cmd := exec.Command("docker", "exec", "-i", l.Prefix+"-"+node, "vtyctl", "apply", "-f", "/dev/stdin")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	// vtyctl exits 0 when zebra-rs rejects the commit
	if err != nil || strings.TrimSpace(string(out)) != "applied" {
		return fmt.Errorf("%s: vtyctl apply: %v: %s\n%s", node, err, out, strings.Join(lines, "\n"))
	}
	return nil
}

// ZebraRoute is an entry of zebra-rs's BGP tables, one per path.
type ZebraRoute struct {
	RD     string `json:"route_distinguisher"`
	Prefix string `json:"prefix"`
}

// ZebraRoutes returns a BGP table of a gateway, named as in FRR's "show bgp":
// "ipv4 vpn", "ipv4 vpn rd RD" or "vrf VRF ipv4 unicast". The VPN tables also
// hold the gateway's own routes that its policy keeps from the exits.
func (l Lab) ZebraRoutes(node, table string) ([]ZebraRoute, error) {
	f := strings.Fields(table)
	var cmd, rd string
	switch {
	case len(f) >= 2 && f[1] == "vpn":
		cmd = "show bgp vpn" + strings.TrimPrefix(f[0], "ip")
		if len(f) == 4 {
			rd = f[3]
		}
	case len(f) == 4 && f[0] == "vrf":
		cmd = "show bgp vrf " + f[1] + " " + f[2]
	default:
		return nil, fmt.Errorf("unknown BGP table %q", table)
	}
	var all, out []ZebraRoute
	if err := l.VtyctlJSON(node, cmd, &all); err != nil {
		return nil, err
	}
	for _, r := range all {
		if rd == "" || r.RD == rd {
			out = append(out, r)
		}
	}
	return out, nil
}

// zebraPeers returns the state of a gateway's BGP peers per address family.
func (l Lab) zebraPeers(node string) (map[string]map[string]string, error) {
	var sum struct {
		Families []struct {
			Name  string `json:"afi_safi"`
			Peers []struct {
				Neighbor string `json:"neighbor"`
				State    string `json:"session_state"`
			} `json:"peers"`
		} `json:"afi_safis"`
	}
	if err := l.VtyctlJSON(node, "show bgp summary", &sum); err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	for _, f := range sum.Families {
		out[f.Name] = map[string]string{}
		for _, p := range f.Peers {
			out[f.Name][p.Neighbor] = p.State
		}
	}
	return out, nil
}

// ZebraVPNPeers returns the state of a gateway's VPNv4 peers.
func (l Lab) ZebraVPNPeers(node string) (map[string]string, error) {
	p, err := l.zebraPeers(node)
	return p["VPNv4 Unicast"], err
}

func (l Lab) zebraEstablished(node string) error {
	afs, err := l.zebraPeers(node)
	if err != nil {
		return err
	}
	n := 0
	for af, peers := range afs {
		for peer, state := range peers {
			n++
			if state != "Established" {
				return fmt.Errorf("%s: %s peer %s is %s", node, af, peer, state)
			}
		}
	}
	if n == 0 {
		return fmt.Errorf("%s: no BGP peers", node)
	}
	return nil
}
