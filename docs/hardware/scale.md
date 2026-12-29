# Measured scale

Every run behind the subscriber figures of the
[HPE DL360 Gen10](results/hpe-dl360-gen10.md), and how to take your own.
They are that box's, not what osvbng can do on a better one.

How many subscribers one box holds, how fast they come up, and what
each costs in memory, measured by
[tests/55-scale-mlx5](https://github.com/veesix-networks/osvbng/tree/main/tests/55-scale-mlx5).
They cover IPoE and
PPPoE, a CGNAT mapping a subscriber, PPPoE tunnelled to an L2TP LNS,
subscribers inside a VXLAN tunnel, DHCP relay and proxy, and DHCPv6
relayed or proxied from inside a PPPoE session, calls arriving from
L2TP LACs, the same waves with RADIUS and accounting, and a population
held for two hours under churn, all with no subscriber traffic unless
a section says so; nothing else has been load tested (see [What is not tested](../project/testing.md#what-is-not-tested)).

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

## With RADIUS and accounting

The same waves with every subscriber authenticated and accounted
through FreeRADIUS, measured 2026-12-14 on a lab node with BNG Blaster
offering 5,000 setups a second, one run. A wave holds here only when
the server logged one Start and one Stop for every subscriber.

| Wave | Held by the dataplane after | Setups a second | Gone from the dataplane after the stop |
| --- | --- | --- | --- |
| IPoE 50,000 | 17 s | 3,570 | 15 s |
| PPPoE 50,000 | 31 s | 1,660 | 11 s |
| IPoE 50,000, a CGNAT mapping each | 17 s | 3,790 | 13 s |
| PPPoE 50,000, each tunnelled to one of four L2TP LNSs | 40 s | 830 | 22 s |
| IPoE and PPPoE inside a VXLAN tunnel, 50,000 | 23 s | 2,570 | 10 s |
| IPoE 50,000 relayed to a DHCP server, both families | 36 s | 1,170 | 15 s |
| IPoE 50,000 proxied to a DHCP server, both families | 39 s | 1,120 | 15 s |
| PPPoE 50,000, DHCPv6 relayed to a DHCP server | 50 s | 1,330 | 12 s |
| PPPoE 50,000, DHCPv6 proxied to a DHCP server | 47 s | 1,320 | 10 s |
| IPoE and PPPoE together, 100,000 | 50 s | 2,530 | 25 s |

Every wave held. Across a whole run and twenty minutes of churn after
it the server logged 1.6 million records with no Start or Stop
missing. About 0.3 percent of the tunnelled wave's sessions, the
ones the LNS side ended, drew a second Stop a millisecond after the
first; that is fixed, and the wave logs 50,000 Stops for 50,000
Starts.

## As an L2TP LNS

BNG Blaster 1.0.0 as four LACs behind the core, one tunnel each to a
tunnel group, every call a PPP subscriber authenticated by CHAP with
an IPv4 address from the pool, local authentication, measured
2026-12-14, one run. The calls arrive on the uplink, not the access
port.

| Calls | Up after | Calls a second |
| --- | --- | --- |
| 20,000 | 73 s | 348 |
| 50,000 | 126 s | 450 |

The 50,000 row is of 2026-12-29, one run, with the LNS acknowledging
a full receive window at once. Until then it acknowledged a window of
ICCNs only after 100 ms, which held a LAC to one window every 100 ms
a tunnel: the same wave on the same day without the change came up in
150 s, 384 a second. The 20,000 row is of 2026-12-14.

Every wave held and no frame was shed. The LACs start LCP when their
ICCN is acknowledged, as a subscriber behind a real LAC answers the
LNS's Configure-Request. Told to start it with the ICCN, BNG Blaster
sends the subscriber's first Configure-Request before any LNS can
hold the session; it is dropped, each call waits the tester's five
second retry, and the same waves come up at about 140 a second.

Before 2026-12-14 the box itself cost every LNS call three seconds:
its first Configure-Request left the control plane before the user
plane had applied the session and was refused, so the link opened on
PPP's Restart timer. The user plane now holds that frame until the
session is applied, and 20,000 calls that took 136 s take 73 s. About
a second of what remains in each call is the tester's own wait after
the acknowledgement.

When the LACs stop, BNG Blaster exits before its tunnel teardown is
delivered at these counts and the box ends the calls on its own
keepalive, about two and a half minutes later; 200 calls stopped the
same way were gone in under ten seconds.

## Held under churn

20,000 subscribers, half IPoE and half PPPoE, held for two hours while
BNG Blaster's monkey testing ended and restarted their sessions at
random: a PPPoE session cleared, ended with and without a PADT, sent
an LCP Terminate-Request, its IPCP and IP6CP closed and opened apart;
an IPoE session cleared, its DHCPv4 and DHCPv6 released and restarted
apart; and every five minutes the whole IPoE half reconnected at
once. Measured 2026-12-14, local authentication, one run of two hours
and shorter ones beside it.

- 1,690,975 session flaps in the two hours, about 235 a second.
- No program restarted and the control plane shed no frame.
- Memory was flat throughout: the control plane between 540 and
  561 MB, the user plane's agent 115 to 133 MB, VPP 520 MB, the
  journal 150 to 168 MB.
- The same 20,000 subscribers after the two hours cost the control
  plane 37 MB more than before them, VPP 2 MB more and the agent
  nothing.
- Afterwards every PPPoE session was back, the control plane and the
  dataplane held the same sessions, and the whole population came up
  again when started.

Twenty minutes of the same with one packet a second each way in each
family on every session, and forty-five minutes with RADIUS and
accounting, read the same: flat memory, 22 MB and 33 MB more on the
control plane for the same population.

Two things these runs showed that are not the box failing. Stopping
all 20,000 subscribers in the same instant sent 10,000 DHCP releases
in one burst, five times the punt policers' burst, so about half the
IPoE sessions stayed until their leases ran out: the policer as it is
set, and a burst no access network makes. And with RADIUS, IPoE
sessions were still established two minutes after the subscribers
stopped, two to six of the 20,000 at first. That was the test too,
shown by a capture and the user plane's counters: the reconnect of
the IPoE half was 10,000 releases in one second, the policers policed
about 4,600 of them, each of those sessions stayed for its client's
next DISCOVER to take over, and the stop came before every client was
back. The box punted every release it received at the rated stop. The
case now reconnects the IPoE half a tenth at a time and waits for it.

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

Showing the whole subscriber list reads every row before it prints the
first. With 50,000 IPoE subscribers online `osvbng show subscribers`
took 12.5 s and 20 CPU seconds of the control plane, and 17.5 s with
CGNAT on. Name the subscriber wanted instead.

Do not poll `show bng_ipoe sessions` or `show bng_pppoe sessions` on a
loaded user plane: they print every session with VPP's workers
stopped, and beside 50,000 sessions that dropped frames at the access
port. `show bng_ipoe sessions summary` prints the count alone.

## Running it yourself

The suite needs a host with a ConnectX port:

    make lab suite=55-scale-mlx5

That is the second table, 50,000 of each protocol offered at 5,000 a
second, which the release cycle runs before a minor or a major
release. The first table looks for the ceiling:

    make lab suite=55-scale-mlx5 \
      ROBOT_ARGS="-v waves:5000_10000_20000_50000 -v rate:1000 -v outstanding:800"

`-v aaa:radius` adds RADIUS and accounting. The soak is asked for by
name, `-v soak-minutes:120 -v soak:20000`, and is skipped otherwise.

Each wave's figures are written to `scale-results.json` beside the
log.
