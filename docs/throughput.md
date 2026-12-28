# Throughput benchmark

How many packets per second a gateway forwards, and over how many CPUs its traffic
spreads. `dcibench` (`lab/cmd/dcibench`) measures it, between two servers or, as a check of
the tool, on one machine.

**There is no result from server hardware yet.** Until there is one, [scaling](scaling.md)
only holds what follows from the design.

## What is measured

The device under test (DUT) is a gateway's kernel data path without FRR, in a network
namespace of its own:

- open-dci's own code provisions the tenant VRFs, the ingress filter, the sysctls and, in
  DCI network mode, the veth. The base config's DCI network comes from the lab's node setup.
- The routes FRR would install are static: the encapsulation routes (`encap seg6 mode
  encap`, one segment), the End.DT46 SIDs, the type-5 routes with their neighbour and FDB
  entries, and the SRv6 source address. They were compared with those of the lab's
  gw-a1 and gw-b1. Differences: one uplink instead of ECMP over two, and one route per
  direction and tenant.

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

It checks that the tool and the data path work, and compares modes or kernels on the same
machine. It says **nothing about a server**: there is no NIC, no driver and no receive hashing,
and other load, power profile and SMT siblings change the result. Use an idle machine
on mains power.

### Example: RPS on a laptop

Default VRF mode, 64 B, one tenant, 1024 flows, kernel 7.3.9. One slow core (3.3 GHz)
receives everything (`-dut-cpu 23`) and RPS spreads the packets over 2, 4 or 8 slow
cores (`-rps-cpus 4-5`, `4-7`, `4-11`); the fast cores send (`-cpus 1-3,13-15`). Forwarded while the
generator offers as much as it can (rate `max`), lowest and highest run, measured with the
cheaper ingress filter of [#18](https://github.com/mwindower/open-dci/pull/18):

| Forwarding cores | encap | decap | Runs |
|---|---|---|---|
| 1, no RPS | 0.38–0.42 Mpps | 0.41–0.44 Mpps | 6 |
| 2, and one receiving | 0.90–0.91 Mpps | 0.89–0.94 Mpps | 2 |
| 4, and one receiving | 1.63–2.01 Mpps | 1.45–1.76 Mpps, one outlier of 0.50 | 6 |
| 8, and one receiving | 1.81–1.99 Mpps | 1.75–1.94 Mpps | 6 |

RPS scales up to about 4 cores. Beyond that, the receiving core is probably the limit (at about
2 Mpps here): most of the lost packets never got past its receive ring.

These are peaks under overload, **not rates to plan with**: with RPS, about half to three
quarters of the offered packets were lost. A loss-free rate (`-loss 0.1`) could not be determined this way: two rounds of the
same search differed by up to a factor of four (4 cores: 0.42 and 1.29 Mpps encap). A
veth's receive ring only holds 256 packets, so any short pause of the receiving thread
loses some, and one such pause sends the search in the wrong direction. That needs
two servers.
