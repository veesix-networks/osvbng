# MTU and large packets

A port carries IP packets of 1,500 bytes unless you set its
[`mtu`](user-planes.md). VLAN tags are not counted in it: the user plane
makes room for two.

**The network the port is connected to has to make the same room.** For a
port of 1,500, a subscriber behind two tags has frames of 1,522 bytes. A
switch or a bridge set to 1,500 may drop those, and only the largest packets
go missing.

## What to set

| For a subscriber to have | Set |
| --- | --- |
| IPoE, 1,500 bytes | Nothing |
| IPoE, 9,000 bytes | The `mtu` of the access and the core port to 9000 |
| PPPoE, 1,492 bytes | Nothing |
| PPPoE, 1,500 bytes | The access port's `mtu` to 1508 and the [PPPoE profile's](pppoe.md) `max-payload` to 1500. The subscriber's router has to ask for it |
| L2TP, 1,492 bytes, with the box as LNS | The core port's `mtu` to 1530 or more, and every link to the LAC as large. Less works, with the tunnel's packets in fragments |
| IPoE of 1,500 bytes inside VXLAN | The core port's `mtu` to 1558 or more, and every link of the underlay as large. A VXLAN packet is never fragmented |

A DPDK port over 2,000 needs jumbo frames, which the user plane turns on when
it starts with such a port. Changing a running one to that size needs a
restart of its dataplane.

On a virtual function, the card's own port has to be set
[as large](../hardware/virtual-functions.md).

## A packet that is too large

- **IPv4 that may be fragmented** leaves in fragments.
- **IPv4 with Don't Fragment, and IPv6,** is dropped. Its sender is told the
  size that fits, and sends that from then on. For IPv6 the port the packet
  arrived on needs an IPv6 address to answer from.
- **TCP** seldom gets there: the segment size is lowered as each connection
  opens, from what the subscriber's link takes. See
  [Subscriber and service profiles](subscriber-profiles.md).

## Fragments

A subscriber's fragments pass as they came, in any order, IPv4 and IPv6.
Through [CGNAT](cgnat.md) all fragments of a packet get the same outside
address. The fragments of an L2TP tunnel's packet are put together at the box,
and if one is missing the packet is dropped.

## Finding one that is lost

Every drop is counted by its reason:

```
osvbng show 'osvbng-show:/errors[user-plane=up-1]'
```

On a container port, `tx frame refused by the interface` means that what the
interface is connected to takes less than the port. On any port, `in-errors` in `osvbng show workers`
can be frames longer than the port takes.
