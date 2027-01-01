# Alternatives

Which other products and projects can stitch tenant VRFs across EVPN/VXLAN fabrics with
SRv6 L3VPN (EVPN type-5 ↔ VPNv4/v6 with an SRv6 SID), and whether Cilium, OpenPERouter,
Telekom's network-operator or zebra-rs can. Why open-dci looks the way it does: [Design decisions](https://mwindower.github.io/open-dci/docs/introduction/design-decisions).

State as of October 2026 (OpenPERouter, network-operator, zebra-rs and grout: December
2026), taken from vendor documentation and, for OpenPERouter, network-operator and zebra-rs,
their source. None of it has been tested in the lab.

## Vendor gateways

The router platforms do this as a built-in gateway function ("handoff", "stitching",
"re-origination"). They are closed, licensed boxes, and they own the whole router config.

| Vendor | OS / platform | EVPN-VXLAN ↔ SRv6 L3VPN | Notes |
|---|---|---|---|
| Juniper | Junos, MX (24.2R2 and later) | yes | Stitches EVPN-VXLAN type-5 to an SRv6 micro-SID tunnel through a Layer 3 VRF, IPv4 and IPv6. "Seamless type-5 stitching" and Apstra's "Integrated DCI" are EVPN-VXLAN ↔ EVPN-VXLAN instead. |
| Cisco | NX-OS, Nexus 9000 | not confirmed | The documented handoff is VXLAN EVPN ↔ MPLS-SR L3VPN (N9300-FX2, N9500 with -R line cards). IOS XR not checked. |
| Nokia | SR Linux | no | The multi-instance IP-VRF stitches EVPN (VXLAN or MPLS) with IP-VPN over MPLS only, on 7250 IXR and 7730 SXR. SR OS not checked. |
| H3C / Huawei | border devices | yes | Convert routes between SRv6 and EVPN VXLAN networks and advertise them as type-5 into the VXLAN side. |

## Open-source building blocks

None of these is a turnkey gateway.

- **FRR and the Linux kernel, configured by hand.** This is what open-dci automates. FRR has
  SRv6 L3VPN since 8.2; the re-origination itself works out of the box
  ([Phase 0](phase0-findings.md)). What open-dci adds is everything around it: the VRF and
  VXLAN device chain, pinned SIDs, route-target hygiene, aggregates, the locator gate, the
  edge filter, health checks and the workarounds for FRR bugs (see
  [Operation](https://mwindower.github.io/open-dci/docs/operation/commands)).
- **SONiC.** Uses FRR, has SRv6 uSID (SAI and FRR) since release 202305 and EVPN-VXLAN. A
  candidate for the same gateway on a switch; whether an ASIC does VXLAN decapsulation and
  SRv6 encapsulation in one pass depends on the platform and is unverified. Why open-dci
  doesn't run on switches: [Design decisions](https://mwindower.github.io/open-dci/docs/introduction/design-decisions) ("Why not on the
  switches?").
- **VPP (fd.io).** A fast data plane with SRv6 and VXLAN; the control plane (e.g. linux-cp
  plus FRR) is up to you.
- **grout (DPDK).** A fast data plane that FRR can program instead of the kernel
  (`dplane_grout`). It has SRv6 encapsulation and local SIDs; whether it covers everything
  open-dci needs (EVPN L3VNIs and SRv6 L3VPN in one VRF) hasn't been checked. It would be a
  data plane besides stock FRR and the kernel, which is out of scope today.
- **GoBGP.** Speaks EVPN and SRv6 VPN (Prefix-SID attribute) but has no data plane; the
  kernel or VPP would have to be programmed separately.

## Cilium

Cilium can't do this stitching.

- **SRv6 L3VPN** arrived in Cilium 1.13 as a beta and was announced with Isovalent
  Enterprise 1.13; open-source Cilium only shows the SRv6 datapath maps
  (`cilium-dbg bpf srv6 vrf/policy/sid`). The Kubernetes node itself becomes the SRv6 PE.
- **EVPN** came with Isovalent Private Networks / Isovalent Networking for Virtualization
  (GA 2026, together with Cisco Nexus One): nodes peer with their top-of-rack switches over
  BGP unnumbered, advertise EVPN type-5 host routes (/32, /128), and each private network maps
  to a VRF of the fabric; Cilium does the VXLAN encapsulation in eBPF.

Both make the host an endpoint of one fabric (EVPN VTEP or SRv6 PE), not a gateway between
independent fabrics. That is the host-as-gateway approach open-dci dropped
([Phase 0b](phase0b-findings.md)), and metal-stack's firewalls aren't Kubernetes nodes
anyway. Cilium is complementary: a cluster running Cilium's SRv6 L3VPN could import the
VPN routes the open-dci gateways export, if route targets and SID format match.
OVN-Kubernetes has a similar proposal for EVPN on the nodes (OKEP-5088).

## OpenPERouter

[OpenPERouter](https://openperouter.github.io/) can't do this stitching either, although it
is built from the same parts: FRR, the Linux kernel, EVPN/VXLAN, and SRv6 L3VPN with End.DT46.

It makes a Kubernetes node a provider edge router: pods and services reach a VPN of the
fabric over a veth and a BGP session on the node. A VPN is *either* an `L3VNI` (EVPN) *or* an
`L3VPN` (SRv6). Both can exist on a node only in different VRFs; validation rejects them in
the same one. That is by design: "L3VNI and L3VPN inside the same VRF are strictly
incompatible with each other" ([SRv6 enhancement](https://github.com/openperouter/openperouter/blob/main/enhancements/srv6.md)).
Both in one VRF is exactly what a DCI gateway needs. The reason given in the
[implementation's review](https://github.com/openperouter/openperouter/pull/485) is the
implementation, not the protocols: both reuse "the same host networking elements".

| | OpenPERouter | open-dci |
|---|---|---|
| Runs on | Kubernetes nodes | dedicated gateways at the fabric's exit |
| Connects | a node's workloads to EVPN or SRv6 | EVPN fabrics to each other through SRv6 |
| The tenant's machines | need Kubernetes with OpenPERouter | need nothing |
| Configured by | Kubernetes resources, static files on the host | config file, gateway API |
| Locator and SIDs | one locator per node, SIDs assigned automatically | shared by the gateways of a partition, SIDs pinned (anycast) |

It would be an alternative if all tenants were Kubernetes clusters: every node would join
the SRv6 VPN itself, without a gateway. Then every node is part of the SRv6 domain, which
open-dci keeps away from tenants, and machines without Kubernetes stay outside. Its
`RawFRRConfig` accepts arbitrary FRR configuration, so the stitching could perhaps be forced,
but against its validation, and without open-dci's pinned SIDs, aggregates, locator gate and
edge filter.

The two can be complementary: a cluster with OpenPERouter's `L3VPN` could import the VPN
routes the open-dci gateways export, if route targets and SID format match (untested).

## network-operator (Das Schiff, Deutsche Telekom)

[das-schiff-network-operator](https://github.com/telekom/das-schiff-network-operator) can't do
this stitching: its source has no SRv6 and exports nothing to VPNv4/v6. It solves a different
problem, "EVPN to the host" for Kubernetes clusters on bare metal.

Every node becomes a VTEP of its fabric. A central operator turns Kubernetes resources (`VRF`,
`Network`, `Inbound`, `Outbound`, `Layer2Attachment`, `BGPPeering`, ...) into a configuration per
node and rolls it out node by node. Agents apply it to a routing container on the node (CRA),
which runs FRR on the Linux kernel or 6WIND's commercial vSR.

| | network-operator | open-dci |
|---|---|---|
| Runs on | Kubernetes nodes | dedicated gateways at the fabric's exit |
| Connects | a cluster's nodes, pods and services to the fabric's VRFs | EVPN fabrics to each other through SRv6 |
| Overlay | EVPN/VXLAN, L2 and L3 | EVPN/VXLAN on one side, SRv6 L3VPN on the other, L3 only |
| Between VRFs | leaks routes on the node (`import vrf`), filtered | doesn't connect different tenants |
| Configured by | Kubernetes resources | config file, gateway API |
| Data plane | Linux kernel or 6WIND vSR | Linux kernel |

It would only be an alternative if all partitions shared one EVPN domain, with the same VNIs
and route targets and VTEPs that reach each other. Keeping those domains independent is the
reason for open-dci.

The two can be complementary: network-operator brings a cluster's nodes into a tenant VRF of
their partition, and open-dci connects that VRF to the other partitions. The gateways would
see the nodes' type-5 routes like those of any other VTEP (untested).

## zebra-rs

> Newer builds have a `gateway-pe` mode that combines both in one VRF; this branch runs the
> gateways on it: [zebra-rs spike](zebra-rs-spike.md). The text below is about v26.12.4.

[zebra-rs](https://github.com/zebra-rs/zebra-rs) is a routing stack written in Rust (BGP, OSPF,
IS-IS, BFD), so it would replace FRR, not open-dci. As of v26.12.4 it has all the parts, EVPN
type-5 over VXLAN with an L3VNI and SRv6 L3VPN with End.DT46, but can't combine them in one VRF:

- A VRF has a single `encapsulation`: `mpls`, `srv6` or `vxlan`. With `srv6` its type-5 routes
  carry an SRv6 SID instead of the L3VNI, which a VXLAN fabric can't use; with `vxlan` it gets
  no End.DT46 SID.
- A VRF doesn't re-export imported routes unless `inter-as-hybrid` is set (Inter-AS Option AB).
  The tests found for that use MPLS.

Two linked VRFs per tenant might work around this; neither documentation nor tests for it were
found. There is also no setting to pin a VRF's SID, which the anycast gateway pairs need.

- **SRv6 L3VPN with FRR:** since v26.12.4 the SID is transposed as FRR does it, according to the
  release notes checked in both directions against FRR 10.3.1.
- **VPP as data plane:** End.DT46 L3VPN and EVPN with an L3VNI are each tested, not together in
  one VRF. It needs a VPP built with zebra-rs's plugin; according to its documentation it hasn't
  run on hardware NICs, and forwarding rates haven't been measured.
- **Licence:** AGPL-3.0 (open-dci: MIT).

It becomes interesting once one VRF can do VXLAN and SRv6 at the same time. What open-dci adds
around the routing stack (gateway API, ingress filter, aggregates, locator gate, health checks)
would still be needed.

## How open-dci differs

- Stock FRR and the Linux kernel on a server, no licence and no ASIC dependency.
- Adds to an operator-owned base config and touches only what it provisions.
- Redundancy by anycast gateway pairs; the core only forwards IPv6.
- Closes the SRv6 domain at its edge itself (ingress filter on the gateways).

## Sources

- Juniper: [Seamless Type-5 to Type-5 stitching](https://www.juniper.net/documentation/us/en/software/junos/evpn/topics/task/configure-seamless-type5-stitching.html),
  [Feature Explorer 8989](https://apps.juniper.net/feature-explorer/feature/8989),
  [Apstra Integrated DCI](https://www.juniper.net/documentation/us/en/software/apstra6.0/apstra-user-guide/topics/topic-map/integrated-dci.html)
- Cisco: [VXLAN EVPN to MPLS SR handoff](https://www.cisco.com/c/en/us/support/docs/multiprotocol-label-switching-mpls/mpls/215785-implement-vxlan-evpn-to-mpls-sr-handoff.pdf)
- Nokia: [SR Linux 26.7, inter-domain VPN services](https://documentation.nokia.com/srlinux/26-7/books/vpn-services/inter-domain-vpn-services.html)
- H3C: [Segment Routing Configuration Guide](https://www.h3c.com/en/d_202502/2358802_294551_0.htm)
- SONiC / FRR: [SRv6 uSID DC fabric with SONiC](https://www.segment-routing.net/blogs/srv6-usid-on-sonic/),
  [FRR on segment-routing.net](https://www.segment-routing.net/open-software/frr/)
- Cilium / Isovalent: [Isovalent Enterprise 1.13](https://isovalent.com/blog/post/isovalent-enterprise-1-13/),
  [Isovalent Private Networks and Cisco Nexus One](https://isovalent.com/blog/post/isovalent-private-networks-and-cisco-nexus-one-bgp-evpn-integration-for-the-enterprise-data-center/),
  [Cisco solution overview](https://www.cisco.com/c/en/us/products/collateral/networking/cloud-networking/nx-os/isovalent-net-v12n-int-n-one-fabric-so.html),
  [cilium-dbg bpf srv6](https://docs.cilium.io/en/latest/cmdref/cilium-dbg_bpf_srv6/)
- OpenPERouter: [SRv6 examples](https://openperouter.github.io/docs/examples/srv6examples/),
  [source](https://github.com/openperouter/openperouter) (commit `6c62f88`, 21 December 2026;
  the check is `FilterUniqueVRFsForL3VPNs` in `internal/conversion/validate_l3vpn.go`)
- network-operator: [source](https://github.com/telekom/das-schiff-network-operator) (commit
  `53886b9`, 28 December 2026; `docs/getting-started/concepts.md`,
  `config/agent-cra-frr/frr.conf.tpl`)
- zebra-rs: [release v26.12.4](https://github.com/zebra-rs/zebra-rs/releases/tag/v26.12.4),
  [zebra-rs on FD.io VPP](https://zebra.rs/vpp.html), source at that tag
  (`zebra-rs/yang/zebra-bgp-vrf.yang`, `vrf_export_attr` in `zebra-rs/src/bgp/vrf/inst.rs`)
- grout: [DPDK/grout](https://github.com/DPDK/grout)
- OVN-Kubernetes: [OKEP-5088 EVPN](https://ovn-kubernetes.io/okeps/okep-5088-evpn/)
