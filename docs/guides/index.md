# Guides

Each guide builds one network: the configuration whole, each part
explained, how to check it works, and the lab suite that proves it.
Every configuration on these pages commits on a control plane as
shown. Start with the one closest to your network and change names and
addresses to yours.

- [IPoE](ipoe.md): dual-stack DHCP subscribers on one QinQ circuit,
  authenticated by their access line against local users.
- [PPPoE](pppoe.md): dual-stack PPPoE subscribers with CHAP or PAP
  against local users, SLAAC and prefix delegation.
- [IPoE and PPPoE](ipoe-pppoe.md): both protocols on one port of one
  box, with a default route toward the core.
- [VRF-lite](vrf-lite.md): subscribers in the default table and in a
  VRF, each with its own uplink and BGP session.
- [MPLS L3VPN](l3vpn.md): subscriber VRFs carried across an MPLS core.
- [Routing policy](routing-policy.md): shaping what the BNG advertises
  and accepts in BGP.
- [A resilient pair](resilient-pair.md): two user planes in a
  resilience group, with a hitless switchover.
- [L2 wholesale](l2gw-wholesale.md): subscriber circuits handed to a
  retail ISP at layer 2.
- [L2TP LAC](l2tp-lac.md): PPP sessions tunnelled to an LNS.
- [L2TP LNS](l2tp-lns.md): PPP sessions terminated from L2TP tunnels.
- [VXLAN access](vxlan-access.md): subscriber circuits inside a VXLAN
  tunnel with a static remote.
- [EVPN access](evpn-access.md): VXLAN access with the remote learned
  by EVPN.
- [Standalone CGNAT](cgnat-standalone.md): a user plane that only
  translates, with no subscriber sessions.
