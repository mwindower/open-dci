# Spike: zebra-rs instead of FRR on the gateways

Branch `spike/zebra-rs`, December 2026. The question: can open-dci's gateways run
[zebra-rs](https://github.com/zebra-rs/zebra-rs) instead of FRR, now that it has a
`gateway-pe` mode (one VRF with an EVPN L3VNI *and* SRv6 L3VPN)?

**Yes.** All six lab gateways run zebra-rs without FRR, in the default-VRF transport mode, with tenant 1
from the config file and tenant 2 through the API. Leaves, spines, exits, core and machines
stay on FRR 10.4.1, so the lab also tests the interoperation. It needs workarounds for several
gaps in zebra-rs (below).

Partition A ran its transport in a DCI network until zebra-rs `4024719` (all tests passed), and
was then moved to the default VRF like B and C: without ECMP inside a VRF the DCI network only
uses one of the two exits. open-dci still supports the mode, but on this branch only unit tests
cover it.

Tested with zebra-rs v26.12.5 (`3fa47f2`), the first release with everything open-dci uses, built
from source (`make zebra-image`). Upstream has no `Cargo.lock`, so a rebuild may pick up other
dependency versions. The failure and throughput measurements below were taken with `4024719`, from
the day before.

## Results

- **e2e tests:** 49 of 49 pass from a clean deploy (51 with the DCI network, two of them only about it). The tests that query a gateway's routing
  daemon were ported; what they no longer check is listed under [Tests](#tests).
- **Failures under load** (`make lab-perf`, one run), against the FRR numbers in
  [Failure measurements](performance.md):

  | Failure | zebra-rs: loss on failure / return | FRR 10.4.1 |
  |---|---|---|
  | gateway, link | 0.22 s / 0 s | 0.26 s / 0 s |
  | gateway, hung | 1.0 s / 0 s | 1.0 s / 0 s |
  | gateway, drained | 0 s / 0 s | 0 s / 0 s |
  | gateway, gray failure | 3.9 s / 0 s | 2.8 s / 0 s |
  | exit, link | 0.16 s / 0.02 s | 0.18 s / 0 s |
  | exit, hung | 0.90 s / 0.02 s | 0.9 s / 0 s |

  The longest TCP stall was 1.2 s (hung gateway, hung exit).

  Twice in several earlier runs, all flows of the lab stopped at the same moment (5.5 s and 9.8 s): BFD
  went down on every gateway in all partitions within milliseconds, in the second case also
  between the core and the exits, which run FRR. That points to a stall of the machine running
  the lab. The runs were repeated and not counted.
- **Convergence:** a tenant prefix that goes or comes in partition A is gone from or present in
  partition B after 1.9–2.1 s or 1.7–3.3 s (two rounds).
- **Resources:** zebra-rs takes about 105 MB of memory on a lab gateway, open-dci 35 MB; the
  whole container uses 3–4 % of a core at rest.
- **Restart:** after a crash (`SIGKILL`) or a stop (`SIGTERM`) of zebra-rs the gateway comes
  back by itself (`TestRoutingDaemonRestart`).
- **Throughput:** the kernel forwards, and zebra-rs's routes (nexthop objects, two-way ECMP) are as
  fast as FRR's within 4 %: about 0.4 Mpps on one core and 1.8–2.0 Mpps on four
  ([comparison](throughput.md#results-frrs-and-zebra-rss-routes)).

## What gets better than with FRR

- **Atomic changes.** open-dci applies additions and removals as one commit that zebra-rs
  takes completely or not at all. The ordered removal of a VRF, the asynchronous `no vni` and
  the partly applied `vtysh` batches are gone.
- **Withdrawal works.** Routes leaked from a tenant VRF disappear with their source
  (`TestWithdrawal`), which FRR 10.5 to 10.7 fail at.
- **No stuck prefixes.** The missing best path after a reload during a reconcile didn't occur
  (`TestReloadDuringApply`), so its recovery code is gone.
- **SIDs stay** when networks come and go (`TestApplyKeepsSIDs`), without FRR's special case.

## Gaps in zebra-rs and how open-dci deals with them

| Gap | Consequence |
|---|---|
| No ECMP inside a VRF (`maximum-paths` only exists in the default instance) | **DCI-network mode sends all transport traffic through one exit**, the other one is only a standby. No workaround. The default-VRF mode uses both exits. |
| No maximum-prefix for VPNv4/v6 | `peers[].maxPrefixes` is gone. An exit can flood a gateway with routes that match a network's route target and allowlist. |
| Imports EVPN routes by the exact route target; FRR also matches the VNI alone | open-dci learns the fabric's route targets from the EVPN table and configures them (`internal/gateway/fabric.go`). |
| The global `adv-interval` only reaches peers that exist when it is set, and the VPN families ignore a neighbor's own one | VPN updates waited up to 30 s. open-dci sets the timer once the sessions exist; the base config must not. According to the source, a peer added later keeps the 30 s until zebra-rs restarts. |
| Never sets the SRv6 encapsulation source | open-dci sets it (`internal/kernel/seg6.go`). |
| `wait-for evpn` (announce a prefix only after End-of-RIB) doesn't exist for the networks of a VRF | In DCI-network mode the locator gate still waits until an EVPN session has been up for 3 s, a guess instead of a signal. |
| A static route can't use a link-local next hop on a given interface | The routes across the transport veth are kernel routes of open-dci (protocol 157). |
| `set` leaves of a policy entry can't be deleted | open-dci only adds and removes whole entries. |
| `vtyctl apply` exits with 0 when zebra-rs rejects the change | open-dci checks the output. |
| No VLAN-aware bridges for L3VNIs | The base config's DCI network needs a bridge of its own. |
| BFD timers are fixed (300 ms × 3) | Fine for the lab. |

Independent of zebra-rs: the Go netlink package doesn't decode SRv6 encapsulation in multipath
routes, so the health check didn't see the SIDs of ECMP routes. `internal/kernel/routes.go`
decodes them itself.

## Upstream since the first version

The spike started on `e0f4d6c`. zebra-rs has since implemented the six steps its maintainer
planned in [discussion 2976](https://github.com/zebra-rs/zebra-rs/discussions/2976). What
open-dci uses of it:

- **VPN routes on the unnumbered sessions**
  ([#2987](https://github.com/zebra-rs/zebra-rs/pull/2987),
  [#2994](https://github.com/zebra-rs/zebra-rs/pull/2994)): the separate sessions between
  loopbacks and `gateway.vpnSource` are gone, `peers[].interface` is back, and the exits run the
  same FRR config as on `main`.
- **Policies per VRF** ([#2991](https://github.com/zebra-rs/zebra-rs/pull/2991)): each tenant VRF
  has its own import, export and type-5 policy with its allowlist. The two policies of the
  session only decide which kinds of routes may cross it
  ([#2995](https://github.com/zebra-rs/zebra-rs/pull/2995) made `match evpn` usable there). The
  type-5 routes no longer carry the route targets of the DCI or of the source partition.
- **`wait-for evpn`** ([#2996](https://github.com/zebra-rs/zebra-rs/pull/2996)): in the default
  VRF zebra-rs holds the locator back until End-of-RIB and withdraws it at once when no EVPN
  session is left. open-dci's own gate stays in front of it, because the gateway first has to
  learn the fabric's route targets.
- **Tenant isolation** ([#2989](https://github.com/zebra-rs/zebra-rs/pull/2989)): when a network
  moved to another route target, the remote gateways kept its route in the VRF of the old group,
  also in the kernel. `TestRouteTargetChange` fails on `e0f4d6c` and passes since `1211b10`.
  Don't use an older version.

Not used or not tested:

- **D-PATH** (RFC 10039, [#2999](https://github.com/zebra-rs/zebra-rs/pull/2999)) could replace the
  site of origin for loop prevention, but only if all gateways of a partition run zebra-rs. The
  gateways of a pair share their ASN and refuse each other's routes by the AS path anyway.
- A released SID isn't given to another VRF for 120 s
  ([#2988](https://github.com/zebra-rs/zebra-rs/pull/2988)). A network that takes over such a SID
  has another one until then, possibly not the same on both gateways of a pair. Not tested.

## Changes to the configuration

- `peers[].maxPrefixes` is gone.
- `networks[].sid` ends at 57343 (`0xdfff`).
- `--vtyctl` replaces `--vtysh`, and the metrics `open_dci_config_*` replace `open_dci_frr_*`.

## Tests

`TestRouteTargetChange` is new (see above); FRR 10.4.1 on `main` passes it. Removed or changed in substance:

- `TestMaxPrefixes` is gone, as the feature is.
- `TestRecoversFromNoBestPath` became `TestReloadDuringApply`: same race, no recovery to test.
- `TestSiteOfOriginNotExported` became `TestSiteOfOriginNotImported`: a marked route is now
  refused where it enters from the fabric. The second check, on export, has no e2e test.
- zebra-rs has no command for the state of an L3VNI; the test looks at the kernel devices.

## Not done

- Only the lab: no real hardware, no scale test (number of VRFs and routes), no long run.
- Release image (`Dockerfile`), systemd unit, CI workflow, the website and the other files in
  `docs/` still describe FRR.
- The remaining gaps haven't been reported to zebra-rs.
- zebra-rs is AGPL-3.0 (open-dci: MIT). open-dci runs it as a separate program.

## Assessment

It works and makes open-dci simpler where FRR needed ordering and recovery tricks. Before it
could replace FRR, zebra-rs needs ECMP inside a VRF and a prefix limit for VPN routes, plus a
release that contains `gateway-pe`; then scale and long-run tests would follow.
