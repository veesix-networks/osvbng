# PPPoE and PPP

A PPPoE profile says how hosts on a circuit are discovered, negotiated
and kept alive: the AC-Name and service names of discovery (rfc2516),
the largest PPP payload, the authentication required, the LCP echo, the
PPP timers, and the IPv6 half (IPv6CP, the link's Router Advertisement
and DHCPv6 inside the session). Who checks the PAP or CHAP credential,
what service the session gets and which pools address it are the
circuit's subscriber profile.

The PPP settings (authentication, echo and the rfc1661 timers and
counters) and the IPv6 half come from osvbng-ppp, a module with no data
nodes of its own. The PPPoE profile uses them, and so do L2TP's
profiles, so a leaf means the same on both; see [L2TP](l2tp.md).

## The tree

Trimmed of state; leafrefs written `leafref`:

```text
module: osvbng-pppoe
  augment /osvbng-sm:subscriber-management:
    +--rw pppoe
       +--rw profiles
          +--rw profile* [name]
             +--rw name     leafref
             +--rw config
             |  +--rw name?                  vt:name
             |  +--rw description?           string
             |  +--rw ac-name                string
             |  +--rw service-name-policy?   identityref
             |  +--rw service-names*         string
             |  +--rw max-payload?           uint16
             |  +--rw authentication?        identityref
             |  +--rw echo-interval?         uint32
             |  +--rw echo-misses?           uint32
             |  +--rw restart-timer?         uint32
             |  +--rw max-configure?         uint32
             |  +--rw max-terminate?         uint32
             |  +--rw max-failure?           uint32
             +--rw ipv6
                +--rw config
                   +--rw enabled?              boolean
                   +--rw server-duid?          string
                   +--rw preferred-lifetime?   uint32
                   +--rw valid-lifetime?       uint32
                   +--rw renewal-time?         uint32
                   +--rw rebinding-time?       uint32
                   +--rw rapid-commit?         boolean
                   +--rw offer-timeout?        uint32
                   +--rw decline-hold?         uint32
                   +--rw ra-interval?          uint16
                   +--rw router-lifetime?      uint16
                   +--rw hop-limit?            uint8
                   +--rw mtu?                  uint32
                   +--rw dns-server*           vt:ipv6-address
                   +--rw dns-search*           string
  augment /osvbng-access:access/circuits/circuit/config:
    +--rw pppoe-profile?   leafref
```

## Settings

### Discovery

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The name a circuit's `pppoe-profile` names. |
| `description` | string, up to 255 | unset | Free text. |
| `ac-name` | string, 1 to 255 | mandatory, no default | The AC-Name tag of every PADO (rfc2516 5.2) and the Name of every CHAP Challenge (rfc1994 4.1). Every subscriber's PPPoE client sees it. It is not the NAS identity RADIUS sees; that is the server group's `nas-identifier` ([AAA](aaa.md)). |
| `service-name-policy` | `ACCEPT_ANY`, `ACCEPT_LISTED` | `ACCEPT_ANY` | rfc2516 section 9's two policies. `ACCEPT_ANY` (the RECOMMENDED one) serves every Service-Name, echoes the one sent and advertises nothing. `ACCEPT_LISTED` serves only a listed or empty Service-Name: the PADO carries the list and a PADR naming another draws a PADS with Service-Name-Error. An empty list serves the zero-length name only. |
| `service-names` | ordered list of strings | - | The services offered under `ACCEPT_LISTED`, in PADO order. |
| `max-payload` | 1492 to 9000 octets | 1492 | The largest PPP payload the AC supports (rfc4638). A PADI or PADR carrying PPP-Max-Payload above 1492 and at most this value has the tag echoed, and the LCP MRU cap is raised to the lesser of the tag and the port's MTU less 8. 1492 never echoes the tag. |

### PPP

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `authentication` | `CHAP_THEN_PAP`, `CHAP_ONLY`, `PAP_ONLY`, `NONE` | `CHAP_THEN_PAP` | What is required of the peer in the Authentication phase. `CHAP_THEN_PAP` requests CHAP with MD5 first and gives PAP to a peer that Configure-Naks it with PAP (rfc1334 2: CHAP is offered before PAP). `CHAP_ONLY` refuses a peer that will not take CHAP, at Max-Configure. `NONE` requests no authentication and skips the phase: for the lab, and for wholesale circuits where an LNS authenticates. |
| `echo-interval` | seconds | 30 | How often the user plane sends an LCP Echo-Request on an installed session (rfc1661 5.8; TR-459 R-27). 0 turns the offload off for the profile's sessions: the user plane punts echoes, the control plane answers Echo-Requests and sends none, and the session lives until the client or a timeout ends it. |
| `echo-misses` | 1 or more | 3 | Intervals without a valid Echo-Reply before the user plane reports a keepalive timeout and the session ends with Lost Carrier. Subscriber traffic does not reset the count. |
| `restart-timer` | 1 second or more | 3 | The Restart timer of LCP, IPCP and the CHAP Challenge retry (rfc1661 4.6). No backoff. It is also how long the AC waits for a host that sends nothing after the PADS before it sends the first LCP Configure-Request itself: a host that speaks first, as PPPoE clients do, gets it with the answer to its own. |
| `max-configure` | 1 or more | 10 | Configure-Requests (and CHAP Challenges) sent without a reply before the attempt is abandoned and the session ends with a PADT. |
| `max-terminate` | 1 or more | 2 | Terminate-Requests sent without a Terminate-Ack before the AC sends a PADT. |
| `max-failure` | 1 or more | 5 | Configure-Naks sent for a peer's options before further ones become Configure-Rejects. |

### IPv6

The IPv6 half is off unless `enabled` is set; without it the peer's
IPv6CP is Protocol-Rejected (rfc1661 5.7) and the session is IPv4-only.
Enabled, IPv6CP is negotiated (rfc5072), the link advertises itself as
the IPv6 router with the session's SLAAC prefix, and DHCPv6 is served
inside the session. The SLAAC /64 comes from the subscriber profile's
`slaac-pool` and the delegated prefix from its `pd-pool`, see
[Address pools](address-pools.md). The link's RA sets M only when the
session has an IA_NA source.

Our IPv6CP interface identifier is the modified EUI-64 of the
resilience group's virtual MAC, so our link-local on every session is
the group's. A circuit on a port in no resilience group refuses IPv6CP
for that reason, and its sessions are IPv4-only.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `enabled` | boolean | false | Negotiate IPv6CP on the profile's sessions. A change reaches new sessions. |
| `server-duid` | string, 1 to 128 | none, required when enabled | The in-band DHCPv6 server's DUID-EN identifier (rfc9915 11.3, enterprise number 66471). |
| `preferred-lifetime`, `valid-lifetime`, `renewal-time`, `rebinding-time`, `rapid-commit`, `offer-timeout`, `decline-hold` | - | 3600, 7200, half and 0.8 of the preferred lifetime, true, 10, 600 | The DHCPv6 server's timers and holds, the same leaves with the same meaning as on an IPoE profile; see [IPoE and DHCP](ipoe.md#ipv6-dhcpv6-and-ra). |
| `ra-interval`, `router-lifetime`, `hop-limit`, `mtu`, `dns-server`, `dns-search` | - | 600, 3 x `ra-interval`, 64, the link's, -, - | The Router Advertisement sent on each PPP link, as on an IPoE profile. A link that advertises a SLAAC prefix repeats it every `ra-interval`, or every third of `preferred-lifetime` if that is shorter (rfc8273 5). `dns-server` and `dns-search` are also DHCPv6's DNS options. |
| `mode` | `SERVER`, `RELAY`, `PROXY` | `SERVER` | Who allocates a session's DHCPv6 address and delegated prefix. See [DHCPv6 relay and proxy](#dhcpv6-relay-and-proxy). A change reaches new sessions. |
| `dhcpv6-server` | IPv6 address, ordered list | - | `RELAY`, `PROXY`: the upstream servers. Every message goes to every server listed. At least one under those modes, none under `SERVER`. |
| `transaction-timeout` | 1 second or more | 10 | `RELAY`, `PROXY`: how long a forwarded message waits for the servers' replies. A reply after it is dropped and counted. |
| `remote-id`, `subscriber-id` | format, 1 to 255 | unset | `RELAY`, `PROXY`: our Remote-ID (rfc4649, enterprise number 66471) and Subscriber-ID (rfc4580) on the Relay-forward. Unset, not added. Variables: `$circuit$`, `$port$`, `$svlan$`, `$cvlan$`, `$mac-address$`. |
| `client-link-layer-address` | boolean | true | `RELAY`, `PROXY`: add the PPPoE client's MAC as the Client Link-Layer Address option (rfc6939). |
| `client-lease` | 60 seconds or more | none, required under `PROXY` | `PROXY`: the valid lifetime the client is given, capped at the upstream's remaining lifetime. |

### DHCPv6 relay and proxy

Under `RELAY` a client's DHCPv6 message inside the session is forwarded
to every server in `dhcpv6-server` as a Relay-forward (rfc9915 19), and
the server's answer is delivered into the session unmodified. Under
`PROXY` the client sees the profile's `server-duid` as its server and
holds `client-lease`; its renewals are answered by the control plane
from the lease record until the upstream's T1 has passed, as on an
[IPoE profile](ipoe.md#modes).

The Relay-forward's link-address and source are the first IPv6 address
of the circuit's `unnumbered-interface`, and the servers are reached in
that interface's network instance. Its peer-address is the peer's
link-local, the Interface-Id is the circuit id, and the Client
Link-Layer Address is the PPPoE client's MAC. A server selects the
subnet by the link-address, so a PPPoE circuit and an IPoE circuit on
the same interface need the same server configuration. A circuit whose
interface has no IPv6 address relays nothing, and the drop is counted.

PPP still admits and ends the session. A lease that ends, a Release or
an upstream that answers with lifetimes 0 frees the address or the
prefix and leaves the link up. The session's SLAAC prefix is the
link's own in every mode. An IPv6 address, a delegated prefix or a
pool RADIUS names for DHCPv6 is not applied under `RELAY` and `PROXY`
and is counted as `framed address ignored under relay`: the upstream
allocates.

### Circuit

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `pppoe-profile` | profile name | unset | The profile every host on the circuit is admitted under. A circuit that punts `PPPOE_DISCOVERY` without one answers no PADI and counts it. |

A PPPoE circuit lists `PPPOE_DISCOVERY` and `PPPOE_SESSION` in its
`punt-protocol`; see [Circuits](circuits.md).

The DNS servers a PPP session gets in IPCP (rfc1877) are its IPv4
pool's `dns-server`. The username the AAA policy builds for a PPP
session is usually `$peer-id$`, the PAP or CHAP name; see [AAA](aaa.md).

## Example

A profile that offers one service name, accepts a 1500-octet payload
on a port sized for it, and runs IPv6 with SLAAC and prefix delegation;
a local user to authenticate against:

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0", "mtu": 1508}}, {"config": {"name": "core0"}}]}}
    ]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "type": "LOOPBACK", "ipv4-address": ["100.64.0.1/22"], "ipv6-address": ["2001:db8:1::1/64"]}},
            {"config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["198.51.100.1/31"], "ipv6-address": ["2001:db8:ffff::1/127"]}}
          ]
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.254", "dns-server": ["9.9.9.9", "149.112.112.112"]}}]},
    "pd-pools": {
      "pd-pool": [
        {"config": {"name": "ppp-slaac", "prefix": "2001:db8:3::/48", "delegated-length": 64}},
        {"config": {"name": "ppp-pd", "prefix": "2001:db8:300::/40", "delegated-length": 56}}
      ]
    },
    "aaa": {
      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
      "users": {"user": [{"config": {"username": "alice@example.net", "enabled": true, "password": "change-me"}}]}
    },
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes-ppp", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"], "slaac-pool": ["ppp-slaac"], "pd-pool": ["ppp-pd"]}}
      ]
    },
    "pppoe": {
      "profiles": {
        "profile": [
          {
            "config": {
              "name": "ppp-std",
              "ac-name": "bng-lon-1",
              "service-name-policy": "ACCEPT_LISTED",
              "service-names": ["internet"],
              "max-payload": 1500,
              "authentication": "CHAP_THEN_PAP",
              "echo-interval": 30,
              "echo-misses": 3
            },
            "ipv6": {
              "config": {
                "enabled": true,
                "server-duid": "bng-lon-1",
                "preferred-lifetime": 3600,
                "valid-lifetime": 7200,
                "ra-interval": 60,
                "dns-server": ["2001:db8::53"]
              }
            }
          }
        ]
      }
    }
  },
  "access": {
    "circuits": {
      "circuit": [
        {
          "config": {"id": "olt1-pppoe", "unnumbered-interface": "lo-subs", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "subscriber-profile": "homes-ppp", "pppoe-profile": "ppp-std"},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "access0", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["100.64.0.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up-1"},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "PPPoE"
```

`access0` carries an MTU of 1508 so that `max-payload` 1500 plus the 8
octets of PPPoE and PPP headers fits; with the default 1500 the commit
is refused (see below). The one-member resilience group gives the
sessions the group's link-local, which IPv6CP needs. A complete PPPoE
setup with the lab suite that proves it is the
[PPPoE guide](../guides/pppoe.md).

### Impact of a change

Every change in this module is hitless. A session keeps the profile it
was admitted under, including its LCP values and its echo settings; a
changed profile, or a circuit bound to another, reaches new sessions.

```bash
osvbng configure
osvbng set '/subscriber-management/pppoe/profiles/profile[name=ppp-std]/config/echo-interval' 10
osvbng commit -m "faster echo"
```

## State

| Path | What it holds |
| --- | --- |
| `/subscriber-management/pppoe/statistics/state/counters` | PADOs and PADSs sent, PADSs repeated and Service-Name-Errors, PADTs sent and received, sessions installed and rebuilt after a control plane restart, client restarts, LCP Protocol-Rejects and Terminate-Requests, IPCP and IPv6CP rejected by the peer, IPv6CP opened, DHCPv6 Advertises, Replies, Releases and Declines over PPP, under `RELAY` and `PROXY` the Relay-forwards sent and refused, the upstream Advertises and Replies delivered into a session, the renewals the proxy answered from the record and the leases it ended, NCPs finished, how each ending began (Terminate-Requests, a PADT alone, a PADT after the Terminate-Ack, nothing because the peer's PADT ended it), install and inject failures. |
| `/subscriber-management/pppoe/drops` | What the PPPoE frontend dropped, by reason, with a count. |
| `/subscriber-management/subscribers/subscriber[id=<id>]/state/pppoe` | The session's PPPoE and PPP facts: the profile, the PPPoE session id, the Service-Name accepted, Host-Uniq, the access node's agent circuit id and remote id (rfc4679), both MRUs and magic numbers, the authentication protocol (`NONE`, `PAP`, `CHAP`) and its outcome (`PENDING`, `ACCEPTED`, `REFUSED`), whether IPCP and IPv6CP opened, and both IPv6CP interface identifiers. |

The PPPoE session id is the same on every user plane of the session's
resilience group.

## What is refused

| Check | Refusal |
| --- | --- |
| schema | A profile without `ac-name`; `max-payload` outside 1492 to 9000; `echo-misses`, `restart-timer`, `max-configure`, `max-terminate` or `max-failure` of 0. |
| `pppoe-service-names` | `service-names` under `ACCEPT_ANY`: `pppoe profile ppp-std: service-names are read under ACCEPT_LISTED only (rfc2516 sec 9); ACCEPT_ANY serves every name`. |
| `pppoe-max-payload` | A `max-payload` that, plus 8, exceeds the MTU of a port a circuit bound to the profile rides, on any user plane: `pppoe profile ppp-std: max-payload 1500 needs an mtu of at least 1508 on port "access0", which circuit olt1-pppoe rides on user-plane "up-1" at mtu 1500 (rfc4638 5.1)`. |
| `pppoe-ipv6` | IPv6 enabled without a `server-duid`; the DHCPv6 timer and RA rules of an IPoE profile ([IPoE and DHCP](ipoe.md#what-is-refused)); `mode` `RELAY` or `PROXY` without a `dhcpv6-server`, `SERVER` with one or with a `remote-id` or `subscriber-id`, `PROXY` without `client-lease` or `client-lease` under another mode: `pppoe profile ppp-std: ipv6 mode RELAY needs at least one dhcpv6-server`. |

## Limitations

- IPv6 on a PPPoE circuit needs the circuit's port in a resilience
  group; on a port in none, sessions come up IPv4-only.
- Under `RELAY` and `PROXY` a Relay-forward from the peer is dropped: a
  PPP link has no access node that could be a relay in front of it.
- Relayed and proxied DHCPv6 inside PPPoE sessions is not load tested.
- Nothing tells the upstream server when a session ends: its lease
  runs out there.
