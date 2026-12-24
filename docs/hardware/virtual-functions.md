# Virtual functions

A virtual function is a slice of a card's port that a virtual machine or a
container is given in place of the whole port. This page says how fast one
is, how many queues it has, and what it cannot do that the whole port can.

**Give the user plane the whole port when you can.** Use a virtual function
when something else has to share the port, and read the two tables first.

## How much one carries

| | X520 | X710 | ConnectX-5 |
| --- | --- | --- | --- |
| Port speed | 10G | 10G | 100G |
| Most functions on a port | 63 | 64 | 8 as our cards are set. It is a setting of the card's firmware |
| **Queues one function has** | **4, and only 2 once the port has 32 functions or more** | **16** | **1,024** |
| Workers worth having | 4, or 2 | Up to 16 | As many as you have |
| One function by itself, 1,518 byte packets | 9.7 Gb/s, the port's full speed | 9.7 Gb/s, the port's full speed | 97 Gb/s, the port's full speed |
| One function by itself, small packets | 14.8 million a second of 64 bytes, the port's full speed | 14.8 million of 64 bytes, the port's full speed | 44 million of 128 bytes, the same as the whole port on that box |

Those are plain IPv4 packets, one way, with none lost. Four workers received
them on the X520 and eight on the others. A subscriber costs more than that,
so size the box from [Size a box](sizing.md), not from this table.

- **A function is not slower than its port. It is shared.** Every function
  on a port divides that one port's speed. Two busy ones on a 10G port have
  10G between them, and nothing holds a share for yours unless you limit
  the others: `ip link set <port> vf <n> max_tx_rate <Mb/s>`.
- **Make few functions on an X520.** From 32 on a port, each has two queues
  and not four, so half as many workers receive.
- **More workers than queues is wasted.** The workers past the last queue
  receive nothing from that port themselves.

!!! warning "Up to 1.1.0, more workers than queues was much worse"
    A port asked for more queues than it has was given one, and one worker
    received everything. On those releases set `workers` to 4 at most on an
    X520's function, or 2 with 32 functions or more, and to 16 at most on
    an X710's.

## What is spread over those queues

| Traffic | X520 | X710 | ConnectX-5 |
| --- | --- | --- | --- |
| IPoE from subscribers, no tag or one | Card | Card | Card |
| IPoE from subscribers, QinQ | **One worker** | **One worker** | Card |
| IPv4 from the core | Card | Card | Card |
| IPv6 from the core | Card | **One worker** | Not measured |
| PPPoE, any tags | One worker receives, software shares it out | One worker receives, software shares it out | Card |
| MPLS from the core | One worker receives, software shares it out | Software shares it out | Card |
| One L2TP tunnel | One worker receives, software shares it out | One worker receives, software shares it out | Not measured with the card's rules |
| L2 gateway line, from subscribers | **One worker** | **One worker** | Not measured |
| L2 gateway line, back to subscribers | Not measured | Not measured | One worker |

Software shares traffic out at 10 million packets a second or more, which is
a full 10G port unless the packets are very small. What the words mean is in
[Who spreads the traffic](spreading.md).

## Which to use

| You want | Use |
| --- | --- |
| A 10G user plane in a virtual machine, IPoE with one tag or none | An X520 function. An X710 one has more queues, and puts IPv6 from the core on one worker |
| The same with QinQ, on Intel | The whole port |
| PPPoE or L2TP up to 10G | Any of them |
| An L2 gateway | The whole port: one worker carries a line on an Intel function |
| More than 10G in a virtual machine | A ConnectX-5 function, or its whole port |

## What the host must set

On the machine that has the card, for each function you give away:

```
ip link set <port> mtu <its maxmtu> allmulticast on
ip link set <port> vf <n> trust on spoofchk off
```

- **The port's MTU has to be at least the function's.** An X520 otherwise
  turns the function's receive off, and it hears nothing. The host's log
  says `VF max_frame ... out of range`.
- **A function receives only the VLANs that have a circuit.** The user
  plane tells the port as you configure them.

## Where these come from

[tests/83-vf-queues](https://github.com/veesix-networks/osvbng/tree/main/tests/83-vf-queues)
starts a user plane with six workers on a function of a port that has 8 and
then 32 of them, and reads which queue each packet arrived on. The rates and
the ConnectX-5's column were measured by hand on the
[DL360 Gen10](results/hpe-dl360-gen10.md) on 2026-12-24.
