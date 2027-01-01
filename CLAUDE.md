# CLAUDE.md

Guidance for AI agents working in this repository.

## This branch: spike/zebra-rs

The gateways run zebra-rs instead of FRR; everything else in the lab stays on FRR. Read
`docs/zebra-rs-spike.md` first: it overrides what this file says about FRR *on the gateways*
(`internal/frr` → `internal/zebra`, `vtysh` → `vtyctl`, base config
`lab/configs/gw-*/zebra-rs.yaml`). `make zebra-image` builds the gateway
image. Capture `internal/zebra/testdata/gw-a1.running.formal` with
`vtyctl show "show running-config formal"`. The website and packaging aren't ported.
All three partitions use the default-VRF transport here, partition A too (no `vrf104100`, no
`swp5`); the DCI-network mode only has unit tests (`internal/zebra/testdata/dci-network.yaml`).

## What this is

`open-dci` stitches tenant VRFs across independent EVPN/VXLAN domains (e.g. metal-stack
partitions) using SRv6 L3VPN. It turns a dedicated FRR box at the exit of an EVPN fabric
into a DCI gateway: it provisions the tenant VRFs as EVPN L3VNIs and exports them as
VPNv4/v6 with an End.DT46 SID, SRv6 transport in a DCI network (EVPN VRF) or the default
VRF. VNIs may differ per partition.

Scope decisions, which should not be revisited without the user:
- **L3 only** (type-5 ↔ VPNv4/v6). No L2 stretch.
- **Stock FRR + Linux kernel.** No custom data plane.
- **Dedicated gateways only.** The tenant's metal-stack firewall as gateway ("augmenting"
  its tenant VRFs) was tried and dropped (history: `docs/phase0b-findings.md`).
- **Add to the base config, own only what it provisions.** The tool never writes
  `frr.conf`. It adds lines to the running FRR via `vtysh` and re-adds them when the base
  system reloads. Block headers of the base config are never removed. It creates the
  tenant VRFs (VRF, bridge, VXLAN device, `networks[].vni` required), tags them with the
  interface alias `open-dci`, and only ever changes or deletes devices with that tag. The
  transport VRF belongs to the base config.
- **Keep the code independent of metal-stack.** Discover state from kernel and FRR (ASN,
  router-id, VNI device chain) instead of assuming metal-networker's names. metal-stack
  specifics belong in the lab and in docs. The metal-stack integration is a separate
  program, `dci-controller` (`cmd/dci-controller`, `internal/controller`,
  `internal/metalstack`): it reads metal-apiserver's labelled networks and sets the
  gateways their networks through the gateway API. The open-dci binary imports none of it.
- **Two transport modes**:
  - `transport.vrf` set: a DCI network (EVPN VRF) joined to the default VRF by a veth pair.
    Route leaking does not work (see `docs/phase0b-findings.md`).
  - unset: the default VRF; the locator is announced by the default BGP instance. Safe only
    by configuration (exits announce locators only to gateways and core, edge filter);
    the DCI network isolates by construction and is the recommended mode.

  The lab runs pair A (gw-a1/gw-a2) in the first mode and pairs B and C in the second.
- **No full mesh:** gateways run VPN only on their base session to the exit
  (`peers[].interface`, one per exit); the exits relay VPN routes among themselves (lab: a
  ladder, each exit peering with both exits of the neighbouring partitions; with the lab's
  three partitions that is the full partition mesh).
  `peers[].address` (direct multihop to remote gateways) still exists.
- **Redundancy by anycast:** the gateways of a partition share locator, pinned SIDs
  (`networks[].sid`, default the VNI) and ASN; each has its own `gateway.loopback`.
- **The SRv6 domain is closed at its edge:** open-dci's ingress filter (nftables, pure-Go
  `google/nftables`, no `nft` binary needed) on the gateways, ACLs on the exits.
- **Go** for everything, lab tooling included. No bash scripts.

## Layout

- `cmd/open-dci`: CLI. `internal/config`: schema and validation. `internal/frr`:
  `dci.conf.tpl`, parser, drift/removals, vtysh. `internal/kernel`: netlink.
  `internal/gateway`: reconcile, pre-flight, screening of API networks, status,
  `Monitor`. `internal/metrics`: `/metrics` and `/healthz` (`run --listen`), served from
  what `run` last published. `internal/telemetry`: OpenTelemetry export (OTLP/HTTP, off
  unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set) of the same metrics (Prometheus bridge) and
  of events (the changes between two `Monitor` snapshots). It must never block `run`.
  The gateway API: `api/opendci/v1/gateway.proto` (generated code committed; `make proto`,
  CI runs `make proto-check`), served by `internal/api` (`run --api-listen`, bearer token,
  connect-go: gRPC, gRPC-Web, Connect, reflection); the networks live per owner in
  `internal/gateway/apistore.go` (persisted, merged into the config, the config file
  wins, the older API network wins). `cmd/dci-controller` + `internal/controller`: the
  controller; `internal/metalstack`: mapping (labels → networks), client, `fakeapi`
  (the lab's fake metal-apiserver); unit tests fake its answers with metal-stack's
  `client.NewTestInterceptor` (`metalstacktest`: expected calls in order, no server).
- `internal/frr/testdata/gw-{a1,b1}.golden` are the rendered configs for the lab's gateways
  (`go test ./internal/frr -update` rewrites them; review the diff!).
  `testdata/gw-a1.running.conf` is a real FRR running-config: every rendered line must
  appear in it verbatim, otherwise drift detection re-applies forever.
- `lab/`: the containerlab lab (25 nodes, `clab-open-dci-<node>`).
  - The gateway pairs gw-a1/gw-a2, gw-b1/gw-b2 and gw-c1/gw-c2 hang off the exits, start with a base
    config without tenant VRFs (`configs/gw-*/{node.yaml,frr.conf}`) and run `open-dci run`
    as a sidecar with `configs/gw-*/open-dci.yaml`. They provision two tenants (m-a/m-b/m-c,
    m-a2/m-b2/m-c2). Pair A's base config has the DCI network (vrf104100); pairs B and C use
    their partition's IPv6 underlay. The exits' `node.yaml` has an `edgeFilter` (labnode, nftables).
  - Two exits per partition (exit-a1/a2, exit-b1/b2, exit-c1/c2); every gateway is attached to both
    (`uplink0`/`uplink1`), and the exits relay the VPN routes in a ladder.
  - `lab/cmd/labnode` is the container entrypoint (node.yaml → netlink → sidecars → FRR).
  - Tenant 2 comes through the gateways' API (`:9470`, token `configs/api-token`):
    the core runs `lab/cmd/fakeapi` (`http://core:8080`, serves
    `configs/core/metal-apiserver.yaml`, labelled `open-dci.io/stitch: main`) and `dci-controller`
    (`configs/core/dci-controller.yaml`, every 2 s, `/metrics` on `:9471`). Its route
    target is derived (`65535:26782482`, from `tenant-2/main`); tests change metal-apiserver's
    answer via `/run/fakeapi/` on the core, and stop the controller with `pkill -STOP`.
  - The core also runs an OpenTelemetry Collector (`otelcol`, copied into the lab image from
    the version pinned in `lab/Dockerfile`), which writes the gateways' exports to `/tmp/otel-*.json`.
  - BMP comes from FRR, not from open-dci: the gateways' base config has `bmp targets`
    (`-M bmp` in `lab/daemons`), the core runs `lab/cmd/bmpstation` (`lab/internal/bmp`; its
    tables as JSON on `:5001`). `pre-policy` stays empty without `soft-reconfiguration inbound`.
  - `lab/cmd/dcibench` + `lab/internal/bench` (docs/throughput.md): the throughput benchmark,
    independent of the containerlab lab. It builds a gateway without FRR from
    `gateway.EnsureKernel` plus static copies of the routes zebra-rs or FRR installs
    (`-routes`, `staticRoutes`; keep it in line with `docs/lab-routing.md`).
  - e2e tests: `lab/*_test.go`, build tag `e2e`.
- Documentation comes in two parts:
  - `website/`: the **user** documentation (Docusaurus, published to GitHub Pages by
    `.github/workflows/pages.yaml`; `make website`, `make website-serve`): concise and
    explanatory, one focused page per topic, in sections (introduction, getting started,
    configuration, operation, metal-stack); sidebar order in `sidebars.ts`. `.md` pages are
    CommonMark (`markdown.format: detect`); the build fails on any broken link or anchor.
    `website/go.mod` only keeps the go tool out of `node_modules`.
  - `docs/`: the **developer** documentation (index `docs/README.md`): internals (what
    exactly is changed in kernel and FRR), the security analysis (`docs/security.md`: keep
    its findings table current), the reasoning in detail, measurements, the lab and
    its routing tables, development, roadmap, proposals, and the phase 0/0b findings
    (historical design reasoning). Implementation details and experiment results go here,
    not on the website; the website links to them.
  - `go test ./tools/doclinks` checks the links of `docs/`, the READMEs and between them and
    the website.
- `website/static/img`: the drawings `logical-view.svg` (static) and `packet-flow.svg` (the
  animation), used by the README and the website. They're plain SVG (+ SMIL), no scripts,
  because GitHub renders them via `<img>`. Both are generated by `tools/packetflow`
  (`make docs-svg`; a test fails if a committed SVG is stale). Change the generator, not
  the SVG, and check both colour schemes plus a few moments of the animation in a browser.
  `mascot.svg` (the weaver bird, the landing page's hero) is hand-drawn plain SVG with its own
  dark-mode colours. `logo.svg` is the app icon (favicon, navbar, README): the mascot's bird,
  slimmer, on the braided threads; dark ground, so it needs no dark-mode variant.
- Publishing: `LICENSE` (MIT), `Dockerfile` (FRR base image for vtysh),
  `deploy/systemd/`, `.goreleaser.yaml` + `.github/workflows/release.yaml` (tag `v*`), and
  `.github/workflows/ci.yaml` (unit tests + the full lab on a GitHub runner; containerlab and
  FRR versions pinned there).

## Commands

```sh
make test            # unit tests
make lint            # gofmt + go vet (as in CI)
make build           # lab/bin/open-dci (static)
make lab-up          # build + deploy
make lab-check       # all e2e tests against the running lab (~5 min)
make lab-check-quick # the quick, non-disruptive subset (QUICK_TESTS in the Makefile)
make lab-perf        # failure semantics under load (tags e2e,perf; not in lab-check)
make lab-redeploy    # down + up + check
make bench-local     # throughput benchmark over a veth; for real numbers: two servers
make lab-capture
make lab-down
docker exec clab-open-dci-gw-a1 open-dci status -c /etc/open-dci/config.yaml
docker exec clab-open-dci-<node> vtysh -c '<cmd>'
```

A change counts as verified only after `make lab-redeploy` (the full suite) passes from a
clean deploy; `make lab-redeploy-quick` is for iterating. CI runs the quick subset on
pull requests and the full suite on main, nightly and on manual runs. e2e tests wait with
`waitFor`/`waitAll` (parallel) and count rounds or reconciles (`waitControllerRounds`,
`waitReconciles`) instead of sleeping; read-only subtests are `t.Parallel()`. New
non-disruptive tests belong in `QUICK_TESTS`.
Binaries are bind-mounted, and `go build` replaces the inode, so a running lab keeps the
old binary until it is redeployed (or you `docker cp` for a quick look).

## Gotchas (learned the hard way)

- `net.vrf.strict_mode=1` is required for End.DT46 and only exists after the first VRF. If
  it is missing, FRR shows the SID but the kernel route is rejected (`B>r`).
- FRR `import vrf <evpn-vrf>` leaks EVPN routes as **invalid** (VTEP next hop resolved in the
  source VRF).
- An incoming BGP connection is assigned to the BGP instance of the VRF it arrived in, so the
  VPN session must enter via a default-VRF interface (the veth).
- The local `ip rule` at priority 0 makes default-VRF addresses "local" inside VRFs; it
  must go behind l3mdev.
- 9000 B on the DCI network's bridge/vni/vlan black-holes full-size SRv6 packets without an
  ICMP error; the DCI chain needs ≥ tenant MTU + 64.
- The veth uses link-local next hops (`fe80::1`/`fe80::2`), so a `redistribute connected`
  in the base config's DCI VRF doesn't announce a transfer net.
- FRR prints some lines differently from how they are typed (e.g. `func-bits 16` is dropped
  as the default). Render in canonical form; `TestRenderMatchesRunningConfig` guards this.
- Removing a provisioned VRF only works in this order: `no vni`, then (after zebra has told
  bgpd, asynchronously) `no router bgp X vrf Y`, then the kernel devices, then `no vrf Y`.
  `no vrf` of an active VRF fails and makes vtysh fail the whole batch.
- In a `route-map vpn export`, `set extcommunity rt X` *adds* X to the export RTs, and
  `set extcommunity none` drops the route entirely; only `rt vpn export` replaces them.
  Route-map changes take effect after FRR's route-map delay timer (~5 s).
- VPN routes keep the extended communities they brought (DCI RT, the source partition's
  RTs and router MAC), and a VRF's type-5 announcement merges its own into them. The only
  place to clean them is the `advertise ... route-map` (`DCI-ADV`): not the shared VPN
  filter route-maps, because the export one runs *after* FRR added the export RTs (deleting
  all would drop the route). FRR 10.4.1's syntax is `set extended-comm-list X delete`
  (`extcomm-list` is unknown), an *expanded* list deletes every community once its regex
  matches the whole string, and the order of several `set`s in one entry isn't defined:
  delete in one entry with `on-match next`, then set the SoO in the next.
- A `route-map vpn export` deny only keeps a route *out*: when an attribute change of an
  already exported route makes the filter deny it, FRR 10.4.1 keeps the stale VPN copy
  (`vpn_leak_from_vrf_update` returns early). Filters on attributes (SoO) hold for new
  routes only; e2e tests must announce the route afresh.
- The sidecar reverts manual FRR changes to its own lines within one interval; e2e tests
  that need a deliberately wrong state pause it (`pkill -STOP -f "open-dci run"`).
- SRv6 encapsulation routes the *outer* packet in the tenant VRF's table (not main), by its
  destination SID; the nexthop in the encap route doesn't help. So tenant VRFs need
  `unreachable default` *and* `throw <locatorBlock>`. Policy rules (`ip rule ... iif`) can't
  separate tenant packets from encapsulated ones (the re-lookup keeps the iif); nftables
  prerouting can. Any node that originates SRv6 (e.g. in tests) needs a route to the SID.
- Locally generated packets pass prerouting via `lo`, and the own DCI VRF answers via the
  veth with a link-local source (e.g. ICMPv6 "unreachable route" to the own loopback when a
  remote gateway disappears); exempt both from source filters, or the counters fill up.
- FRR tracks the remote *SID* as next hop of imported SRv6 VPN routes and, for single-hop
  eBGP (the unnumbered exit session), requires it to be connected: invalid paths ("Must be
  Connected") until `bgp disable-ebgp-connected-route-check` (per-neighbor
  `disable-connected-check` is refused for interface peers); takes effect after a session
  reset. Exits need `allowas-in 1` towards their gateways (the VPN routes carry the exit's
  AS from EVPN) and, in FRR, VPN families only exist in the default instance.
- BFD only helps if *every* neighbour of a node runs it: with BFD on gateway↔exit and
  exit↔core but not spine↔exit, a hung exit still black-holes the fabric's traffic for the
  spine's hold time. `make lab-perf` fails the exit on spine-b's ECMP path for that reason.
- FRR 10.5.1, 10.6.0, 10.6.2 and 10.7.1 don't withdraw routes leaked from a tenant VRF
  (VRF → VPN and VRF → type-5) once their source is gone: removed prefixes stay routed in
  all other partitions, and `no advertise ipv4 unicast` leaves the type-5 routes too. The
  lab pins 10.4.1; `TestWithdrawal` catches it. Re-test before moving to a newer FRR.
- FRR 10.4.1 (and 10.5.1) ignore BFD down on the core's sessions to the exits (bgpd logs
  the state change, the session stays Established); spine and gateway sessions are fine.
  The lab's core uses `timers 1 3` towards the exits as a fallback.
- FRR (10.4.1 and 10.6.0) with kernel nexthop groups revives a next hop whose link comes back up, even
  though BGP withdrew the path: zebra reuses the group (`rib nhg matched, changed
  'false'`). The lab's gateways, exits, spines and core run `no zebra nexthop kernel
  enable`; without it, the locator gate is useless.
- FRR 10.4.1's `aggregate-address` in a tenant VRF is unusable for `networks[].aggregates`:
  it stays after its last more specific route (an EVPN type-5) is gone, and its VPN copy
  stays even after `no aggregate-address` (only `no export vpn`/`export vpn` flushes it).
  open-dci therefore decides itself which aggregates have hosts from the own fabric
  (`internal/gateway/aggregate.go`; VPN-imported routes have `nhVrfName`) and renders only
  those, as `network P route-map DCI-AGG` plus `ip route P blackhole` in the VRF; `no
  network` withdraws cleanly. `TestWithdrawal` catches regressions.
- Own aggregates are marked (large community `<ASN>:0:1`, `DCI-AGG`) and kept out of the
  own partition's type-5 (`advertise … route-map DCI-ADV`); the VPN export filter deletes
  the mark, otherwise the remote gateways' `DCI-ADV` would drop the aggregate too.
- `bgp suppress-fib-pending` on the exits: FRR never announced the EVPN-imported anycast
  locator (two next hops) to the core. Not used anywhere.
- `run` also checks the gateway's health every 2 s (`internal/gateway/health.go`) and
  withdraws it like a drain while unhealthy. Remote SIDs count as broken only if *none* is
  reachable: one failed partition must not make every gateway withdraw.
  A network only counts once it has passed the checks (`settled`): a new one fails them
  for its first seconds on both gateways of a pair at once, which would withdraw the whole
  partition whenever a network (label) is added.
- Permit-only lists (per-VRF prefix lists, `DCI-RT`) number their entries by content
  (`stableSeqs`), never by position: a reconcile removes stale lines before adding the new
  ones, so renumbering would briefly drop other networks' routes when one is added.
- FRR 10.4.1 with `func-bits` > 16 encodes the SID function wrongly into the VPN route's
  transposed label (remote gateways encapsulate to a shifted SID; tested with 20). So SID
  functions stay 16 bits; API networks with larger VRF IDs (metal-stack: up to 131072)
  get hashed SIDs, assigned oldest network first. A changed `sid vpn per-vrf export` only
  takes effect after `no sid ...` (removals run first, so open-dci is fine).
- FRR 10.4.1 re-installs every VRF's End.DT46 route (delete, then add: not atomic) when
  the `segment-routing … locator … prefix` block is entered again, even unchanged. Under
  load (CI's 4 vCPUs) that left 10–35 ms without SIDs on every apply, and
  `TestLabelChanges` lost a ping now and then. The apply (`frr.Batch`) leaves the block
  out while it is in sync; `TestApplyKeepsSIDs` watches `ip monitor route` for it. Found
  with 10 ms pings under CPU load: at 200 ms and an idle CPU it never shows.
- A gateway withholds its locator until its EVPN sessions have sent End-of-RIB
  (`internal/gateway/ready.go`); `status` is unhealthy meanwhile. FRR resets a session
  that gets a new address family, so an apply that activates the VPN families on an
  established EVPN session (the first one) withholds the locator too (`resetsSessions`);
  otherwise the locator flapped ~2 s after the deploy and `TestLabelChanges` lost a
  ping. The readiness poll is debounced and ignores failed or empty answers: reconciling while `frr-reload.py`
  rewrites the config left the re-created tenant VRFs' EVPN-imported routes without a
  best path (`no best path`, version 0), black-holing traffic. The debounce makes it rare,
  but it still happens (forced: reload and `apply` at the same time, e2e
  `TestRecoversFromNoBestPath`). FRR never recovers by itself, and soft resets don't help
  (the paths are unchanged); `clear bgp vrf V prefix P` (IPv4) / `clear bgp vrf V ipv6
  unicast prefix P` (IPv6, the syntax differs!) re-runs the selection. `run` does that for
  every such prefix its health check finds (`recoverBestPaths`, metric
  `open_dci_bestpath_recoveries_total`).
  A fresh update is also valid but unselected for a moment, so a prefix only counts once
  it stays so for `stuckGrace` (2 s, `confirmStuck`); one reading made `TestAPI` flaky.
- In DCI-network mode the gateway's own encapsulated packets leave via `dci0` and come
  back *in* on `dci1` (the transport VRF's end) with the own loopback as source, and pass
  prerouting a second time with the VRF device (`vrf104100`) as iif. Rules on the own
  source (`own-*-spoofed`) must exempt both, or they drop all outbound traffic.
- An API network that the kernel or FRR already use for something else (names, VNI,
  table) used to fail every reconcile; `screen.go` sets such networks aside each `Plan`
  (`g.Config` is the screened config, `g.unscreened` the wanted one). Config-file
  networks aren't screened.
- `run` keeps its health withdrawal in memory and mirrors it in a `withdrawn` marker
  next to the state file, so `status`/`diff` (separate processes) don't report the
  withdrawn announcements as drift.
- Reconciles of several processes (`run` and a CLI `drain`/`undrain`/`apply`) overlapped
  and the second vtysh batch failed on already removed lines; `Reconcile` now holds an
  `flock` on `lock` next to the state file (`internal/gateway/lock.go`).
- `frr-reload.py` may exit 1 from its own second pass ("Refusing to remove a non-existent
  route") even though it worked.
- vtysh reports config errors on stdout (`% ...`), not always via the exit code;
  `frr.Vtysh` checks both.
- A veth without NAPI hands packets to the CPU's one backlog queue (as RPS does). Under a flood
  that queue also holds the gateway's already forwarded packets (DCI veth, output) and drops
  them, so `dcibench` polls its veths with pinned NAPI threads. A veth with GRO only uses NAPI
  while its *peer* has TSO off; otherwise it silently stays with the backlog of the *sending*
  CPU, which then does the forwarding. `dcibench` checks which CPUs processed the packets.
- FRR daemons' stdout doesn't reach `docker logs`; open-dci's and labnode's output does.
- Auto RTs with 4-byte ASNs use the low 16 bits of the ASN; import falls back to the VNI.
- containerlab needs SUID-root (it is on this machine; the agent has no sudo). Only touch
  `clab-open-dci-*` containers (others, e.g. `clab-srv6-dci-sonic-simple-*`, are unrelated).

## Conventions

- Lab configs are readable reference configs; keep them commented.
- Lab BGP sessions: unnumbered (`neighbor <if> interface`) wherever there is a direct link,
  and always `remote-as external`. Only the exits' ladder (loopback multihop) is numbered.
- New behaviour gets a unit test (config/render/parse) and, if it touches the data plane or
  FRR, an e2e test.
- The README stays short (logo, intro, "Why open-dci" with key properties and use cases,
  drawings, modes, links into the website and `docs/`). User documentation belongs on the
  website (`website/docs`), developer documentation in `docs/`; `lab/README.md` only says
  how to run the lab. Claims in "Why open-dci"
  (README and the website's landing page, `website/src/pages/index.tsx`) must be backed by
  tests or measurements.
- Keep `website/docs/configuration/` in sync with `internal/config`, and keep
  `website/docs/operation/`, `docs/internals.md`, `docs/lab.md`, `docs/lab-routing.md`, the
  golden files and the lab configs in sync.
