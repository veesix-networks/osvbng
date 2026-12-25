# Qualify a server and its cards

One command says what a server and its network cards do for an osvbng user
plane, and what is wrong with them. It is made to be run on hardware you
have for a day: each part runs by itself and saves its result as it ends.

## What you need

- Two machines with Debian 13 and the same cards in the same slots, wired to
  each other port to port: the first port to the first, the second to the
  second. One runs the user plane, the other sends.
- This repository on the first, with the images built
  (`tests/build-images.sh`), and `ssh peer` from it to the second without a
  password. `sudo` on both without one too.
- `ethtool` and `lspci` on both.

**It takes ports away from the kernel while it runs, and gives them back.**
It never touches a port that has an address or belongs to a bond or bridge.
Read `rig.json` before the first run all the same.

## Run it

```
tests/hw/qualify.py find          # looks at both machines, writes rig.json
tests/hw/qualify.py run           # everything
tests/hw/qualify.py run links     # one part
```

The report is `qualify/report.md`, and is written again after each part.

| Part | What it answers |
| --- | --- |
| `machine` | CPU, memory, slots and hugepages, and what an earlier program left behind |
| `links` | Whether each cable, its optics, its speed and its wiring are sound |
| `spread` | Which worker each kind of traffic reaches, on each card |
| `functions` | How many receive queues a virtual function has, and what reaches them |
| `sizes` | Whether packets of every size up to 9000 octets leave whole, each compared octet by octet |
| `fragments` | Packets that come in two: in order, the wrong way round, with one missing. A tunnel's are put together, a subscriber's pass |
| `order` | Whether each subscriber's packets leave in the order they came, and all of them |
| `limits` | How many queues, MAC addresses, L2TP tunnel addresses and calls the card takes, and what is past it |
| `large` | The rate of 9000 byte packets, and of packets that come in two fragments |
| `services` | The same with a rate limit or a shaper on each subscriber, and with CGNAT |
| `nat` | CGNAT with 61,440 subscribers: how fast sessions are opened, the rate with 430 thousand and with 10 million of them, and a pool that is full |
| `rates` | The highest rate without loss of each kind of traffic, by one worker and by eight |

`sizes`, `order`, `limits` and `rates` have the user plane's VPP by itself on
the card, with 3,840 subscribers of each kind, up and down: IPoE with one tag
and with two of either type, PPPoE, L2TP as an LNS, MPLS and an L2 gateway
line, and IPv6 over IPoE, PPPoE and L2TP. So a rate is what the dataplane and the card
do. The control plane has no part in it, and only `services` has rate limits and shapers.

For a card with both ports wired, about: `machine` and `links` a minute,
`spread` one, `functions` two, `sizes` four, `order` three, `limits` one, and
`rates` twenty.

A run holds both machines while it lasts, as this repository's labs and builds
do (`scripts/host-claim.sh show` says who has one). A second run is refused.

A run stops after `links` when a cable is not sound, since nothing measured
over one is worth having. `--anyway` goes on with the ports that are.

## Change what is run

`rig.json` may also have:

| Key | Default | What it does |
| --- | --- | --- |
| `kinds` | all | the kinds of traffic to measure, for a shorter run |
| `workers` | 8 | the most workers `rates` measures with |
| `frame` | 128 | the frame `rates` sends |
| `image` | `osvbng-up:local` | the user plane's image |
| `s_tag` | `0x88a8` | the outer tag of the QinQ that has not `0x8100`: `0x9100` or `0x9200` for an access network that sends those |

And each card in it may have `functions`, for an Intel card: how many virtual
functions to make on each port. The user plane then has the first of each and
not the port, and everything is measured the same way.

## What fails

A run fails on what is wrong whatever the CPU: traffic that is not spread as
[the docs](../../docs/hardware/spreading.md) say, a frame
lost, changed or out of order, one that arrived damaged, a link or an optic that is not sound. Speed is reported and fails nothing.

## Not yet

- Cards in unlike slots, or wired crosswise: `spread` and `functions` say so
  and leave them out.
- One machine wired to itself.
- IPv6 behind two tags.
- Virtual functions of a ConnectX.
- A control plane beside the rates: that is tests/66-load-mlx5, on a ConnectX.
