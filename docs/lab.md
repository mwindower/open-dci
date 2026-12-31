# The lab

A 25-node [containerlab](https://containerlab.dev) lab with three metal-stack-like
partitions, each with two exits, an IPv6 core, two tenants and a redundant gateway pair per
partition whose gateways are attached to both exits. It is the integration test for
open-dci and runs in CI.

```
  partition A (DCI network)    partition B (underlay)     partition C (underlay)
  m-a, m-a2 ── leaf-a          m-b, m-b2 ── leaf-b        m-c, m-c2 ── leaf-c
                │                            │                          │
             spine-a                      spine-b                    spine-c
             ╱     ╲                      ╱     ╲                    ╱     ╲
       exit-a1   exit-a2            exit-b1   exit-b2          exit-c1   exit-c2
           │ ╲   ╱ │                    │ ╲   ╱ │                  │ ╲   ╱ │
       gw-a1   gw-a2                gw-b1   gw-b2              gw-c1   gw-c2
                      all six exits ── core (IPv6 only)
```

Every gateway has one uplink to each exit of its partition (`uplink0` → exit-x1,
`uplink1` → exit-x2).

Both tenants (m-a/m-b/m-c with VNIs 3981/4011/5011, m-a2/m-b2/m-c2 with VNIs
3982/4012/5012) are stitched by the gateway pairs at the exits, which provision their VRFs.

```sh
make lab-up        # build open-dci, dci-controller, labnode and the lab image, deploy
make lab-check     # all Go e2e tests (build tag e2e, ~5 min)
make lab-check-quick   # the quick, non-disruptive subset (~1-2 min; CI on pull requests)
make lab-perf      # failure semantics under load (not part of lab-check)
make lab-capture   # SRv6-in-VXLAN between gw-a1 and exit-a1
make lab-down
```

Requirements:
- Linux with `vrf`/`vxlan`/SRv6
- Docker
- containerlab (SUID-root or root; in CI: `make lab-up CLAB="sudo containerlab"`)
- Go ≥ 1.27
- network access for the first `make lab-up`: it builds the lab image (`lab/Dockerfile`:
  `quay.io/frrouting/frr:10.4.1` plus tcpdump, nftables, iperf3 for the tests)

## What it models

- **Dedicated gateways** hang off both exits like any fabric peer and start with a base
  config without tenant VRFs (`configs/gw-*/{node.yaml,frr.conf}`). `open-dci run` runs as
  a sidecar with `configs/gw-*/open-dci.yaml`: for each network it creates the VRF, bridge
  and VXLAN device and joins the partition's EVPN with them.
- **Redundant pairs:** the two gateways of a partition share locator, SIDs (pinned to the
  VNI) and ASN; each has its own loopback (`fd00:dc1:ff::a1` …) as encap source. Exits and
  leaves spread traffic over both.
- **Dual attachment:** each gateway reaches the fabric, the transport and the VPN routes via
  both exits (ECMP); a whole exit can fail. The spines connect to both exits, the core to
  all six.
- **No full mesh:** gateways run VPNv4/v6 only on their sessions to their two exits
  (`peers: [{interface: uplink0}, {interface: uplink1}]`); the exits relay the VPN routes
  in a ladder between their loopbacks (`2001:db8:e::a1` …): each exit peers with both exits
  of the neighbouring partitions, not with its own partner. With three partitions the
  closed ladder is the full partition mesh (four sessions per exit); a fourth partition
  would be the first that isn't connected to every other one. exit-a1/a2 reach the
  core in the default VRF via an extra link each (`swp5`).
- **Both transport modes side by side:**
  - Pair A's base config has the DCI network (`vrf104100`, at MTU 9000). SRv6 runs in VXLAN
    to either exit, which routes the DCI VRF into the core; open-dci raises the MTU.
  - Pairs B and C and their exits carry the transport in their partition's IPv6 underlay.
- **BFD** (`bfd profile dci`, 300 ms × 3) on every session of gateways and exits: gateway
  ↔ exit, exit ↔ spine, exit ↔ core. It lives in the base configs, not in open-dci.
- **The edge of the SRv6 domain:** the exits filter the locator block (`edgeFilter` in
  their `node.yaml`, standing in for switch ACLs); the gateways run open-dci's ingress
  filter.
- **Different tenant VNIs per partition** (3981/4011/5011, 3982/4012/5012), each tenant stitched via
  its own route target (65535:1001, 65535:26782482).
- **Static and controller-set networks side by side:** tenant 1 is written in each
  gateway's `open-dci.yaml`; tenant 2 comes through the gateways' API (`:9470`, token in
  `configs/api-token`, lab only). The core runs a fake metal-apiserver (`cmd/fakeapi`,
  `http://core:8080` on the management network), which serves project `tenant-2`'s
  private networks from `configs/core/metal-apiserver.yaml`, one per partition, labelled
  `open-dci.io/stitch: main`, and dci-controller (`configs/core/dci-controller.yaml`, every
  2 s, `/metrics` on `:9471`), which derives VRF, VNI, aggregates and route target and sets
  every gateway its partition's network.
- **OpenTelemetry:** the core also runs an OpenTelemetry Collector (`otelcol`, from the lab
  image; `configs/core/otelcol.yaml`, `http://core:4318`). The gateways export metrics (every
  2 s) and events to it; it writes them to `/tmp/otel-metrics.json` and `/tmp/otel-events.json`.
- **BMP:** the gateways' base config makes FRR report the VPN and EVPN routes to a small BMP
  station on the core (`cmd/bmpstation`, port 5000), which serves its current tables as JSON
  on `http://core:5001`.
- **Leaves** mirror metal-core's SONiC template (auto RTs, one tenant VRF per machine port).
  **Machines** announce their IPs via BGP to the leaf, as in metal-stack.
- **`labnode`** (`cmd/labnode`) is every node's entrypoint:
  1. waits for the links
  2. applies the node's `node.yaml` via netlink
  3. starts sidecars
  4. execs FRR

Routing tables of every node: [Routing tables](lab-routing.md).

## e2e tests

| Test | Checks |
|---|---|
| `TestControlPlane` | all sessions; per tenant VRF: provisioned devices (alias `open-dci`), L3VNI Up, End.DT46 into the VNI's table; remote locators, EVPN→VPN as aggregate with SID (no host routes), SRv6 encap routes to the remote aggregates, machines learn the remote aggregates, exits/core carry no tenant prefixes |
| `TestDataPlane`, `TestMTU` | both tenants between every pair of partitions, v4/v6 in both directions, full-size 9000 B packets |
| `TestTenantIsolation` | the two tenants have no routes to, and no reachability of, each other |
| `TestNoFallThrough` | a lookup that finds nothing in a tenant VRF (gateways, leaves) is unreachable, never the main table |
| `TestFailover` | one gateway per pair loses its uplink: all flows continue via the partner, then it rejoins |
| `TestGatewaysPeerWithTheirExit` | each gateway's only VPN sessions are the ones to its two exits; the exits relay every gateway's routes |
| `TestGatewaysAreNotTransit` | the exits never reach each other through a gateway (only-self-out in the gateways' base config) |
| `TestFabricHasNoTransportRoutes` | no leaf or spine has a route into the locator block, in any table (both transport modes) |
| `TestCoreAnnouncesPerVRF` | the core announces exit-a1/a2's default VRF only the exit loopbacks, their DCI VRF only the locator block |
| `TestExitLadder` | each exit's VPN sessions: its two gateways and both exits of each other partition, not its partner |
| `TestExitFailover` | a whole exit (exit-a1, exit-b2) goes down: all flows continue via the other exit, then it rejoins |
| `TestBothPathsSameSID` | remote gateways get every prefix from both gateways of a pair, with the same anycast SID |
| `TestEdgeDropsForgedSRv6FromFabric` | an underlay device forges SRv6 with a source spoofed inside the block: dropped at the exit |
| `TestGatewayDropsSRv6FromOutsideBlock` | forged SRv6 from inside the domain but outside the block: dropped by the gateway |
| `TestGatewayDropsTenantToTransport` | a tenant forges SRv6 to another tenant's SID (via a misrouted fabric): dropped by the gateway |
| `TestGatewayDropsOwnSourceSpoofed` | forged SRv6 with the gateway's own loopback as source (inside the block): dropped by the gateway |
| `TestGatewayDropsVXLANFromOutside` | VXLAN with tenant 1's VNI to gw-b1's VTEP from outside partition B's VTEP range (`vxlanSources`): dropped by the gateway |
| `TestRemovesProvisionedNetwork` | a network dropped from the config: FRR VRF, BGP instance and kernel devices removed |
| `TestRefusesForeignVRF` | a network whose VRF exists without open-dci's tag is refused, the VRF left untouched |
| `TestLocatorWithheldUntilReady` | a gateway's links come back: the exit only sends to it once its tenant VRF holds the fabric's routes (both transport modes) |
| `TestDrain` | `open-dci drain`: exit and leaf stop using the gateway, all flows continue via the partner, the sidecar keeps it drained; `undrain` brings it back |
| `TestWithdrawOnGrayFailure` | a gateway loses every remote locator (kernel `unreachable` routes) while BGP is fine: it withdraws, flows continue via the partner, and it returns once fixed (both transport modes) |
| `TestWithdrawal` | an aggregate whose last host route in partition A is gone disappears from all gateways' VPN tables, B's and C's fabrics and as blackhole from pair A, and comes back with the host |
| `TestGatewaysHealthy` | `open-dci status` healthy on all six gateways |
| `TestMetrics` | every gateway's `/healthz` answers 200 (locator announced), `/metrics` reports it healthy with its sessions, L3VNIs, SIDs and remote prefixes; `TestDrain` and `TestWithdrawOnGrayFailure` also check both endpoints (drained: 200; withdrawn: 503, counted) |
| `TestOpenTelemetry` | every gateway's metrics (healthy) and its "locator announced" event arrive at the Collector on the core |
| `TestOpenTelemetryCollectorOutage` | the Collector hangs (stopped process): the gateway keeps reconciling, stays healthy and can be drained; once it runs again, events arrive again |
| `TestBMP` | every gateway's FRR reports to the station: the remote partitions' VPN routes, from both exits and as selected, and the own fabric's type-5 host routes |
| `TestBMPWithdrawalAndStationOutage` | a route is withdrawn while the station hangs: the gateways aren't affected, the station learns of it afterwards, and of its return |
| `TestType5Hygiene` | the gateways' type-5 routes of remote prefixes carry the L3VNI's route target and the partition's site of origin, but no DCI RT or other community from the VPN |
| `TestSiteOfOriginNotExported` | gw-a1 announces its aggregate afresh, marked with the own site of origin (by hand): it never reaches the VPN, gw-a2's path carries the traffic; without the mark it is exported again |
| `TestControllerStitchesTenant2` | every gateway stitches tenant 2 as set by dci-controller: `status` shows its group and derived route target, `/metrics` one API network |
| `TestLabelChanges` | labels come and go while pings run between the untouched members (tenant 1 and tenant 2 A↔B, none may be lost): tenant 2 leaves and rejoins partition C; other groups come and go (pairs only provision their own partition's members, an unlabelled network is ignored, the same value in another project is a group of its own, two networks with one value in a partition are reported as skipped by the controller, VRF IDs beyond 16 bits get the same hashed SID on both gateways of a pair) without a single removed line on gw-a1; the remaining VRFs keep their ifindex (never rebuilt); a lone member stays provisioned |
| `TestMetalAPIOutage` | metal-apiserver unreachable: the controller pushes nothing and turns unhealthy (`/healthz` 503, errors counted); the gateways keep their networks and stay healthy, tenant 2 keeps working |
| `TestControllerOutage` | dci-controller stopped: a label change doesn't reach the gateways, nothing changes; once it runs again, the change arrives |
| `TestAPI` | the gateway API, called from the core over the management network (Connect protocol): wrong token refused, networks listed with their origin (config, or API and owner), an operator's network (owner `e2e`) provisioned and kept while the controller runs, a conflicting `PutNetwork` refused, another owner's network not deletable, `SetNetworks` reports the conflicting entry and applies the rest |
| `TestApplyKeepsSIDs` | an API network added to and removed from gw-a1 and gw-b1 (both transport modes) while `ip monitor route` records: no End.DT46 route of another VRF is deleted (re-entering the unchanged SRv6 locator makes FRR re-install all of them, which cost pings under load) |
| `TestAPIConflictsSetAside` | API networks the system already uses for something else (a VRF named `uplink0`, the VNI of gw-a1's DCI network) are set aside and listed as skipped; a third network of the same write is provisioned, no reconcile fails, the base config is untouched |
| `TestSelfHealAfterFRRReload` | `frr-reload.py` of the base config wipes all open-dci lines → back within one interval |
| `TestRecoversFromNoBestPath` | forces the race of a reconcile during `frr-reload.py` (which can leave tenant routes without a best path) three times: the gateway repairs it itself and is healthy again each time |
| `TestSelfHealMTU` | DCI devices reset to 9000 → raised again, 9000 B packets pass |
| `TestRemovesStaleConfig` | a peer dropped from the config is removed from FRR |
| `TestAggregation` | each pair announces its partition's ranges instead of the host routes; the own fabric doesn't get them back as type-5; blackhole for unused addresses |
| `TestDefaultRoute` | partition C (`defaultRoute: export`) shares m-c's default route: partition A (`import`) reaches an address behind it via SRv6, partition B doesn't get it; a default route from A's own fabric wins |
| `TestExportFilter` | a machine announces a prefix outside the allowlist and a default route: learned by the gateway, never exported |
| `TestImportFilter` | the remote gateway exports a prefix outside the local allowlist: received as VPN route, never imported |
| `TestRouteTargetChange` | a network of partition B moves to another route target and back, prefix and RD unchanged: gw-a1 has it in the VRF of the new group only |
| `TestPeerRouteTargetFilter` | the remote gateway sends a route target that isn't configured: dropped at the session |
| `TestMaxPrefixes` | a peer exceeding `maxPrefixes` loses its session; limit restored by open-dci, session back after `clear bgp` |

`TestPerfFailover` (build tags `e2e perf`, `make lab-perf`, ~4 min) is not part of the
suite: it fails gw-b2 and the exit spine-b forwards leaf-b's traffic through (links down,
or silently dropping everything) while pings
and iperf3 TCP streams run between the partitions, and logs the packet loss on failure and
recovery and the longest TCP stall. It fails only if a TCP connection breaks or a flow
doesn't recover. Results: [Operation](internals.md#failure-semantics).

Debugging:

```sh
docker exec clab-open-dci-gw-a1 open-dci status -c /etc/open-dci/config.yaml
docker exec clab-open-dci-gw-a1 wget -qO- localhost:9469/metrics   # also /healthz
docker exec clab-open-dci-gw-a1 vtysh -c 'show bgp ipv4 vpn'
docker exec clab-open-dci-core tail -n 5 /tmp/otel-events.json     # exported events
docker exec clab-open-dci-core wget -qO- localhost:5001               # routes reported with BMP
docker logs clab-open-dci-gw-a1        # labnode + open-dci output (FRR's own logs don't show here)
```
