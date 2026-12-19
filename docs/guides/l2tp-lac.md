# L2TP LAC

One user plane is an L2TP access concentrator. PPPoE subscribers are
authenticated here, then their PPP sessions are handed to an LNS
through L2TP tunnels; the LNS gives them their addresses. Three
circuits on one access port, each bound to its own tunnel set, show
the three common cases:

- `ac-lac` (S-VLAN 100, C-VLAN 7): one LNS, no tunnel secret.
- `ac-auth` (100.8): one LNS with a tunnel secret, so both ends
  challenge each other.
- `ac-dead` (100.9): two LNSs by preference. The first does not
  answer; sessions move to the second and the first is skipped for
  its dead time.

```text
  PPPoE subscribers                  up-1                          LNSs
                +--------------------------------------+
  -- S100 C7 ---| access0                        core0 |---- 10.100.0.10  lns-1
  -- S100 C8 ---|  tunnel source 192.0.2.1 (srg-1)     |---- 10.100.0.11  lns-2, secret
  -- S100 C9 ---|                                      |---- 10.100.0.99  (silent), 10.100.0.12 lns-3
                +--------------------------------------+
```

## The configuration

```json
{
  "user-planes": {
    "user-plane": [{"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}]
  },
  "network-instances": {
    "network-instance": [
      {
        "config": {"name": "default", "type": "DEFAULT_INSTANCE"},
        "interfaces": {
          "interface": [
            {"config": {"id": "lo-subs", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}},
            {
              "config": {"id": "core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.0.1/24"]}
            }
          ]
        }
      }
    ]
  },
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99"}}]},
    "aaa": {
      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
      "users": {
        "user": [
          {"config": {"username": "user1", "enabled": true, "password": "test"}},
          {"config": {"username": "user2", "enabled": true, "password": "test"}}
        ]
      }
    },
    "subscriber-profiles": {
      "subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"]}}]
    },
    "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std", "ac-name": "bng-1", "echo-interval": 5, "echo-misses": 3}}]}},
    "l2tp": {
      "tunnel-profiles": {
        "tunnel-profile": [
          {
            "config": {
              "name": "lac",
              "host-name": "bng-1-lac",
              "max-retransmissions-not-established": 2,
              "dead-time": 30,
              "calling-number-format": "$mac-address$",
              "called-number-format": "$svlan$.$cvlan$",
              "sub-address-format": "$remote-id$",
              "tx-connect-speed": 100000000,
              "rx-connect-speed": 20000000
            }
          }
        ]
      },
      "tunnel-sets": {
        "tunnel-set": [
          {
            "config": {"name": "lns-plain"},
            "tunnels": {"tunnel": [{"config": {"name": "lns-1", "server-endpoint": "10.100.0.10"}}]}
          },
          {
            "config": {"name": "lns-auth"},
            "tunnels": {"tunnel": [{"config": {"name": "lns-2", "server-endpoint": "10.100.0.11", "secret": "tunnel-secret"}}]}
          },
          {
            "config": {"name": "lns-dead"},
            "tunnels": {
              "tunnel": [
                {"config": {"name": "silent", "server-endpoint": "10.100.0.99", "preference": 1}},
                {"config": {"name": "lns-3", "server-endpoint": "10.100.0.12", "preference": 2}}
              ]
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
          "config": {
            "id": "ac-lac",
            "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "pppoe-profile": "ppp-std"
          },
          "lac": {"config": {"tunnel-profile": "lac", "network-instance": "default", "tunnel-set": "lns-plain"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}
          }
        },
        {
          "config": {
            "id": "ac-auth",
            "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "pppoe-profile": "ppp-std"
          },
          "lac": {"config": {"tunnel-profile": "lac", "network-instance": "default", "tunnel-set": "lns-auth"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 8}}]}
          }
        },
        {
          "config": {
            "id": "ac-dead",
            "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"],
            "unnumbered-interface": "lo-subs",
            "subscriber-profile": "homes",
            "pppoe-profile": "ppp-std"
          },
          "lac": {"config": {"tunnel-profile": "lac", "network-instance": "default", "tunnel-set": "lns-dead"}},
          "handover": {
            "config": {"parent-type": "PORT", "port": "access0"},
            "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 9}}]}
          }
        }
      ]
    },
    "resilience-groups": {
      "resilience-group": [
        {
          "config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up-1"},
          "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "192.0.2.1"}}]},
          "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}
        }
      ]
    }
  }
}
```

```
osvbng configure
osvbng set / "$(cat l2tp-lac.json)"
osvbng commit -m "l2tp lac"
```

## The parts

### PPPoE and AAA

The circuits are ordinary PPPoE circuits: `ppp-std` answers
discovery, and the policy `local` authenticates by the PAP or CHAP
peer name against the local users. A subscriber is authenticated on
the LAC before anything is tunnelled. The LAC answers PAP or CHAP
itself once the LNS has acknowledged the call; from then the user
plane bridges every PPP frame of the session into the tunnel.

### The LAC binding

Each circuit's `lac` container makes it a LAC: `tunnel-profile` is
how its tunnels run, `network-instance` is where they are opened, and
`tunnel-set` is the set every session is tunnelled by. Here the set
comes from the circuit; a RADIUS Access-Accept's tunnel attributes
or a local user's `tunnel-set` would win over it (see
[L2TP](../config/l2tp.md#lac)).

### The tunnel source

No tunnel address is configured on the LAC. The tunnel's source is
the local address of the circuit's resilience group in the binding's
instance: `srg-1`'s 192.0.2.1 in `default`. It moves with the group.

### The tunnel profile

`lac` sends Host Name `bng-1-lac`. Its number formats put the
subscriber's MAC in the Calling Number, the tags in the Called Number
and the Agent-Remote-Id in the Sub-Address. The connect speeds are
sent in the ICCN when the access line gave none, and are required on
a LAC's profile. `max-retransmissions-not-established` 2 gives up on
a silent LNS after 7 seconds instead of 47, and `dead-time` 30 skips
it for 30 seconds afterwards.

### The tunnel sets

`lns-plain` and `lns-auth` hold one LNS each; `lns-auth`'s entry has
the tunnel secret `tunnel-secret`, so the LAC challenges the LNS and
answers its challenge, and hides the proxy authentication AVPs.
`lns-dead` tries 10.100.0.99 at preference 1, then 10.100.0.12 at
preference 2.

## Check it works

```
osvbng show subscribers
osvbng show /subscriber-management/l2tp/tunnels
osvbng show /subscriber-management/l2tp/dead-peers
osvbng show /subscriber-management/l2tp/statistics
osvbng show /subscriber-management/subscribers/subscriber[id=<id>]/state/l2tp
```

Each tunnel is `ESTABLISHED` with role `LAC`, local address
192.0.2.1 and the LNS as peer; its `sessions` counts the calls on it.
A second subscriber on the same set is a second call on the same
tunnel, not a second tunnel. A session's `l2tp` state shows its
tunnel, both session ids, the Call Serial Number and the numbers
sent. After the first session on `ac-dead`, 10.100.0.99 is listed in
`dead-peers` with reason `RETRANSMISSION_EXHAUSTED`, and the next
session goes straight to lns-3.

A PADT from the subscriber sends a CDN to the LNS; a CDN or StopCCN
from the LNS ends the session with a PADT to the subscriber.
`clear` on a tunnel (`/subscriber-management/l2tp/tunnels/tunnel[id=<id>]/clear`)
closes it and every session on it.

The lab suite
[74-guide-l2tp-lac](https://github.com/veesix-networks/osvbng/tree/main/tests/74-guide-l2tp-lac)
follows this page: it commits the configuration above as printed, with
the commands above, and reads what this section says through the
commands it names, with bngblaster as the subscribers and the three
LNSs. The same suite then builds this configuration
a second way, as an engineer at the CLI would: a command at a time
from `walk.txt` beside it, first in order with a commit a step, then
three times with a person's detours chosen by a seed (a mistyped
word, a value of the wrong type, a wrong value noticed and fixed, `?`
part way down a command, a discard, a step committed ahead of the one
it needs). Each run must end at exactly the configuration above, and
the box it built must serve its subscribers. [45-l2tp-lac](https://github.com/veesix-networks/osvbng/tree/main/tests/45-l2tp-lac)
proves the protocol in depth, message by message, on a configuration
of the same shape. Suite
47-l2tp-radius proves the tunnel sets from RADIUS, and
48-l2tp-switchover a switchover with tunnels up.
