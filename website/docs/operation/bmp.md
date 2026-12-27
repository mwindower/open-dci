# BGP routes (BMP)

With the BGP Monitoring Protocol (BMP, RFC 7854), FRR streams its BGP routes to a monitoring
station such as OpenBMP, GoBMP or pmacct: which routes each exit sent, which were
selected, and every withdrawal, as it happens. For the state of the gateway itself, see
[Metrics](metrics.md) and [OpenTelemetry](opentelemetry.md).

BMP is a feature of FRR. It belongs to the gateway's **base configuration**: open-dci neither
adds nor removes it.

## Enable it

Load FRR's module in `/etc/frr/daemons`:

```sh
bgpd_options="   -A 127.0.0.1 -M bmp"
```

This needs a restart of FRR, which interrupts the gateway: [drain](maintenance.md) it first.
Then add the station to the default BGP instance in `frr.conf`:

```
router bgp 4200000016
 bmp targets station
  bmp monitor ipv4 vpn post-policy
  bmp monitor ipv4 vpn loc-rib
  bmp monitor ipv6 vpn post-policy
  bmp monitor ipv6 vpn loc-rib
  bmp monitor l2vpn evpn post-policy
  bmp monitor l2vpn evpn loc-rib
  bmp connect 10.1.0.20 port 5000 min-retry 1000 max-retry 5000
 exit
```

`show bmp` shows the session and what was sent.

## What you get

| Table | Contents |
|---|---|
| `post-policy` | the routes accepted from each exit, after the inbound filters |
| `loc-rib` | the selected routes, including the gateway's own |
| `pre-policy` | the routes as each exit sent them, including those the filters drop. It stays empty unless the neighbour also has `soft-reconfiguration inbound` in that address family, which costs memory. |

- `ipv4 vpn` and `ipv6 vpn` are the routes between the partitions. The route distinguisher
  (`<router-id>:<sid>` by default) tells the gateway and the network.
- `l2vpn evpn` are the routes of the own fabric.
- The routes inside the tenant VRFs aren't reported: these targets only cover the default
  BGP instance.

## Security

BMP is neither encrypted nor authenticated, and it reveals every tenant's prefixes. Send it
only over a management network.

Tested with FRR 10.4.1 in the [lab](../getting-started/try-the-lab.md), also with a station
that hangs: the gateway keeps working and the station catches up afterwards.
