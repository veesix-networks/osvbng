# IPoE and DHCP

An IPoE profile says how clients on a circuit are addressed: by the
control plane's own DHCPv4 and DHCPv6 server, relayed to upstream
servers, or proxied. Each profile has an IPv4 half (DHCPv4) and an IPv6
half (DHCPv6 and the Router Advertisement), each enabled on its own. A
dual-stack client is one session for both families. Who authenticates
the client, what service it gets and which pools address it are the
circuit's subscriber profile, not the IPoE profile's.

## Modes

`mode` applies to both families of a profile.

| Mode | What the control plane does |
| --- | --- |
| `SERVER` | It is the DHCP server: addresses and prefixes come from the subscriber profile's pools (rfc2131 4.3, rfc9915 18.3). |
| `RELAY` | It relays to the profile's servers through the user plane (rfc1542 4.1, TR-459 4.5.6.1). giaddr is the resilience group's gateway, every request goes to every server listed, the client sees the upstream as its server, and the upstream allocates. |
| `PROXY` | TR-459's relay-proxy (4.5.3): relayed as `RELAY`, but the client sees the group's gateway as its server and holds the profile's `client-lease`, capped at the upstream's. Its renewals are answered by the control plane from the lease record until the upstream's T1 has passed. |

Under `RELAY` and `PROXY` there is no priority and no dead-server
detection: every server gets every request, the client picks among the
offers, and the per-server counters say who answers. The upstream's
pool must be the prefix the group advertises, or a prefix routed to the
group; nothing checks this. The control plane punts DHCP replies on
every uplink of the instance a relaying circuit lives in, without
configuration. A request in flight is held in Redis and a server's
reply is taken within `transaction-timeout` of it; a control plane
failover loses it and the client retransmits. A server that does not
answer within the timeout is counted in its `timeouts` when the
client's next request arrives.

### LDRA and option 82

Circuits are trusted by default: an access node that inserts option 82
(rfc3046) or wraps DHCPv6 in a Relay-forward as a Lightweight DHCPv6
Relay Agent (rfc6221) is accepted, and its relay information is kept as
evidence and forwarded untouched. An LDRA's Relay-forward is answered
under every mode: terminated under `SERVER`, nested inside the control
plane's own relay level under `RELAY` and `PROXY`. The Relay-reply to an
LDRA is sourced from the resilience group's link-local address, so a
Relay-forward on a port in no group is dropped and counted.

On a circuit with `untrusted` true, a DHCPv4 request with giaddr zero
that carries option 82, and any DHCPv6 Relay-forward, are dropped and
counted.

A relaying profile can add its own relay information when the request
carries none: option 82 circuit id and remote id for DHCPv4, Remote-ID
(rfc4649), Subscriber-ID (rfc4580) and Client Link-Layer Address
(rfc6939) for DHCPv6. The formats take these variables only:
`$circuit$` (the circuit id), `$port$` (the port's role name),
`$svlan$` and `$cvlan$` (the arrival's tags, empty when absent) and
`$mac-address$` (the client's). Text between two variables is written
only when both rendered, so `$port$:$svlan$.$cvlan$` gives `access0`
untagged, `access0:300` single-tagged and `access0:100.7`
double-tagged. Text before the first variable and after the last is
always kept.

## The tree

Trimmed of state; leafrefs written `leafref`:

```text
module: osvbng-ipoe
  augment /osvbng-sm:subscriber-management:
    +--rw ipoe
       +--rw profiles
          +--rw profile* [name]
             +--rw name     leafref
             +--rw config
             |  +--rw name?          vt:name
             |  +--rw description?   string
             |  +--rw mode           identityref
             +--rw ipv4
             |  +--rw config
             |  |  +--rw enabled?                boolean
             |  |  +--rw address-model?          identityref
             |  |  +--rw lease-time?             uint32
             |  |  +--rw renewal-time?           uint32
             |  |  +--rw rebinding-time?         uint32
             |  |  +--rw lease-grace?            uint32
             |  |  +--rw offer-timeout?          uint32
             |  |  +--rw decline-hold?           uint32
             |  |  +--rw domain-name?            string
             |  |  +--rw max-hops?               uint8
             |  |  +--rw transaction-timeout?    uint32
             |  |  +--rw option-82-circuit-id?   string
             |  |  +--rw option-82-remote-id?    string
             |  |  +--rw client-lease?           uint32
             |  +--rw servers
             |     +--rw server* [address]
             |        +--rw address   leafref
             |        +--rw config
             |           +--rw address?   vt:ipv4-address
             +--rw ipv6
                +--rw config
                |  +--rw enabled?                     boolean
                |  +--rw server-duid?                 string
                |  +--rw preferred-lifetime?          uint32
                |  +--rw valid-lifetime?              uint32
                |  +--rw renewal-time?                uint32
                |  +--rw rebinding-time?              uint32
                |  +--rw rapid-commit?                boolean
                |  +--rw offer-timeout?               uint32
                |  +--rw decline-hold?                uint32
                |  +--rw transaction-timeout?         uint32
                |  +--rw remote-id?                   string
                |  +--rw subscriber-id?               string
                |  +--rw client-link-layer-address?   boolean
                |  +--rw client-lease?                uint32
                |  +--rw ra-interval?                 uint16
                |  +--rw router-lifetime?             uint16
                |  +--rw hop-limit?                   uint8
                |  +--rw mtu?                         uint32
                |  +--rw dns-server*                  vt:ipv6-address
                |  +--rw dns-search*                  string
                +--rw servers
                   +--rw server* [address]
                      +--rw address   leafref
                      +--rw config
                         +--rw address?   vt:ipv6-address
  augment /osvbng-access:access/circuits/circuit/config:
    +--rw untrusted?      boolean
    +--rw ipoe-profile?   leafref
```

## Settings

### Profile

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name, 1 to 63 characters | - | The name a circuit's `ipoe-profile` names. |
| `description` | string, up to 255 | unset | Free text. |
| `mode` | `SERVER`, `RELAY`, `PROXY` | mandatory | See [Modes](#modes). |

### IPv4 (DHCPv4)

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `enabled` | boolean | false | Serve IPv4 by DHCPv4 on the profile's circuits. False, a DISCOVER is dropped and counted. Clearing it with sessions up frees their IPv4 leases at the commit (the next renewal is NAKed, rfc2131 4.3.2) and leaves their IPv6 forwarding. |
| `address-model` | `CONNECTED_SUBNET`, `UNNUMBERED_PTP` | none, required when enabled | `CONNECTED_SUBNET`: the client gets the pool's mask and the circuit's gateway as its router (rfc2132 3.3, 3.5). `UNNUMBERED_PTP`: the client gets a /32 and its default route by classless static route option 121 (rfc3442), with the router option beside it for clients that ignore 121. |
| `lease-time` | 60 seconds or more | 3600 | The lease offered when the client asks for none (rfc2131 4.3.1). |
| `renewal-time` | seconds | half the lease | T1, option 58 (rfc2131 4.4.5). |
| `rebinding-time` | seconds | 0.875 of the lease | T2, option 59. |
| `lease-grace` | seconds | unset | How long after its lease expires without renewal a session is kept. Unset, it ends at expiry. |
| `offer-timeout` | 1 second or more | 60 | How long an offered address stays reserved for the client. 60 outlives a REQUEST lost once or twice (clients retransmit at about 4, 8 and 16 seconds, rfc2131 4.1). |
| `decline-hold` | 1 second or more | 600 | How long a declined address is withheld (rfc2131 4.3.3). |
| `domain-name` | string, 1 to 253 | unset | Option 15. |
| `max-hops` | 1 to 16 | 4 | A request whose hops field exceeds this is dropped (rfc1542 4.1.1). |
| `transaction-timeout` | 1 second or more | 10 | `RELAY`, `PROXY`: how long a forwarded request waits for the servers' replies. A reply after it is dropped and counted. |
| `option-82-circuit-id` | format, 1 to 255 | unset | `RELAY`, `PROXY`: our own option 82 sub-option 1, added only to a request that carries no option 82. Unset, not added. |
| `option-82-remote-id` | format, 1 to 255 | unset | Sub-option 2, under the same rules. It must be globally unique (rfc3046 3.2), so it names the client, for example `$mac-address$`. |
| `client-lease` | 60 seconds or more | unset | `PROXY` only, and required there: the lease the client holds, capped at the upstream's remaining lease. `renewal-time` and `rebinding-time` apply to it. |
| `servers/server/address` | IPv4 address, ordered list | - | `RELAY`, `PROXY`: the upstream servers, reached through the user plane in the circuit's instance. At least one under those modes, none under `SERVER`. |

### IPv6 (DHCPv6 and RA)

When the IPv6 half is enabled, every circuit bound to the profile sends
Router Advertisements with the M and O flags set (rfc7084 WAA-6, WPD-4)
and admits clients by DHCPv6. Disabled, the circuit sends no RA and a
Solicit is dropped and counted. Clearing it with sessions up answers
their next Renew with lifetimes 0 (rfc9915 18.3.4) and leaves their
IPv4 forwarding. The RA's link-local source is derived from the
resilience group's virtual MAC.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `enabled` | boolean | false | Serve IPv6 on the profile's circuits. |
| `server-duid` | string, 1 to 128 | none, required when enabled | The identifier of the server's DUID-EN (rfc9915 11.3: type 2, enterprise number 66471, this string): the Server Identifier of every Advertise and Reply. Configured, so it is the same on every control plane replica. |
| `preferred-lifetime` | 60 seconds or more | 3600 | The preferred lifetime of the IA_NA address and the IA_PD prefix. At most `valid-lifetime`. |
| `valid-lifetime` | 60 seconds or more | 7200 | The valid lifetime; the address and prefix are freed when it ends. |
| `renewal-time` | seconds | half the preferred lifetime | T1 on every IA (rfc9915 21.4). Earlier than `rebinding-time` and the preferred lifetime. |
| `rebinding-time` | seconds | 0.8 of the preferred lifetime | T2 on every IA. |
| `rapid-commit` | boolean | true | Answer a Solicit carrying Rapid Commit with a committed Reply (rfc9915 18.3.1). False, every Solicit is answered with an Advertise. |
| `offer-timeout` | 1 second or more | 10 | How long an advertised address or prefix stays reserved for the client. |
| `decline-hold` | 1 second or more | 600 | How long a declined address is withheld (rfc9915 18.3.8). |
| `transaction-timeout` | 1 second or more | 10 | `RELAY`, `PROXY`: how long a forwarded message waits for the servers' Relay-replies. |
| `remote-id` | format, 1 to 255 | unset | `RELAY`, `PROXY`: our own Remote-ID option (rfc4649), with the veesix ::networks enterprise number. |
| `subscriber-id` | format, 1 to 255 | unset | `RELAY`, `PROXY`: our own Subscriber-ID option (rfc4580). |
| `client-link-layer-address` | boolean | true | Add the client's MAC as the Client Link-Layer Address option (rfc6939) at our relay level. |
| `client-lease` | 60 seconds or more | unset | `PROXY` only, and required there: the client's valid lifetime, capped at the upstream's. |
| `ra-interval` | 4 to 1800 seconds | 600 | MaxRtrAdvInterval (rfc4861 6.2.1): unsolicited RAs come at a random point between a third of this and this (between it and itself below 9). |
| `router-lifetime` | 0 to 9000 seconds | 3 x `ra-interval` | The RA's Router Lifetime. 0 advertises no default router; any other value is at least `ra-interval`. |
| `hop-limit` | 0 to 255 | 64 | The RA's Cur Hop Limit; 0 leaves it unspecified. |
| `mtu` | 1280 to 65535 | the circuit's | The RA's MTU option. Unset, the user plane fills the circuit's IPv6 MTU (the port's MTU less its tags). |
| `dns-server` | ordered list, up to 8 | - | The RA's RDNSS option (rfc8106) and DHCPv6's DNS servers option (rfc3646) alike. A local user's or the AAA reply's IPv6 DNS servers override it for DHCPv6. |
| `dns-search` | ordered list of names | - | The RA's DNSSL option and DHCPv6's Domain Search List alike. |
| `servers/server/address` | IPv6 address, ordered list | - | `RELAY`, `PROXY`: the upstream DHCPv6 servers, unicast, with the group's IPv6 gateway as the Relay-forward's link-address and source. At least one under those modes, none under `SERVER`. |

The addresses and prefixes a `SERVER` profile hands out come from the
subscriber profile's `ipv6-pool` and `pd-pool`, see
[Address pools](address-pools.md).

### SLAAC

A subscriber is given a /64 of its own for SLAAC (rfc8273) when the
AAA reply names one (Framed-IPv6-Prefix shorter than /128, or
Framed-IPv6-Pool), the local user does, or the subscriber profile has
a `slaac-pool`. The session is started by DHCPv4 or DHCPv6 as usual and
takes the prefix when it installs, under any mode. A subscriber that
sends no DHCP can start one with a Router Solicitation, see below. From then on the
subscriber is sent its own Router Advertisement, addressed to its MAC
alone: the circuit's RA with one prefix, the autonomous flag set and
the on-link flag clear, with the profile's `preferred-lifetime` and
`valid-lifetime`. Other subscribers of the circuit never see it. The
prefix is routed to the session and any address the subscriber forms in
it is accepted as its source.

The prefix has no lease. It ends with the session, when its last DHCP
lease is released or expires, and the subscriber is sent one last RA
that withdraws it. The RA is repeated every `ra-interval`, or every
third of `preferred-lifetime` if that is shorter, so the prefix never
runs out while the session is up.

The M and O flags stay set, so a CPE still asks DHCPv6 for an address
or a delegated prefix when the profile offers them. A host that takes
no DHCPv6 address uses the /64 and reads DNS from the RA.

### Circuit

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `ipoe-profile` | profile name | unset | The profile every client on the circuit is addressed under, both families. A circuit that punts `DHCPV4` or `DHCPV6` without one refuses every admission and counts it. |
| `untrusted` | boolean | false | See [LDRA and option 82](#ldra-and-option-82). |

The circuit also lists `DHCPV4` and `DHCPV6` in `punt-protocol` for the
families its profile serves; see [Circuits](circuits.md).

## Example

A dual-stack server profile, a relay profile toward two DHCPv4 servers
and one DHCPv6 server that adds option 82 and Remote-ID, and a DHCPv4
proxy, each on a circuit. The relaying circuits use a subscriber
profile with no pools, since the upstream allocates. The one-member
resilience group gives the circuits their gateway addresses, the
DHCPv4 relay its giaddr and the IPv6 half its link-local.

```json
{
  "user-planes": {
    "user-plane": [
      {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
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
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "100.64.0.0/22", "range-start": "100.64.0.10", "range-end": "100.64.3.254", "dns-server": ["9.9.9.9"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes-na", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {"policies": {"policy": [{"config": {"name": "by-mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}}]}},
    "subscriber-profiles": {
      "subscriber-profile": [
        {"config": {"name": "homes", "aaa-policy": "by-mac", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes-na"], "pd-pool": ["homes-pd"]}},
        {"config": {"name": "wholesale", "aaa-policy": "by-mac", "service-profile": "basic"}}
      ]
    },
    "ipoe": {
      "profiles": {
        "profile": [
          {
            "config": {"name": "dual-stack", "mode": "SERVER"},
            "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 3600, "domain-name": "example.net"}},
            "ipv6": {"config": {"enabled": true, "server-duid": "bng-lon-1", "preferred-lifetime": 3600, "valid-lifetime": 7200, "ra-interval": 60, "dns-server": ["2001:db8::53"], "dns-search": ["example.net"]}}
          },
          {
            "config": {"name": "relay", "mode": "RELAY"},
            "ipv4": {
              "config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "option-82-circuit-id": "$port$:$svlan$.$cvlan$", "option-82-remote-id": "$mac-address$"},
              "servers": {"server": [{"config": {"address": "192.0.2.10"}}, {"config": {"address": "192.0.2.11"}}]}
            },
            "ipv6": {
              "config": {"enabled": true, "server-duid": "bng-lon-1", "remote-id": "$mac-address$", "ra-interval": 60},
              "servers": {"server": [{"config": {"address": "2001:db8:53::10"}}]}
            }
          },
          {
            "config": {"name": "proxy", "mode": "PROXY"},
            "ipv4": {
              "config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "client-lease": 600},
              "servers": {"server": [{"config": {"address": "192.0.2.10"}}]}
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
          "config": {"id": "olt1", "unnumbered-interface": "lo-subs", "punt-protocol": ["DHCPV4", "DHCPV6"], "subscriber-profile": "homes", "ipoe-profile": "dual-stack"},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 100}}]}}
        },
        {
          "config": {"id": "olt2-relay", "unnumbered-interface": "lo-subs", "punt-protocol": ["DHCPV4", "DHCPV6"], "subscriber-profile": "wholesale", "ipoe-profile": "relay", "untrusted": true},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 200}}, {"config": {"position": 2, "any": true}}]}}
        },
        {
          "config": {"id": "olt3-proxy", "unnumbered-interface": "lo-subs", "punt-protocol": ["DHCPV4"], "subscriber-profile": "wholesale", "ipoe-profile": "proxy"},
          "handover": {"config": {"parent-type": "PORT", "port": "access0"}, "tags": {"tag": [{"config": {"position": 1, "vid": 300}}]}}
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
osvbng commit -m "IPoE server, relay and proxy"
```

`olt3-proxy` punts only `DHCPV4` because the `proxy` profile serves
IPv4 alone. A complete IPoE setup, with the lab suite that proves it,
is the [IPoE guide](../guides/ipoe.md).

### Impact of a change

Every change in this module is hitless. A session keeps the profile it
was admitted under; renewals take the lease record and the profile's
current `lease-time`. A change under `ipv6` re-renders the circuits' RA
in place. Clearing a family's `enabled` ends that family on live
sessions at the commit and leaves the other forwarding.

### A subscriber with no DHCP

A host that configures itself by SLAAC alone sends no DHCP, only a
Router Solicitation. A circuit that lists `ND_RS` in its
`punt-protocol` starts a session from it. The user plane answers the
solicitation as on any circuit and passes a copy to the control plane,
which admits the subscriber by its MAC through the profile's AAA
policy, as it would a DHCP client, and gives it a /64 as above. With no
SLAAC source for the subscriber no session starts.

Such a session has no lease, so nothing the subscriber sends ends it.
The user plane sends a Neighbor Solicitation for the subscriber's
link-local address every `neighbor-probe-interval`. After
`neighbor-probe-retries` unanswered in a row the session ends with
cause Lost Carrier and the prefix is freed. An idle timeout or a
session timeout from the service profile or RADIUS ends it as well.
DHCPv4 or DHCPv6 from the same subscriber joins the session, and
releasing those leases leaves the session and its prefix in place.

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `neighbor-probe-interval` | 5 to 3600 seconds | 30 | Seconds between the probes of a session a Router Solicitation started. |
| `neighbor-probe-retries` | 1 to 10 | 3 | Unanswered probes in a row that end such a session. |

Both leaves sit under the profile's `ipv6` container and are read only
for sessions a Router Solicitation started. Every user plane of the
circuit's resilience group must support the trigger, or the
solicitation is refused and counted.

## State

| Path | What it holds |
| --- | --- |
| `/subscriber-management/ipoe/statistics/state/counters` | DHCPv4 OFFERs, ACKs, NAKs, RELEASEs and DECLINEs, the relayed OFFERs, ACKs and NAKs, renewals answered locally under `PROXY`, option 82 insertions and forward failures; the same for DHCPv6 (Advertises, Replies, the relayed ones, Releases, Declines, local answers, proxied arms retired, relay options inserted, forward failures); install, inject, grant and bind failures; sessions ended; IPv4 and IPv6 families ended on live sessions; SLAAC prefixes bound; sessions a Router Solicitation started. |
| `/subscriber-management/ipoe/drops` | What the IPoE frontend dropped, by reason, with a count. |
| `/subscriber-management/ipoe/profiles/profile[name=relay]/ipv4/servers/server` | Per upstream server: `last-reply-at`, and `forwarded`, `replies` and `timeouts` under `counters`. The same under `ipv6/servers`. |
| `/subscriber-management/subscribers/subscriber[id=<id>]/state/dhcpv4` | The DHCPv4 facts the session was admitted with: the profile, option 61, the hostname (option 12), the vendor class (option 60), and the access node's agent circuit id and remote id. |
| `/subscriber-management/subscribers/subscriber[id=<id>]/state/dhcpv6` | The profile, the client's DUID, the IA_NA and IA_PD IAIDs, its link-local address, its FQDN hostname and vendor class. |

The server table prints as:

```text
address     last-reply-at
192.0.2.10  -
192.0.2.11  -
```

## What is refused

| Check | Refusal |
| --- | --- |
| `ipoe-families` | A profile with neither family enabled; IPv4 enabled without an `address-model`; IPv6 enabled without a `server-duid`. |
| `ipoe-punt` | A circuit that lists `ND_RS` with a profile that serves no IPv6. A circuit bound to a profile that serves a family it does not punt: `circuit olt1: ipoe profile dual-stack serves ipv6 but punt-protocol lists no DHCPV6`. |
| `dhcpv4-mode` | `RELAY` or `PROXY` with no IPv4 server; `SERVER` with servers; `PROXY` without `client-lease` (`ipoe profile proxy: mode PROXY needs client-lease`); `client-lease` under another mode; an option 82 format with an unknown variable. |
| `dhcpv6-mode` | The same rules for the IPv6 servers, the IPv6 `client-lease`, and the `remote-id` and `subscriber-id` formats. |
| `dhcpv4-timers` | `renewal-time` or `rebinding-time` not earlier than the lease (`lease-time`, or `client-lease` under `PROXY`), or `renewal-time` not earlier than `rebinding-time` (rfc2131 4.4.5): `ipoe profile dual-stack: renewal-time 4000 is not earlier than lease-time 3600 (rfc2131 4.4.5)`. |
| `dhcpv6-timers` | `preferred-lifetime` above `valid-lifetime`; `renewal-time` or `rebinding-time` not earlier than the preferred lifetime; `renewal-time` later than `rebinding-time` (rfc9915 21.4, 21.6). |
| `ipv6-ra` | A `router-lifetime` that is neither 0 nor at least `ra-interval`; a `dns-search` label outside 1 to 63 octets; search names that encode to more than the DNSSL option's 240 octets. |

## Limitations

- A session DHCP started has no liveness check of its own unless BFD
  is enabled for it: see
  [IPoE subscriber liveness](subscriber-bfd.md).
- A Router Solicitation from the unspecified address (`::`) starts no
  session. The host solicits again from its link-local address.
- A session a Router Solicitation started is replaced, with a short
  gap in forwarding, when a DHCP lease first joins it.
- Under `RELAY` and `PROXY`, upstream servers have no priority and no
  dead detection.
- The DHCPv6 relay sends unicast to the servers listed; there is no
  All_DHCP_Servers multicast.
- A subscriber's DHCPv6 message sent straight to a server's address is
  never routed to it. Under `RELAY`, a Request, Renew, Release or
  Decline addressed to one of the circuit's own servers is relayed as
  a multicast one is, so a client that an upstream server sent the
  Server Unicast option renews and releases through the relay. Any
  other such message is dropped and counted (RFC 9915 section 16).
  Under `PROXY` the option is removed from what the client is sent.
- Upstream servers behind one relay that share no lease state can
  move a subscriber's address when its client rebinds: a server that
  does not hold the lease may assign another address, and the first
  Reply is the one the client and the session take (RFC 9915 section
  18.3.5). Give such servers a shared lease database or failover.
- A Relay-forward from an LDRA on a port in no resilience group is
  dropped.
- DHCPv6 replies to a subscriber leave from its resilience group's
  link-local address, as the Router Advertisements do. On a port in
  no group they leave from the gateway's global address, which a CPE
  whose firewall accepts DHCPv6 only from link-local sources drops
  (MikroTik's default does). Put an IPv6 access port in a group, of
  one member if there is one user plane.
