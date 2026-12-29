package gateway

import (
	"strings"
	"testing"

	"github.com/mwindower/open-dci/internal/config"
)

func TestFilterRules(t *testing.T) {
	cfg, err := config.Load("../../lab/configs/gw-a1/open-dci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range FilterRules(cfg) {
		got = append(got, r.Name+": "+r.String())
	}
	want := []string{
		`tenant-to-transport: ip6 daddr fd00:dc1::/32 iifname "dcibr*" drop`,
		`locator-from-outside: ip6 daddr fd00:dc1:a::/48 ip6 saddr != fd00:dc1::/32 ip6 saddr != fe80::/10 iifname != "lo" drop`,
		`own-locator-spoofed: ip6 saddr fd00:dc1:a::/48 iifname != "lo" iifname != "dci1" iifname != "vrf104100" drop`,
		`loopback-from-outside: ip6 daddr fd00:dc1:ff::a1/128 ip6 saddr != fd00:dc1::/32 ip6 saddr != fe80::/10 iifname != "lo" drop`,
		`own-loopback-spoofed: ip6 saddr fd00:dc1:ff::a1/128 iifname != "lo" iifname != "dci1" iifname != "vrf104100" drop`,
		`vxlan-from-outside: ip saddr != 10.0.0.0/24 udp dport 4789 iifname != "lo" drop`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
}

// In default-VRF mode, the own packets never come back in on an interface:
// only lo is exempt.
func TestFilterRulesDefaultVRF(t *testing.T) {
	cfg, err := config.Load("../../lab/configs/gw-b1/open-dci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range FilterRules(cfg) {
		if r.Name == "own-loopback-spoofed" {
			if got, want := r.String(), `ip6 saddr fd00:dc1:ff::b1/128 iifname != "lo" drop`; got != want {
				t.Fatalf("got %s", got)
			}
			return
		}
	}
	t.Fatal("no own-loopback-spoofed rule")
}
