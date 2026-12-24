# L2TP

osvbng speaks L2TPv2 (rfc2661) in both roles. As a LAC it takes a
PPPoE subscriber it has authenticated and hands the PPP session to an
LNS through a tunnel. As an LNS it terminates PPP sessions that
arrive in tunnels from LACs, and serves them like any PPPoE session:
addresses, IPv6, QoS, accounting. The module is `osvbng-l2tp`. The
control connection runs on the CP; the user planes carry the data
messages and the tunnels' outer headers.

## The tree

Trimmed of `ro` state and of the `state` containers; module prefixes
dropped, and a leafref is written as `leafref` without its target. The PPP and IPv6 leaves of an
l2tp profile are the same as a PPPoE profile's (see
[PPPoE](pppoe.md)).

```
module: osvbng-l2tp
  augment /subscriber-management:
    +--rw l2tp
       +--rw tunnel-profiles
       |  +--rw tunnel-profile* [name]
       |     +--rw config
       |        +--rw name?                                  vt:name
       |        +--rw description?                           string
       |        +--rw host-name                              string
       |        +--rw hello-interval?                        uint32
       |        +--rw retransmission-interval?               uint32
       |        +--rw retransmission-cap?                    uint32
       |        +--rw max-retransmissions?                   uint32
       |        +--rw max-retransmissions-not-established?   uint32
       |        +--rw receive-window?                        uint16
       |        +--rw session-limit?                         uint32
       |        +--rw tunnel-limit?                          uint32
       |        +--rw idle-timeout?                          uint32
       |        +--rw dead-time?                             uint32
       |        +--rw data-checksum?                         boolean
       |        +--rw df-bit?                                boolean
       |        +--rw avp-hiding?                            enumeration
       |        +--rw control-dscp?                          dscp
       |        +--rw session-dscp?                          dscp
       |        +--rw dscp-unsupported?                      enumeration
       |        +--rw control-rate?                          uint32
       |        +--rw control-burst?                         uint32
       |        +--rw calling-number-format?                 string
       |        +--rw called-number-format?                  string
       |        +--rw sub-address-format?                    string
       |        +--rw tx-connect-speed?                      uint64
       |        +--rw rx-connect-speed?                      uint64
       |        +--rw access-line-avps*                      enumeration
       |        +--rw send-proxy-lcp?                        boolean
       |        +--rw send-proxy-authentication?             boolean
       |        +--rw proxy-authentication-cleartext?        boolean
       |        +--rw send-lcp-options?                      boolean
       +--rw tunnel-sets
       |  +--rw tunnel-set* [name]
       |     +--rw config
       |     |  +--rw name?          vt:name
       |     |  +--rw description?   string
       |     +--rw tunnels
       |        +--rw tunnel* [name]
       |           +--rw config
       |              +--rw name?               vt:name
       |              +--rw server-endpoint     union
       |              +--rw preference?         uint32
       |              +--rw secret?             string
       |              +--rw server-name?        string
       |              +--rw client-name?        string
       |              +--rw assignment-id?      string
       |              +--rw private-group-id?   string
       +--rw profiles
          +--rw profile* [name]
             +--rw config
             |  +--rw name?                   vt:name
             |  +--rw description?            string
             |  +--rw tunnel-profile          leafref
             |  +--rw max-mru?                uint16
             |  +--rw proxy-lcp?              enumeration
             |  +--rw proxy-authentication?   enumeration
             |  +--rw authentication?         identityref
             |  +--rw echo-interval?          uint32
             |  +--rw echo-misses?            uint32
             |  +--rw restart-timer?          uint32
             |  +--rw max-configure?          uint32
             |  +--rw max-terminate?          uint32
             |  +--rw max-failure?            uint32
             +--rw ipv6
                +--rw config                  (as a PPPoE profile's)

  augment /access/circuits/circuit/config:
    +--rw l2tp-profile?   leafref
  augment /access/circuits/circuit:
    +--rw lac
       +--rw config
          +--rw tunnel-profile?     leafref
          +--rw network-instance?   leafref
          +--rw tunnel-set?         leafref
  augment /access/circuits/circuit/handover/config:
    +--rw network-instance?   leafref
    +--rw setup-rate?         uint32
    +--rw setup-burst?        uint32
  augment /access/circuits/circuit/handover:
    +--rw peers
       +--rw peer* [prefix]
          +--rw config
             +--rw prefix?      union
             +--rw host-name?   string
             +--rw secret?      string
  augment /subscriber-management/aaa/users/user/config:
    +--rw tunnel-set?   leafref
```

## The tunnel's source address

Neither role configures a local tunnel address. A tunnel's source is
the local address of the circuit's resilience group in the tunnel's
network instance, set under the resilience group's `local-addresses`
(see [resilience groups](../resilience/groups.md)). It moves with the
group on a switchover, so the peer sees the same endpoint. A group
with no local address in the instance cannot open or accept tunnels
there.

## Tunnel profiles

A tunnel profile is how a tunnel runs, in either role.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `host-name` | string, 1..1017 | mandatory | The Host Name AVP of every SCCRQ and SCCRP. |
| `hello-interval` | seconds, 1.. | 60 | A Hello after this long with no control message from the peer (rfc2661 6.5). |
| `retransmission-interval` | seconds, 1.. | 1 | The first retransmission interval, doubling per retransmission (rfc2661 5.8). |
| `retransmission-cap` | seconds | 16 | The largest interval. Refused below 8. |
| `max-retransmissions` | uint32 | 5 | Retransmissions on an established tunnel before it is cleared. At the defaults that is 47 seconds. |
| `max-retransmissions-not-established` | uint32 | 5 | The same during SCCRQ, SCCRP and SCCCN. With several LNSs, 2 gives 7 seconds per dead peer. |
| `receive-window` | uint16, 1.. | 16 | The Receive Window Size we offer: how many control messages the peer may have unacknowledged on a tunnel, so how many calls it sets up at once. rfc2661's own default is 4; at 4, 50,000 tunnelled subscribers over four tunnels took 68 s on the measured box, at 16 they took 52 s, and more gained nothing. |
| `session-limit` | 1..65535 | - | Sessions per tunnel. A LAC opens a second tunnel to the same LNS when one is full; an LNS refuses the call. Unset or above 61440, it is 61440: the session ids a tunnel has, since an id's top four bits say which worker a call's data is for. |
| `tunnel-limit` | 1..65535 | - | Tunnels per peer. A LAC treats that LNS as unavailable; an LNS refuses the SCCRQ. Unset or above 4095, it is 4095: the tunnel ids a local address has. |
| `idle-timeout` | seconds | - | How long an empty tunnel is kept before its StopCCN. Unset, it is closed at once. |
| `dead-time` | seconds | 60 | How long a LAC skips an LNS address after retransmission exhausted, a StopCCN during establishment, or failed tunnel authentication. 0 is none. |
| `data-checksum` | boolean | true | UDP checksum on data messages of an IPv4 tunnel. Over IPv6 it is always sent. |
| `df-bit` | boolean | false | Set Don't Fragment on the outer IPv4 header. |
| `avp-hiding` | `PROXY_AUTHENTICATION`, `NONE` | PROXY_AUTHENTICATION | What we hide on transmit when the tunnel has a secret. Hidden AVPs from a peer are always unhidden. |
| `control-dscp` | 0..63 | - | The PHB of the control connection (rfc3308), signalled and marked once agreed. Must be a standard PHB's codepoint. |
| `session-dscp` | 0..63 | - | The same for session data. |
| `dscp-unsupported` | `CONTINUE`, `STOP` | CONTINUE | As initiator, what to do when the peer omits or changes our DS AVP. |
| `control-rate`, `control-burst` | packets per second, packets | - | Per-tunnel limit on control messages sent to the CP. Both or neither. |
| `calling-number-format` | string | - | Calling Number AVP of the ICRQ, a template over the [username-format variables](aaa.md#username-format). Unset, not sent. |
| `called-number-format` | string | - | Called Number AVP, likewise. |
| `sub-address-format` | string | - | Sub-Address AVP, likewise. |
| `tx-connect-speed`, `rx-connect-speed` | bits per second | - | The connect speeds of the ICCN when the access line gave none. Required on a profile a LAC binding names. |
| `access-line-avps` | list of rfc5515 AVPs | - | Which Access Line AVPs a LAC sends in the ICRQ. Unset, every value the session holds. |
| `send-proxy-lcp` | boolean | true | A LAC sends the proxy LCP AVPs in the ICCN. |
| `send-proxy-authentication` | boolean | true | A LAC sends the proxy authentication AVPs in the ICCN. |
| `proxy-authentication-cleartext` | boolean | false | Send a PAP subscriber's proxy authentication on a tunnel with no secret, where it would be in clear. |
| `send-lcp-options` | boolean | true | A LAC sends LCP Want Options and Allow Options (rfc3437). |

## LAC

A circuit is a LAC when its `lac` binding names a tunnel profile.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `lac/config/tunnel-profile` | tunnel profile | - | The profile of every tunnel opened for this circuit. Unset, the circuit is not a LAC and a tunnel set from AAA is a reject. |
| `lac/config/network-instance` | network instance | - | The instance tunnels are opened in. Required with `tunnel-profile`. |
| `lac/config/tunnel-set` | tunnel set | - | The set a session is tunnelled by when AAA named none. |

A session's LNS comes from, in order: the RADIUS Access-Accept's
tunnel attributes, else the LOCAL user's `tunnel-set`, else the
circuit's `tunnel-set`. The sources never mix. A session with none
is terminated locally.

The subscriber is authenticated on the LAC first, by its AAA policy.
The LAC answers the PAP or CHAP itself once the LNS has acknowledged
the ICCN; from there the user plane bridges every PPP frame of the
session into the tunnel.

### Tunnel sets

A tunnel set is the local form of a RADIUS tunnel set: a list of
LNSs.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `server-endpoint` | IPv4 or IPv6 address | mandatory | The LNS (Tunnel-Server-Endpoint). |
| `preference` | 0..16777215 | - | Lowest tried first; unset tried last (Tunnel-Preference). |
| `secret` | string, sensitive | - | The tunnel secret. Set, we challenge and require the response. Unset, no Challenge is sent and a peer's is refused. |
| `server-name` | string | - | The Host Name the LNS's SCCRP must carry (Tunnel-Server-Auth-ID). |
| `client-name` | string | - | The Host Name we send this LNS, over the tunnel profile's (Tunnel-Client-Auth-ID). |
| `assignment-id` | string | - | Sessions with the same assignment id share a tunnel (Tunnel-Assignment-ID). |
| `private-group-id` | string | - | The Private Group ID AVP of the ICCN (Tunnel-Private-Group-ID). |

Selection: preference levels lowest first; within a level, the LNS
with the fewest sessions from this CP. An LNS in its dead time is
skipped unless every candidate is dead, when the one whose dead time
ends soonest is tried once. A failed candidate moves the session to
the next. A set exhausted ends the session with Lost-Service.

### RADIUS tunnel attributes

The Access-Accept may carry tunnel sets by Tag (rfc2868), one set per
Tag. Each set is read as:

| Attribute | Meaning |
| --- | --- |
| Tunnel-Type (64) | Must be L2TP (3). A set of any other type is dropped. |
| Tunnel-Medium-Type (65) | IPv4 or IPv6. Absent, taken from the endpoint. Must agree with it. |
| Tunnel-Server-Endpoint (67) | The LNS, an address literal. A host name is not supported and drops the set. |
| Tunnel-Client-Endpoint (66) | Must be an address of the set's family. |
| Tunnel-Password (69) | The tunnel secret. |
| Tunnel-Preference (83) | As `preference`. |
| Tunnel-Client-Auth-ID (90), Tunnel-Server-Auth-ID (91), Tunnel-Assignment-ID (82), Tunnel-Private-Group-ID (81) | As `client-name`, `server-name`, `assignment-id`, `private-group-id`. |

A set with an attribute repeated, no Tunnel-Type, no endpoint or a
password that does not decode is dropped and counted. An Accept with
tunnel attributes and no usable set is a reject. With a usable set,
the address attributes of the Accept are ignored, since the LNS
assigns addresses. A FreeRADIUS `authorize` entry:

```
carol@partner.example  Cleartext-Password := "carol-secret"
        Tunnel-Type:1 := L2TP,
        Tunnel-Medium-Type:1 := IPv4,
        Tunnel-Server-Endpoint:1 := "203.0.113.10",
        Tunnel-Password:1 := "partner-tunnel-secret",
        Tunnel-Preference:1 := 10,
        Tunnel-Type:2 := L2TP,
        Tunnel-Medium-Type:2 := IPv4,
        Tunnel-Server-Endpoint:2 := "203.0.113.11",
        Tunnel-Password:2 := "partner-tunnel-secret",
        Tunnel-Preference:2 := 20
```

Accounting records of a tunnelled session carry the tunnel untagged:
Tunnel-Type, Tunnel-Medium-Type, the two endpoints,
Acct-Tunnel-Connection (the Call Serial Number), and the assignment,
group and auth ids when held. The policy's `tunnel-link-records`
adds Tunnel-Link-Start and Tunnel-Link-Stop (see [AAA](aaa.md)).

## LNS

An LNS tunnel group is an access circuit whose handover parent is
`L2TP`. Its sessions are admitted under the circuit's subscriber
profile and `l2tp-profile`. On an LNS, the Access-Request carries the
tunnel the session arrived in, so a RADIUS server can authorise by
it; there is no Calling-Station-Id.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `circuit/config/l2tp-profile` | l2tp profile | - | The profile the group's sessions are admitted under. Required for an L2TP circuit. |
| `handover/config/parent-type` | `L2TP` | - | Makes the circuit a tunnel group. |
| `handover/config/network-instance` | network instance | - | The instance the peers are reached in. |
| `handover/config/setup-rate`, `setup-burst` | packets per second, packets | - | Limit on first SCCRQs sent to the CP. Both or neither. |
| `handover/peers/peer/config/prefix` | IPv4 or IPv6 prefix | - | Source addresses a tunnel may come from. A first message from outside every peer is dropped on the user plane, never answered. |
| `host-name` | string | - | The Host Name the peer's SCCRQ must carry; another is answered with a StopCCN. |
| `secret` | string, sensitive | - | The tunnel secret with this peer, as for a tunnel set entry. |

A resilience group holds one tunnel group at a local address, so two
tunnel groups need two groups or two instances.

A session's static address (Framed-IP-Address) and its framed routes
are advertised from the member that holds the call when the tunnel
group's resilience group sets `subscriber-routes`, with a
Framed-Route's `tag N` as the route tag for the operator's policy.
Without it a static address outside the group's pools is served but
not advertised, and a framed route outside them is refused. See
[Subscriber routes](../resilience/groups.md#subscriber-routes).

### l2tp profiles

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `tunnel-profile` | tunnel profile | mandatory | The profile of the group's tunnels. |
| `max-mru` | uint16 | 1500 | The largest MRU either side of the PPP link may hold. |
| `proxy-lcp` | `RENEGOTIATE`, `ADOPT` | RENEGOTIATE | Negotiate LCP afresh, or adopt the LAC's proxy LCP when present and acceptable. |
| `proxy-authentication` | `RENEGOTIATE`, `ADOPT` | RENEGOTIATE | Authenticate afresh, or pass the LAC's proxy authentication to this CP's AAA as the subscriber's credentials. `ADOPT` needs `proxy-lcp ADOPT`. |
| `authentication`, `echo-interval`, `echo-misses`, `restart-timer`, `max-configure`, `max-terminate`, `max-failure` | - | as PPPoE | The PPP settings, as on a [PPPoE profile](pppoe.md). |
| `ipv6/config/...` | - | - | IPv6CP, the RA and in-band DHCPv6, as on a PPPoE profile, its `mode` included: under `RELAY` and `PROXY` a session's DHCPv6 is [relayed or proxied](pppoe.md#dhcpv6-relay-and-proxy) from the first IPv6 address of the tunnel group circuit's `unnumbered-interface`. A session inside a tunnel has no link-layer address, so no Client Link-Layer Address option is added and `$mac-address$`, `$port$`, `$svlan$` and `$cvlan$` render empty. |

## Example

One box in both roles. Circuit `ac-wholesale` is a LAC: alice is
terminated here, carol@partner.example is tunnelled to the partner's
two LNSs by her local user's tunnel set. Circuit `tg-lacs` is an LNS
tunnel group accepting tunnels from two partner LACs, in its own
resilience group with its own local address.

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"},
     "interfaces": {"interface": [
       {"config": {"id": "lo0", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/22"]}},
       {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["198.51.100.1/24"]}}
     ]}}
  ]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [
      {"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.250", "dns-server": ["9.9.9.9"]}}
    ]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}
      ]},
      "users": {"user": [
        {"config": {"username": "alice", "password": "alice-secret"}},
        {"config": {"username": "carol@partner.example", "password": "carol-secret", "tunnel-set": "partner"}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "homes", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"]}}
    ]},
    "pppoe": {"profiles": {"profile": [
      {"config": {"name": "ppp-std", "ac-name": "bng-london-1"}}
    ]}},
    "l2tp": {
      "tunnel-profiles": {"tunnel-profile": [
        {"config": {"name": "lac", "host-name": "bng-london-1-lac", "max-retransmissions-not-established": 2, "dead-time": 30,
                    "calling-number-format": "$mac-address$", "called-number-format": "$svlan$.$cvlan$",
                    "tx-connect-speed": 100000000, "rx-connect-speed": 20000000}},
        {"config": {"name": "lns", "host-name": "bng-london-1-lns", "hello-interval": 60, "session-limit": 4000}}
      ]},
      "tunnel-sets": {"tunnel-set": [
        {"config": {"name": "partner", "description": "the retail partner's two LNSs"},
         "tunnels": {"tunnel": [
           {"config": {"name": "lns-a", "server-endpoint": "203.0.113.10", "preference": 10, "secret": "partner-tunnel-secret"}},
           {"config": {"name": "lns-b", "server-endpoint": "203.0.113.11", "preference": 20, "secret": "partner-tunnel-secret"}}
         ]}}
      ]},
      "profiles": {"profile": [
        {"config": {"name": "lns-std", "tunnel-profile": "lns", "authentication": "CHAP_THEN_PAP", "proxy-lcp": "ADOPT", "proxy-authentication": "ADOPT"}}
      ]}
    }
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-wholesale", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "lo0",
                  "subscriber-profile": "homes", "pppoe-profile": "ppp-std"},
       "lac": {"config": {"tunnel-profile": "lac", "network-instance": "default"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 200, "tpid": "DOT1Q"}}]}}},
      {"config": {"id": "tg-lacs", "unnumbered-interface": "lo0", "resilience-groups": ["srg-lns"],
                  "subscriber-profile": "homes", "l2tp-profile": "lns-std"},
       "handover": {"config": {"parent-type": "L2TP", "network-instance": "default", "setup-rate": 50, "setup-burst": 50},
                    "peers": {"peer": [
                      {"config": {"prefix": "198.51.100.20/32", "host-name": "partner-lac-1", "secret": "lac-tunnel-secret"}},
                      {"config": {"prefix": "198.51.100.21/32", "host-name": "partner-lac-2", "secret": "lac-tunnel-secret"}}
                    ]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["100.64.0.1"], "active-member": "up-1"},
       "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]},
       "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}},
      {"config": {"name": "srg-lns", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up-1"},
       "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.2"}}]},
       "members": {"member": [{"config": {"user-plane": "up-1"}}]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat l2tp.json)"
osvbng commit -m "l2tp lac and lns"
```

The guides walk each role on its own: [LAC](../guides/l2tp-lac.md)
and [LNS](../guides/l2tp-lns.md).

## State

| Command | What it shows |
| --- | --- |
| `osvbng show /subscriber-management/l2tp/tunnels` | Every tunnel: role, instance, resilience group, circuit, local and peer address and tunnel ids, peer host and vendor name, state (`IDLE`, `WAIT_CTL_REPLY`, `WAIT_CTL_CONN`, `ESTABLISHED`), sessions, and control counters (sent, received, retransmissions, duplicates, out of order, hellos). |
| `osvbng show /subscriber-management/l2tp/dead-peers` | LNS addresses in their dead time, the reason (`RETRANSMISSION_EXHAUSTED`, `STOPPED_DURING_ESTABLISHMENT`, `AUTHENTICATION_FAILED`, `EXCHANGE_STALLED`) and seconds left. |
| `osvbng show /subscriber-management/l2tp/statistics` | Tunnels and calls opened, accepted, refused, cleared; retransmissions and exhaustions; authentication failures; failed handoffs; peers marked dead; sessions installed. |
| `osvbng show /subscriber-management/l2tp/drops` | Messages and attributes refused or ignored, by reason. |
| `osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/l2tp` | A session's role, tunnel, session ids, Call Serial Number, calling and called number, connect speeds, proxy LCP and authentication outcome, and the disconnect cause. |

The action `/subscriber-management/l2tp/tunnels/tunnel[id=<id>]/clear`
closes a tunnel with a StopCCN and ends every session on it.

## What is refused

At commit:

- `retransmission-cap` below 8.
- A `control-dscp` or `session-dscp` that is not a standard PHB's
  codepoint.
- One of `control-rate` and `control-burst` without the other, and
  likewise `setup-rate` and `setup-burst`.
- An unknown variable in a number or sub-address format.
- A LAC binding with `tunnel-profile` and no `network-instance`, or
  naming a tunnel profile without both connect speeds.
- An L2TP circuit with no `l2tp-profile`.
- `proxy-authentication ADOPT` without `proxy-lcp ADOPT`.

## Limitations

- A Tunnel-Server-Endpoint must be an address literal; a host name
  drops the set.
- Lost data packets are not counted, so Acct-Tunnel-Packets-Lost is
  not sent.

The lab suites that prove this: 45-l2tp-lac, 46-l2tp-lns,
47-l2tp-radius, 48-l2tp-switchover.
