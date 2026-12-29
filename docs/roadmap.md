# Roadmap

| Phase | Content | Status |
|---|---|---|
| 0 / 0b | Feasibility: [standalone](phase0-findings.md), [metal-stack firewall + DCI network](phase0b-findings.md) (the firewall placement was dropped later) | done |
| 1 | Tool MVP: config, validation, kernel, FRR render/diff/apply/reconcile, status, golden + e2e tests | done |
| 1.1 | Default-VRF transport, lab in CI, releases (binaries, image, systemd unit) | done |
| 2 | Robustness: type-5 routes without the VPN's extended communities (no DCI RT in the fabrics), site of origin (`gateway.siteOfOrigin`) kept out of the VPN, RT/RD/SoO local-part widths validated per admin type, default RD `<routerID>:<sid>` | done |
| 2.5 | Failure detection: BFD on the gateway's, exit's, spine's and core's sessions (base configs, [measured](performance.md)), locator withheld until End-of-RIB and withdrawn while unhealthy | done |
| 3 | Operations: Prometheus metrics and health endpoint (`run --listen`) | done |
| 3.1 | OpenTelemetry export (OTLP/HTTP) of metrics and events from open-dci; dci-controller and traces not yet | done |
| 3.2 | BMP from the gateways' FRR (base config): documented and tested in the lab | done |
| 3.1 | Multi-site config ([Adding partitions and networks](https://mwindower.github.io/open-dci/docs/operation/adding-partitions-and-networks)): shared inventory file, VPN route reflectors with `bgp listen range` | |
| 2.2 | Redundant gateway pairs: anycast locator, unique loopbacks, pinned SIDs (`networks[].sid`), failover tests | done |
| 2.3 | SRv6 domain edge: gateway ingress filter (nftables), exit edge ACLs in the lab, no fall-through in tenant VRFs, forged-packet tests | done |
| 2.4 | No full mesh: gateways peer only with their exit (`peers[].interface`), the exits relay the VPN routes | done |
| 2.1 | Safety net: per-network prefix allowlists (`prefixes`), inbound route-target filter and `maxPrefixes` per peer | done |
| 3.2 | Dedicated gateways: provisioned tenant L3VNIs (`networks[].vni`), lab gateways at the exits; the firewall placement removed | done |
| 3.3 | Scale test for dedicated gateways: number of provisioned VRFs, packets per second. The [benchmark](throughput.md) for the data path exists, with results for a server's CPU; results with a real NIC and the control plane's scale are open | |
| 4 | metal-stack integration, step 1: networks from metal-apiserver (labelled networks, RTs derived from project and label value, label changes without interruption), no new metal-stack entities; fake API in the lab | done |
| 4.0.1 | Gateway API (gRPC: networks per owner, persisted) and `dci-controller`, which reconciles metal-apiserver with all gateways; open-dci itself without metal-stack code | done |
| 4.1 | metal-stack integration, step 2: a network stitch entity, `dci-controller` and gateway role ([proposal](metal-stack-proposal.md)) | |

## Keeping the locations in sync

These options build on each other; the second and the networks of the third are implemented:

1. **One shared inventory file.** It is identical on every gateway and distributed via
   GitOps or configuration management. It contains the gateways
   (`{name, locator, asn, partition}`) and the stitched networks
   (`{name, routeTarget?, members: {gateway: vrf}}`). Each gateway finds its own entry (by a
   flag, or by the discovered ASN, router-id or loopback) and derives the rest:
   - with `address` peers: the gateways that share at least one stitched network with it
   - its `networks`, and RTs computed from the names
   - checks that locators and RTs are unique across all gateways

   Adding a partition becomes a single change in one file.
2. **No full mesh** (implemented): gateways peer only with their exit (`peers[].interface`),
   and the exits relay the VPN routes, in the lab in a ladder. Among many exits, two route
   servers (accepting every exit with `bgp listen range`) could replace the ladder, so a
   new partition's exits need no change on the others.
3. **Config from metal-apiserver** (Phase 4). The networks are implemented:
   [dci-controller](https://mwindower.github.io/open-dci/docs/metal-stack/controller) reads the private networks
   (project, partition, VRF ID, labels) from metal-apiserver and sets every gateway its
   partition's networks through the gateway API; labelled networks become stitched
   networks, and their VRF IDs the gateways' `vni`s. The rest of the config (gateway,
   transport, peers) is still a file per gateway.

   Still open: a stitch entity of its own (across projects, with quotas and permissions)
   and generating the rest of the config. A proposal: [Integration proposal](metal-stack-proposal.md).
