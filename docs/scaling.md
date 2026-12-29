# Scale limits and scaling bandwidth

The background to [Capabilities and limits](https://mwindower.github.io/open-dci/docs/introduction/capabilities) on the website.

## Scale and limits

Hard limits come from the design; everything else is bounded by the gateway's CPU, memory
and FRR, and has **not been measured yet** (the lab runs 2 tenants on 2 pairs; a scale test
is on the [roadmap](roadmap.md)).

| What | Limit | Where it comes from |
|---|---|---|
| Stitched networks (tenant VRFs) per gateway | 65535 by design; practically far less, untested | 16 function bits per locator give one End.DT46 SID per network (`networks[].sid`). Each network costs a VRF, a bridge and a VXLAN device, an FRR VRF with its own BGP instance, prefix-lists and route-maps. |
| Partitions (gateway pairs) | 65536 with the default `/32` block and 16 node bits | One locator (`/48`) per pair, shared by both gateways. |
| BGP sessions per gateway | 1 per exit it is attached to (the lab: 2) | Gateways only peer with their exits; the exits relay the VPN routes between the partitions (a ladder in the lab; mesh or route servers, see [Configuration](https://mwindower.github.io/open-dci/docs/getting-started/requirements)). A full mesh between gateways (`peers[].address`) is still possible. |
| VNIs | 24 bit | VXLAN. VNIs are local to a partition, so they don't add up. |
| VPN prefixes per peer | `maxPrefixes`, default 10000 per address family | Safety net; exceeding it tears the session down. With `aggregates`, a partition announces one route per range instead of one per machine. |
| Throughput | CPU-bound; about 0.2 Mpps per core in the default VRF, 0.12 in a DCI network ([older server CPU, 64 B, no NIC](throughput.md#results-one-server-without-its-nic)) | Encap and decap are done by the Linux kernel in software (no XDP, no offload); see [scaling bandwidth](#scaling-bandwidth) and the [benchmark](throughput.md). |
| Overhead per packet | +64 B (IPv6 header 40 B + SRH with one segment 24 B), +50 B more in a DCI network | Every hop must fit tenant MTU + overhead; open-dci validates and raises the DCI devices. |
| Reconcile | every 10 s (`run -i`) | Each run reads the whole FRR running-config; its cost grows with the number of networks. |

## Scaling bandwidth

Every packet between two partitions crosses one gateway in each partition. On a gateway it
arrives as VXLAN from the fabric and leaves as SRv6 (or the reverse), so its uplinks carry
its share **twice**: N Gbit/s of stitched traffic through a gateway need about 2N Gbit/s of
uplink capacity. Exits and core carry it once per direction, plus 64 B per packet (SRv6) and
50 B more inside a DCI network.

Ways to add bandwidth, from the cheapest:

1. **Bigger gateways.** Faster NICs and more cores. This only helps if the NIC spreads the
   traffic over the cores, which is not a given for SRv6: see
   [below](#one-gateway-spreading-the-load-over-its-cores).
2. **Both gateways of a pair are active.** With the anycast locator, the leaves spread
   tenant traffic over both gateways' VTEPs, and the exits spread SRv6 traffic to the
   locator over both gateways (ECMP). A pair carries about twice one gateway, and the
   survivor all of it after a failure.
3. **Dual attachment.** Each gateway uses both uplinks, to two different exits, for the
   fabric, the transport and the VPN routes (ECMP in both directions). That doubles its
   uplink capacity and survives the loss of a link or a whole exit (the lab does this).
4. **More gateways per locator.** Nothing in open-dci limits an anycast group to two:
   N gateways with the same `locator`, `networks` and ASN give N-way ECMP. The limit is the
   ECMP width of leaves and exits (`maximum-paths`). Tested with 2.
5. **Shard the tenants.** Several independent gateway groups per partition, each with its
   own locator, each stitching a subset of the networks. Capacity and blast radius are then
   per group; the groups don't need to know each other, the exits relay all of them.

What all of these need is **flow entropy**: ECMP hashes per flow, and all traffic between
two gateways has the same outer addresses (loopback → SID). open-dci therefore sets
`net.ipv6.seg6_flowlabel=1`, so the outer IPv6 flow label is derived from the inner flow.
Exits and core must include the IPv6 flow label in their ECMP hash (Linux does; check the
switches' hash settings). Without it, everything between two gateways takes one path. A
single flow is never split: it is limited by one path and one core.

### One gateway: spreading the load over its cores

Inside a gateway the NIC decides which core handles a packet: it hashes header fields to pick
a receive queue (RSS), and each queue belongs to a core. The two directions differ:

- **From the fabric (VXLAN)** this works with any multi-queue NIC that hashes UDP ports: the
  VTEPs put the inner flow into the UDP source port. (Some drivers hash only the addresses
  for UDP by default; `ethtool -N <dev> rx-flow-hash udp4 sdfn` changes that.) In a DCI
  network the SRv6 packets arrive in VXLAN too, so the same holds, provided the exit derives the source port
  from the SRv6 packet's flow label or inner headers.
- **From the transport (SRv6, default VRF mode)** the outer addresses are the remote gateway's
  loopback and the tenant's SID, and there are no ports. The flows only differ in the IPv6
  flow label and in the inner headers behind the SRH. A NIC that hashes neither puts all
  traffic from one remote gateway to one tenant on **one queue, so one core**, however many
  the gateway has.

Whether a NIC uses the flow label depends on the NIC, its driver and the kernel. Recent
kernels can ask for it (`ethtool -N <dev> rx-flow-hash <type> ...` with the field `l`), where the driver
implements it. Don't assume it; measure it with the [benchmark](throughput.md)
(`-tenants 1 -dir decap -flow-label true,false`).

If the NIC can't do it, receive packet steering (RPS,
`/sys/class/net/<dev>/queues/rx-*/rps_cpus`) lets the kernel spread the packets after
reception. It computes the hash in software, from the flow label or the inner headers. The core serving the
queue still touches every packet, so RPS raises the limit but doesn't remove it. open-dci doesn't
configure RSS or RPS; both belong to the base system.

Recommendation:

1. Prefer RSS: if the NIC spreads the SRv6 packets over its queues, RPS only adds work.
2. Otherwise use RPS on the uplinks, starting with 4 physical cores next to the receiving
   one, on the NIC's NUMA node. The value is a hexadecimal CPU mask, e.g. for CPUs 4–7:

   ```sh
   for q in /sys/class/net/<uplink>/queues/rx-*/rps_cpus; do echo f0 > $q; done
   ```

   It doesn't survive a reboot; make it part of the base system's configuration.
3. Measure before planning with a number. On a server's CPU, without a NIC, RPS scaled
   about linearly up to 4 cores ([results](throughput.md#results-one-server-without-its-nic));
   on a [laptop](throughput.md#results-rps-on-a-laptop) in the default VRF, 8 hardly forwarded
   more than 4.
4. In a DCI network, leave headroom: with RPS, overload makes the throughput drop well below
   the loss-free rate.

A single flow stays on one core either way.

None of this is measured with a real NIC yet. The [benchmark](throughput.md) reports packets per
second, per core, and how the packets spread over the cores.
