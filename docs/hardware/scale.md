# Measured scale

How many subscribers one box holds, how fast they come up, and what
each costs in memory, measured by
[tests/55-scale-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/55-scale-mlx5).
These are the only load figures osvbng publishes. They cover IPoE and
PPPoE, a CGNAT mapping a subscriber, PPPoE tunnelled to an L2TP LNS,
subscribers inside a VXLAN tunnel, DHCP relay and proxy, and DHCPv6
relayed or proxied from inside a PPPoE session, all with local
authentication and no subscriber traffic; nothing else has been load
tested (see [What is not tested](../project/testing.md#what-is-not-tested)).

## The setup

- One box under `deploy/box`'s compose file: the control plane, Redis
  and one user plane.
- The access port a Mellanox ConnectX-5 port through DPDK.
- The user plane on three CPUs: VPP's main thread and two workers.
- The product's defaults for every timer, punt rate and memory
  setting.
- BNG Blaster offering 1,000 subscriber setups a second.
- IPoE dual stack: DHCPv4, DHCPv6 IA_NA and IA_PD.
- PPPoE: CHAP, IPCP, IP6CP and DHCPv6 IA_PD.

A wave holds when every session comes up within the wave's window
and, after BNG Blaster releases them, every session is gone from the
dataplane within the stop window. The ramp stops at the first wave
that does not hold.

## Results

Each protocol alone, one wave after another:

| Subscribers | IPoE: time to full, setups a second | PPPoE: time to full, setups a second |
| --- | --- | --- |
| 5,000 | 10 s, 828 | 13 s, 478 |
| 10,000 | 17 s, 806 | 27 s, 378 |
| 20,000 | 29 s, 801 | 49 s, 500 |
| 50,000 | 67 s, 779 | 92 s, 533 |

Both together: 50,000 IPoE and 50,000 PPPoE subscribers, 100,000 in
all, came up at once in 171 s (788 a second) and were held. Every
session of every wave came up and was gone from the dataplane within
a minute of its release, except the 100,000, which took 129 s.

## Offered more than it handles

The same box with BNG Blaster offering 5,000 setups a second, up to
10,000 in setup at once, and releasing at 5,000 a second (measured
2026-12-10, the defaults of every setting, three consecutive runs of
the whole suite). The user plane has a fourth CPU here, which its
agent takes. A wave is full when the dataplane holds every session.

| Wave | Held by the dataplane after | Setups a second | Gone from the dataplane after the stop |
| --- | --- | --- | --- |
| IPoE 50,000 | 24 to 26 s | 2,390 to 2,560 | 14 to 16 s |
| PPPoE 50,000 | 41 to 51 s | 1,370 to 1,390 | 11 to 12 s |
| IPoE 50,000, a CGNAT mapping each | 27 to 31 s | 2,060 to 2,430 | 23 to 26 s |
| PPPoE 50,000, each tunnelled to one of four L2TP LNSs | 48 to 53 s | 700 to 760 | 16 to 22 s |
| IPoE and PPPoE inside a VXLAN tunnel, 50,000 | 32 to 38 s | 1,670 to 1,810 | 11 to 12 s |
| IPoE 50,000 relayed to a DHCP server, both families | 45 to 48 s | 980 to 1,000 | 36 to 78 s |
| IPoE and PPPoE together, 100,000 | 72 to 76 s | 1,620 to 1,780 | 21 to 24 s |

Every wave held in every run and no session flapped. The box takes
what it can handle and turns the rest away in order: the user plane's
punt policers and the control plane's queues drop messages that start
an exchange (DHCPDISCOVER, PADI) before the ones that continue one,
and those before the ones that end one, so no subscriber's release is
lost (see [User planes](../config/user-planes.md#punt-policers)).
Before that order existed the same IPoE wave took 182 s and left
14,893 sessions behind after the stop.

The NAT wave's subscribers each hold a mapping and one block of 256
ports. The relay wave's server is Kea with its leases in memory; a
relayed release is slower because the server's answer to a DHCPv6
Release gives way to the releases themselves and the client asks
again.

Three more waves against the same server, measured 2026-12-12, one to
three readings each and not the three whole runs of the table above:

| Wave | Held by the dataplane after | Setups a second | Gone from the dataplane after the stop |
| --- | --- | --- | --- |
| IPoE 50,000 proxied to a DHCP server, both families | 50 s | 960 | 16 s |
| PPPoE 50,000, DHCPv6 relayed to a DHCP server | 57 to 61 s | 1,070 to 1,110 | 11 s |
| PPPoE 50,000, DHCPv6 proxied to a DHCP server | 50 to 60 s | 1,110 to 1,130 | 11 to 12 s |

A PPPoE wave here is full when every subscriber also holds its
delegated prefix from the server. Each of the three was then held for
four minutes at 50,000. The proxied waves' client lease is 300 s, so
every subscriber renewed once in the hold; the box answered each
renewal itself and dropped none. A PPPoE client whose link goes down
sends no DHCPv6 Release and a relay does not send one for it, so its
prefix stays leased at the server until the lease runs out: size the
server's pools for subscribers that reconnect.

## Memory

| Process | Idle | 100,000 subscribers |
| --- | --- | --- |
| Control plane | 62 MB | 1.5 GB |
| User plane agent | 30 MB | 500 MB |
| VPP | 370 MB | 790 MB |

Per subscriber that is about 8 KB of control plane for IPoE and
15 KB for PPPoE, 5 KB of agent and 1 to 3 KB of VPP.

## What bounds it

The setup rate that reaches the control plane is bounded by the punt
policers of each user plane (`punt-policers`), and VPP's statistics
memory by `stats-size`. Both are settings of the user plane: see
[User planes](../config/user-planes.md). The figures above are with
their defaults. Past the policers a wave is bounded by the control
plane: about 2,300 IPoE and 1,300 PPPoE setups a second on this box.
A tunnelled PPPoE subscriber is bounded by the same PPPoE rate once
the tunnel profile's `receive-window` is 16, the default: at 4 the
same wave took 68 s ([L2TP](../config/l2tp.md)).

Do not poll `show bng_ipoe sessions` or `show bng_pppoe sessions` on a
loaded user plane: they print every session with VPP's workers
stopped, and beside 50,000 sessions that dropped frames at the access
port. `show bng_ipoe sessions summary` prints the count alone.

## Running it yourself

The suite runs by hand, never on a schedule, on a host with a
ConnectX port:

    make lab suite=55-scale-mlx5 \
      ROBOT_ARGS="-v waves:5000_10000_20000_50000 -v rate:1000"

The second table is `-v waves:50000 -v rate:5000 -v outstanding:10000`.

Each wave's figures are written to `scale-results.json` beside the
log.
