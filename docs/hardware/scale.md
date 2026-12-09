# Measured scale

How many subscribers one box holds, how fast they come up, and what
each costs in memory, measured by
[tests/55-scale-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/55-scale-mlx5).
These are the only load figures osvbng publishes. They cover IPoE and
PPPoE with local authentication; nothing else has been load tested
(see [What is not tested](../project/testing.md#what-is-not-tested)).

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
2026-12-09, the defaults of every setting):

| Wave | Time to full | Setups a second | Gone from the dataplane after the stop |
| --- | --- | --- | --- |
| IPoE 50,000 | 67 s | 1,022 | 24 s |
| PPPoE 50,000 | 57 s | 1,131 | 27 s |
| IPoE and PPPoE together, 100,000 | 56 s | 2,022 | 33 s |

Every wave held and no session flapped. The box takes what it can
handle and turns the rest away in order: the user plane's punt
policers dropped messages that start an exchange (DHCPDISCOVER, PADI)
and passed the ones that continue or end one, so no subscriber's
release was lost (see [User planes](../config/user-planes.md#punt-policers)).
Before that order existed the same IPoE wave took 182 s and left
14,893 sessions behind after the stop.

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
their defaults. Past the policers, a single protocol's setup rate is
bounded by how fast the user plane installs sessions, about 1,000 a
second on this box.

Do not poll `show bng_ipoe sessions` or `show bng_pppoe sessions` on a
loaded user plane: they print every session with VPP's workers
stopped, and beside 50,000 sessions that dropped frames at the access
port. `show bng_ipoe sessions summary` prints the count alone.

## Running it yourself

The suite runs by hand, never on a schedule, on a host with a
ConnectX port:

    make lab suite=55-scale-mlx5 \
      ROBOT_ARGS="-v waves:5000_10000_20000_50000 -v rate:1000"

Each wave's figures are written to `scale-results.json` beside the
log.
