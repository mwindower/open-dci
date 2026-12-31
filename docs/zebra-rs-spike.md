# Spike: zebra-rs instead of FRR on the gateways

Branch `spike/zebra-rs`, December 2026. The question: can open-dci's gateways run
[zebra-rs](https://github.com/zebra-rs/zebra-rs) instead of FRR, now that it has a
`gateway-pe` mode (one VRF with an EVPN L3VNI *and* SRv6 L3VPN)?

**Yes.** All six lab gateways run zebra-rs without FRR, in both transport modes, with tenant 1
from the config file and tenant 2 through the API. Leaves, spines, exits, core and machines
stay on FRR 10.4.1, so the lab also tests the interoperation. It needs workarounds for several
gaps in zebra-rs (below), one of which costs bandwidth in the recommended mode.

Tested with zebra-rs commit `1211b10` (31 December 2026), built from source
(`make zebra-image`); the last nightly package checked was older than it. Upstream has no `Cargo.lock`, so a rebuild may pick up
other dependency versions.

## Results

- **e2e tests:** 51 of 51 pass from a clean deploy. The tests that query a gateway's routing
  daemon were ported; what they no longer check is listed under [Tests](#tests).
- **Failures under load** (`make lab-perf`, one run; the gray failure is from separate runs),
  against the FRR numbers in
  [Failure measurements](performance.md):

  | Failure | zebra-rs: loss on failure / return | FRR 10.4.1 |
  |---|---|---|
  | gateway, link | 0.22 s / 0 s | 0.26 s / 0 s |
  | gateway, hung | 1.04 s / 0 s | 1.0 s / 0 s |
  | gateway, drained | 0 s / 0 s | 0 s / 0 s |
  | gateway, gray failure | 2.6–3.8 s / 0 s | 2.8 s / 0 s |
  | exit, link | 0.16 s / 0.02 s | 0.18 s / 0 s |
  | exit, hung | 0.88 s / 0.02 s | 0.9 s / 0 s |

  The longest TCP stall was 1.2 s (hung gateway, hung exit). In the other gateway rows no TCP
  stream crossed the failing gateway. ECMP decides that per run: in one full run no measured
  flow crossed it in the gray failure, which then showed no loss.
- **Convergence:** a tenant prefix that goes or comes in partition A is gone from or present
  in partition B after about 2 s or 4 s.
- **Restart:** after a crash (`SIGKILL`) or a stop (`SIGTERM`) of zebra-rs the gateway comes
  back by itself (`TestRoutingDaemonRestart`).
- **Forwarding** is the same Linux kernel data path; `dcibench` doesn't involve the routing
  daemon.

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
| One policy per direction for all address families on an unnumbered session (at first: no SRv6 VPN routes at all) | Separate multihop sessions to the exits' loopbacks; the exits' config changes, too. |
| No maximum-prefix for VPNv4/v6 | `peers[].maxPrefixes` is gone. An exit can flood a gateway with routes that match a network's route target and allowlist. |
| Policies per session, not per VRF | One policy per direction with an entry per network. Marks (large communities `ASN:0:2`, `ASN:0:3`) tell VPN from fabric routes. |
| Imports EVPN routes by the exact route target; FRR also matches the VNI alone | open-dci learns the fabric's route targets from the EVPN table and configures them (`internal/gateway/fabric.go`). |
| The global `adv-interval` only reaches peers that exist when it is set, and the VPN families ignore a neighbor's own one | VPN updates waited up to 30 s. open-dci sets the timer in the commit that creates its peers; the base config must not. According to the source, a peer added later keeps the 30 s until zebra-rs restarts. |
| Never sets the SRv6 encapsulation source | open-dci sets it (`internal/kernel/seg6.go`). |
| End-of-RIB isn't visible | The locator gate waits until an EVPN session has been up for 3 s, a guess instead of a signal. |
| A static route can't use a link-local next hop on a given interface | The routes across the transport veth are kernel routes of open-dci (protocol 157). |
| `set` leaves of a policy entry can't be deleted | open-dci only adds and removes whole entries. |
| `vtyctl apply` exits with 0 when zebra-rs rejects the change | open-dci checks the output. |
| No VLAN-aware bridges for L3VNIs | The base config's DCI network needs a bridge of its own. |
| BFD timers are fixed (300 ms × 3) | Fine for the lab. |

Two more findings are independent of zebra-rs:

- A VPN session can't end at the gateway loopback if the exit's address is outside
  `locatorBlock`: the ingress filter drops it. Hence `gateway.vpnSource`.
- The Go netlink package doesn't decode SRv6 encapsulation in multipath routes, so the health
  check didn't see the SIDs of ECMP routes. `internal/kernel/routes.go` decodes them itself.

## Upstream since the first version

The spike started on `e0f4d6c`. What came after it, up to `1211b10`:

- [#2989](https://github.com/zebra-rs/zebra-rs/pull/2989) fixes a **tenant isolation bug**: when
  a network moved to another route target, the remote gateways kept its route in the VRF of the
  old group, also in the kernel. `TestRouteTargetChange` fails on `e0f4d6c` and passes on
  `1211b10`. Don't use an older version.
- [#2990](https://github.com/zebra-rs/zebra-rs/pull/2990): a VRF keeps a route when one of its
  paths loses its next hop. No difference was measured in the lab.
- [#2988](https://github.com/zebra-rs/zebra-rs/pull/2988): a released SID isn't given to another
  VRF for 120 s. A network that takes over such a SID has another one until then, possibly not
  the same on both gateways of a pair. Not tested.
- [#2987](https://github.com/zebra-rs/zebra-rs/pull/2987): SRv6 VPN routes over unnumbered
  sessions. Not used yet: such a session has one policy per direction for all address families,
  and open-dci needs different ones for the fabric and the VPN. The lab keeps the sessions
  between loopbacks and `vpnSource`.

The other gaps above are unchanged.

## Changes to the configuration

- `peers[]` has only `address` (IPv6) and `asn`; `interface` and `maxPrefixes` are gone.
- `gateway.vpnSource` is new: the gateway's end of the VPN sessions, an address of the base
  config that the exits reach in their default VRF.
- `networks[].sid` ends at 57343 (`0xdfff`).
- `--vtyctl` replaces `--vtysh`, and the metrics `open_dci_config_*` replace `open_dci_frr_*`.

## Tests

`TestRouteTargetChange` is new (see above); FRR on `main` hasn't been checked for the same
problem. Removed or changed in substance:

- `TestMaxPrefixes` is gone, as the feature is.
- `TestRecoversFromNoBestPath` became `TestReloadDuringApply`: same race, no recovery to test.
- `TestSiteOfOriginNotExported` became `TestSiteOfOriginNotImported`: a marked route is now
  refused where it enters from the fabric. The second check, on export, has no e2e test.
- zebra-rs has no command for the state of an L3VNI; the test looks at the kernel devices.

## Not done

- Only the lab: no real hardware, no scale test (number of VRFs and routes), no long run.
- Release image (`Dockerfile`), systemd unit, CI workflow, the website and the other files in
  `docs/` still describe FRR.
- None of the gaps has been reported to zebra-rs.
- zebra-rs is AGPL-3.0 (open-dci: MIT). open-dci runs it as a separate program.

## Assessment

It works and makes open-dci simpler where FRR needed ordering and recovery tricks. Before it
could replace FRR, zebra-rs needs ECMP inside a VRF and a prefix limit for VPN routes, plus a
release that contains `gateway-pe`; then scale and long-run tests would follow.
