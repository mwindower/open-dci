# Throughput benchmark

How many packets per second a gateway forwards, and over how many CPUs its traffic
spreads. `dcibench` (`lab/cmd/dcibench`) measures it, between two servers or, as a check of
the tool, on one machine.

There are [results for a server's CPU](#results-one-server-without-its-nic), but **none with a
real NIC yet**.

## What is measured

The device under test (DUT) is a gateway's kernel data path without a routing daemon, in a network
namespace of its own:

- open-dci's own code provisions the tenant VRFs, the ingress filter, the sysctls and, in
  DCI network mode, the veth. The base config's DCI network comes from the lab's node setup.
- The routes the routing daemon would install are static, `-routes zebra-rs` (nexthop objects
  and groups, the default on this branch) or `-routes frr` (next hops in the routes): the encapsulation routes (`encap seg6 mode
  encap`, one segment), the End.DT46 SIDs, the type-5 routes with their neighbour and FDB
  entries, and the SRv6 source address. They were compared with those of the lab's
  gw-a1 and gw-b1. Differences: the two ECMP next hops (`-paths`) are on one port instead of
  two uplinks, and there is one route per direction and tenant. The results below, except
  [FRR's and zebra-rs's routes](#results-frrs-and-zebra-rss-routes), are with FRR's routes and one path.

The generator plays the leaf and the remote gateway over **one** port, as a gateway's
uplink carries both sides:

| Direction | Into the DUT | Out of the DUT |
|---|---|---|
| `encap` | VXLAN with the tenant's VNI | SRv6 to the remote SID |
| `decap` | SRv6 to the own SID | VXLAN with the tenant's VNI |
| `both` | half of each | |

In DCI network mode the SRv6 side is in VXLAN (VNI 104100) as well. Before measuring, one
packet per tenant and direction must come back correctly forwarded: the same tenant packet,
the right tenant, SID, VNI and source.

Not covered: BGP and its load, IPv6 tenants, TCP (so nothing about segmentation offloads),
large routing tables, failover ([failure measurements](performance.md)).

## Two servers

Both need root and a dedicated port, wired to each other directly or through a switch.
`dcibench` refuses ports that have an address or belong to a bridge or bond. Use the NIC,
its driver and the kernel you plan for production; the generator should have at least as many
cores as the DUT.

```sh
make bench-build           # lab/bin/dcibench, a static binary: copy it to both servers

# on the DUT; 192.0.2.1 is its management address
dcibench dut -dev eth1 -peer-mac <MAC of the generator's port> -vrfs 16 -listen 192.0.2.1:9480

# on the generator
dcibench gen -dev eth1 -dut 192.0.2.1:9480 -loss 0.1 -csv default.csv
```

Repeat it with `dut -mode dci`. The DUT's port moves into the namespace while `dut`
runs and comes back when it ends, down and without configuration. The counters on
`-listen` are read-only and have no authentication: use a management network. The generator
drops everything its port receives while it runs.

What to vary:

| Question | How |
|---|---|
| Packets per second and core | `-size 64`; on the DUT, limit the NIC to one queue (`ethtool -L eth1 combined 1`), then raise it |
| Bandwidth | `-size 1400` or `8900` |
| Does one tenant use all cores? | `-tenants 1 -dir decap`, see below |
| Does the NIC hash on the flow label? | `-tenants 1 -dir decap -flow-label true,false` |
| Cost of many VRFs | `dut -vrfs 1000`, `gen -tenants 1,1000` |

## Reading the results

| Column | Meaning |
|---|---|
| rate | `max`: offered as fast as the generator can. `no-loss` (with `-loss`): the highest rate that loses at most that percentage, the number to plan with |
| forwarded | packets that left the DUT, by its port's counter |
| busy cores | sum over all CPUs of the DUT, everything but idle |
| CPUs used | CPUs with at least 5 % of the busiest one's packets |
| hottest CPU | the busiest CPU's share of the packets |

**The hottest CPU limits the gateway.** With 16 receive queues it should have a little more
than 1/16 of the packets. If `decap` with one tenant shows one CPU with 100 %, the NIC puts
all SRv6 traffic of a gateway pair and tenant on one queue, and more cores don't help
([why](scaling.md#one-gateway-spreading-the-load-over-its-cores)).

If nothing is lost at `max`, the generator was the limit and the DUT can do more.

## One machine

```sh
make bench-local                                # both modes, about a minute
make bench-local BENCH_ARGS="-dir decap -rps-cpus 4-7 -flow-label true,false"
```

This runs both sides in a container without network, connected by a veth pair. The veth is polled by one
kernel thread pinned to one CPU (`-dut-cpu`, default: the last), like a NIC with one queue.
(By default the sending CPUs would do the DUT's work. `dcibench` reports an error if they do.)

It measures the kernel's data path on that machine's CPU, and compares modes, kernels or core
counts. It says **nothing about the NIC**: there is no driver and no receive hashing. Other
load, power profile and SMT siblings change the result, so use an idle machine. On a server
image where `/tmp` or Docker get in the way, run the binary in a network namespace of its
own: `unshare -n -m sh -c 'mount -t sysfs sysfs /sys && ./dcibench local'`.

## Results: one server, without its NIC

`dcibench local` on two identical servers with different kernels, December 2026:

- Xeon D-2141I (8 cores, 16 threads, 2.2 GHz, turbo up to 3 GHz), CPU vulnerability
  mitigations on (PTI, IBRS)
- kernel 7.3.9 (governor `performance`) and 6.12 (Debian 13, `schedutil`)
- 64 B, one tenant of 16, 1024 flows, with the cheaper ingress filter of
  [#18](https://github.com/mwindower/open-dci/pull/18)
- one core receives everything (`-dut-cpu 7`), RPS spreads the packets over 2 or 4 other
  physical cores (`-rps-cpus 5-6`, `3-6`), two more send (`-cpus 1,2,9,10`)

The highest rate with at most 0.1 % loss (`-loss 0.1`), in Mpps, encap / decap:

| Mode | Forwarding cores | Kernel 7.3.9 | Kernel 6.12 |
|---|---|---|---|
| default VRF | 1, no RPS | 0.20 / 0.20 | 0.23 / 0.23 |
| | 2, and one receiving | 0.43 / 0.41 | 0.52 / 0.50 |
| | 4, and one receiving | 0.93–0.94 / 0.80–0.81 | 1.03–1.04 / 0.94–0.95 |
| DCI network | 1, no RPS | 0.12 / 0.12 | 0.14 / 0.13 |
| | 2, and one receiving | 0.25 / 0.24 | 0.27 / 0.27 |
| | 4, and one receiving | 0.49 / 0.45 | 0.54 / 0.54 |

What follows:

- **RPS scales about linearly up to 4 cores**, the most these servers have room for next to
  the generator. About 1 Mpps in the default VRF takes 5 of the 8 cores, without any headroom.
- **A DCI network costs 40 to 50 % of the throughput**: each packet passes the stack
  more often (the veth, the DCI network's VXLAN).
- **Overload with RPS hurts in a DCI network.** Offered three to seven times the loss-free
  rate, it forwards much less than that rate: with 2 cores 0.10 instead of 0.25 Mpps (kernel 7.3.9), with 4 cores
  0.31 instead of 0.49. Probably because new packets and those coming back through the veth
  share the CPUs' backlog queues, so that packets are dropped after most of the work is done. In the default VRF the
  rate stays about the same under overload.

The two kernels differ in more than their version (configuration, governor), so the
difference between the columns can't be attributed to one of them.

## Results: RPS on a laptop

Newer and faster cores than the servers', and enough of them for 8 to forward. December 2026,
kernel 7.3.9, on mains power in performance mode, otherwise idle; 64 B, one tenant of 16,
1024 flows. One slow core (3.3 GHz) receives everything (`-dut-cpu 23`), RPS spreads the packets
over 2, 4 or 8 slow cores (`-rps-cpus 4-5`, `4-7`, `4-11`), and the fast cores send
(`-cpus 1-3,13-15`).

Forwarded while the generator offers as much as it can (rate `max`), in Mpps, lowest and
highest of three rounds:

| Mode | Forwarding cores | encap | decap |
|---|---|---|---|
| default VRF | 1, no RPS | 0.44–0.46 | 0.44–0.45 |
| | 2, and one receiving | 1.02–1.04 | 0.94–1.03 |
| | 4, and one receiving | 2.19–2.32 | 1.88–2.01 |
| | 8, and one receiving | 2.01–2.19 | 2.09–2.14 |
| DCI network | 1, no RPS | 0.29–0.31 | 0.29–0.30 |
| | 2, and one receiving | 0.33–0.35 | 0.35 |
| | 4, and one receiving | 0.92–0.95 | 0.93–0.99 |
| | 8, and one receiving | 1.86–2.00 | 1.87–1.96 |

These are peaks under overload (45 to 96 % of the offered packets were lost), **not rates to
plan with**.

- **In the default VRF, more than 4 cores hardly help**: the receiving core is probably the
  limit then, at about 2 Mpps.
- **In a DCI network, 8 cores forward twice as much as 4** under overload, because overload
  costs it so much with fewer cores (see the servers above).

The loss-free search (`-loss 0.1`, one per line) is less reliable here than on the servers.
A veth's receive ring only holds 256 packets, so any short pause of the receiving thread
loses some and sends the search too low. A rate it reports did pass for two seconds, so
read these as lower bounds, in Mpps, encap / decap:

| Forwarding cores | default VRF | DCI network |
|---|---|---|
| 1, no RPS | 0.49 / 0.46 | 0.33 / 0.24 |
| 4, and one receiving | 1.94 / 0.28 (too low, see above) | 0.99 / 0.95 |

## Results: FRR's and zebra-rs's routes

Does it matter for forwarding which daemon installed the routes? Same laptop and settings as
above, default VRF, 64 B, one tenant of 16, 1024 flows, 2 s per measurement. Highest rate under
overload (`max`), in Mpps, lowest and highest of three rounds (FRR with two paths: six); the
variants took turns.

| Routes | Paths | 1 core, encap | 1 core, decap | 4 cores (RPS), encap | 4 cores (RPS), decap |
|---|---|---|---|---|---|
| FRR | 1 | 0.41–0.42 | 0.43–0.46 | 1.93–1.95 | 2.05–2.06 |
| FRR | 2 | 0.39–0.42 | 0.41–0.45 | 1.85–1.90 | 1.98–2.08 |
| zebra-rs | 1 | 0.41–0.43 | 0.42–0.45 | 1.91–1.92 | 1.98–2.01 |
| zebra-rs | 2 | 0.41 | 0.42–0.44 | 1.81–1.87 | 1.98–1.99 |

**No practical difference.** With the same number of paths, the medians are within 4 %, about as much as the
rounds of one variant differ. ECMP costs up to about 4 % of the encapsulation rate, with either
daemon. The rates are a few percent below the older ones above, with FRR's routes as well.
