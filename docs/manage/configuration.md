# Configuration

How a change to osvbng's configuration is made, checked, committed,
applied and kept. The CLI, gNMI and NETCONF are three ways into one
YANG datastore in the CP, and everything on this page holds for all
three. The modules and their settings are in the
[Configuration reference](../config/index.md).

## The model

- **Running** is the configuration in force: one tree, with a
  generation number that rises by one with every commit.
- **A candidate** is a private copy of running that one principal (a
  CLI user, a gNMI user, a NETCONF session) edits. Nothing in it
  reaches the dataplane until it is committed.
- **A commit** checks the candidate as a whole, first against the
  schema (types, ranges, references) and then against every
  component's own rules, and either makes it running as the next
  generation or changes nothing. There is no partial commit.
- **The components** of the CP (access, ipam, aaa, routing and the
  rest) each converge their part of the new running tree on what is
  live, the user planes included, and report the generation they
  applied. The CP is converged when every component reports the
  running generation with nothing left to apply.

## A change from the CLI

The example on this page is a one-UP IPoE configuration, committed
whole on an empty CP (`config.json` below):

```json
{
  "user-planes": {"user-plane": [
    {"config": {"name": "up-1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}}
  ]},
  "network-instances": {"network-instance": [
    {"config": {"name": "default", "type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [
      {"config": {"id": "ci-lo0", "user-plane": "up-1", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"], "ipv6-address": ["2001:db8:1::1/64"]}},
      {"config": {"id": "ci-core0", "user-plane": "up-1", "type": "UPLINK", "port": "core0", "ipv4-address": ["10.100.0.1/24"], "ipv6-address": ["2001:db8:ffff::1/64"]}}
    ]}}
  ]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic", "stats-interval": 10}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.1.1.0/24", "range-start": "10.1.1.10", "range-end": "10.1.1.99", "dns-server": ["9.9.9.9"]}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "homes6", "prefix": "2001:db8:2::/64"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "homes-pd", "prefix": "2001:db8:100::/40", "delegated-length": 56}}]},
    "aaa": {
      "policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}]},
      "users": {"user": [
        {"config": {"username": "DEV-1", "enabled": true}},
        {"config": {"username": "DEV-2", "enabled": false}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "aaa-policy": "local", "service-profile": "basic", "ipv4-pool": ["homes"], "ipv6-pool": ["homes6"], "pd-pool": ["homes-pd"]}}]},
    "ipoe": {"profiles": {"profile": [
      {"config": {"name": "dhcp-std", "mode": "SERVER"},
       "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 300}},
       "ipv6": {"config": {"enabled": true, "server-duid": "bng-1", "preferred-lifetime": 60, "valid-lifetime": 120, "ra-interval": 10, "dns-server": ["2001:db8::53"], "dns-search": ["example.net"]}}}
    ]}}
  },
  "access": {
    "circuits": {"circuit": [
      {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 7}}]}}},
      {"config": {"id": "ac-2", "punt-protocol": ["DHCPV4", "DHCPV6"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "ipoe-profile": "dhcp-std"},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
                    "tags": {"tag": [{"config": {"position": 1, "vid": 100, "tpid": "DOT1Q"}}, {"config": {"position": 2, "vid": 8}}]}}}
    ]},
    "resilience-groups": {"resilience-group": [
      {"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "gateway-ipv6-address": ["2001:db8:1::1"], "active-member": "up-1"},
       "members": {"member": [{"config": {"user-plane": "up-1", "logical-port": ["access0"]}}]}}
    ]}
  }
}
```

```
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "first configuration"
```

A change to one leaf, on that configuration:

```
$ osvbng configure
candidate opened at generation 1
$ osvbng set subscriber-management ipv4-pools ipv4-pool homes description "homes in the north"
set /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/description
$ osvbng diff
create /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/description = homes in the north
$ osvbng commit -m "describe the pool"
committed generation 2
```

The words after `set` are the names down the model, a list entry by
its key after the list's name; `?` as the last word lists what may
follow (see [The osvbng CLI](cli.md#words-and-paths)). The leaf's
datastore path, which `diff` prints, works in their place.

`set` on a leaf takes the bare value, typed against the schema built
into the CLI before anything is sent. `set` on a container, a list
entry or `/` takes a JSON document and merges it into the candidate:
what the document leaves out stays as it was. To replace the whole
tree, delete it first in the same candidate:

```
osvbng configure
osvbng delete /
osvbng set / "$(cat config.json)"
osvbng diff
osvbng commit -m "replace the configuration"
```

A leaf that holds several values, such as an interface's addresses,
is changed one value at a time. `set` adds the value and leaves the
others; `delete` with the value removes that one; `delete` of the
leaf removes them all:

```
$ osvbng set network-instances network-instance default interfaces interface ci-lo0 ipv4-address 10.1.2.1/24
$ osvbng delete network-instances network-instance default interfaces interface ci-lo0 ipv4-address 10.1.2.1/24
```

In a path the one value is written in brackets after a dot,
`.../config/ipv4-address[.=10.1.2.1/24]`. A key or a value in brackets
may hold a `/`. Only `]` and `\` are
written with a backslash before them.

A commit of a candidate that changes nothing says so and makes no
generation:

```
$ osvbng commit -m "nothing new"
nothing to commit: generation 2 is unchanged
```

`discard` drops the candidate. The full command set is on
[The osvbng CLI](cli.md).

## Impact classes

Every change is classified by what applying it costs the dataplane:

| Class | Meaning | Commit |
| --- | --- | --- |
| `hitless` | Applied in place; forwarding never pauses | Commits |
| `entity-disruptive` | The named entities (a circuit and its sessions, for example) drop and re-establish | Refused unless acknowledged |
| `dataplane-restart` | A launch setting of a user plane's dataplane; it takes effect only when that dataplane restarts, so the commit stages it | Refused unless acknowledged |

`diff` shows the class and the entity of every change that is not
hitless, and a commit that carries one is refused with the list of
what would drop, so the decision is made with the facts:

```
$ osvbng configure
candidate opened at generation 2
$ osvbng set '/access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid' 9
set /access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid
$ osvbng diff
update /access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid = 9 (was 7)  [entity-disruptive: circuit ac-1]
$ osvbng commit -m "move ac-1"
osvbng: FailedPrecondition: commit carries entity-disruptive changes not acknowledged: /access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid (entity-disruptive: circuit ac-1)
$ osvbng commit -acknowledge entity-disruptive -m "move ac-1 to vlan 9"
committed generation 3
```

The refused commit keeps the candidate, so it can be acknowledged or
discarded. Nothing is acknowledged by default, on any frontend: gNMI
carries the acknowledgement in a Set extension ([gNMI](gnmi.md)) and
NETCONF in its commit options ([NETCONF](netconf.md)).

### Staged changes and the dataplane restart

A `dataplane-restart` change (a user plane's `dataplane/config`:
workers, packet buffers, heap, statistics memory, the profile) is
committed into running and staged. The user plane keeps running on its
old settings and reports `pending-dataplane-restart` until a dataplane
started with the new ones runs:

```
$ osvbng configure
candidate opened at generation 3
$ osvbng set '/user-planes/user-plane[name=up-1]/dataplane/config/workers' 2
set /user-planes/user-plane[name=up-1]/dataplane/config/workers
$ osvbng diff
create /user-planes/user-plane[name=up-1]/dataplane/config/workers = 2  [dataplane-restart: user-plane up-1]
$ osvbng commit -acknowledge dataplane-restart -m "two workers"
committed generation 4
```

The restart is an operator action on the user plane,
`restart-dataplane`. It is refused for a UP that forwards (a
resilience group it reports active, or a circuit outside every group)
unless `acknowledge-disruption` is set, so switch its groups to
another member first. It answers when the UP reports its new
dataplane life. The CLI has no verb for it in this release; it is a
YANG action, invoked over NETCONF:

```xml
<rpc message-id="4" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <action xmlns="urn:ietf:params:xml:ns:yang:1">
    <user-planes xmlns="urn:v6n:osvbng:user-planes">
      <user-plane>
        <name>up-1</name>
        <restart-dataplane>
          <message>two workers</message>
        </restart-dataplane>
      </user-plane>
    </user-planes>
  </action>
</rpc>
```

or over the `osvbng.mi.v1.ManagementService/Action` gRPC method on the
gNMI listener
([api/proto/osvbng/mi/v1/mi.proto](https://github.com/veesix-networks/osvbng/blob/main/api/proto/osvbng/mi/v1/mi.proto)).
A UP whose launch settings are committed before it first starts needs
no restart: it launches with them. That is why the deploy guides
commit the configuration before the UP's first start.

### What a dataplane restart costs

A restart, yours or after a crash, stops forwarding on that user plane
for as long as its dataplane is away, well under a second on the lab.
The routing stack does not see it. The kernel interfaces FRR runs on
stay in place with their addresses and routes, and their links stay
up, so no OSPF adjacency, LDP session or BGP session is reset: their
packets go unanswered for that moment and they carry on. The sessions
are put back from the user plane's own record and the kernel's routes
are read again.

Two limits:

- A protocol timer of yours that is shorter than the restart fires as
  you configured it. BFD at a few hundred milliseconds will declare
  its neighbour down.
- A dataplane that cannot be started, or that dies again within two
  minutes of starting, is treated as failed, not restarting. The user
  plane lets the links of its kernel interfaces go down, FRR withdraws
  as for any dead link, and a resilience group moves to another member
  by `promote-on-isolation`. The user plane keeps trying to start its
  dataplane and its links return with it.

## Two people at once

Each principal has its own candidate, opened at the generation running
then. A second `configure` by the same principal is refused while its
candidate is open:

```
$ osvbng configure
osvbng: FailedPrecondition: local already holds a candidate opened at generation 2; commit or discard it
```

When another principal commits first, a candidate opened before that
commit is refused at its commit (`Aborted`) and kept: `diff` it,
`discard` it and start again from the new running. Nothing is merged
behind anyone's back.

A NETCONF session can lock running. While it holds the lock, every
other commit (gNMI, the CLI, other NETCONF sessions) is refused, until
the session unlocks or ends.

## Confirmed commits

gNMI's commit-confirmed extension and NETCONF's `:confirmed-commit`
commit a change with a timer: unless it is confirmed before the timer
runs out, the CP reverts it by committing the previous tree as a new
generation (principal `system`). With gnmic, as an example of a gNMI
client:

```
gnmic -a 127.0.0.1:9339 --insecure set \
  --update-path '/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/description' \
  --update-value '"trial"' --commit-request --commit-id c1 --rollback-duration 30s
gnmic -a 127.0.0.1:9339 --insecure set --commit-confirm --commit-id c1
```

While a confirmed commit is pending, other changes are refused until
it is confirmed or cancelled. The CLI has no confirmed commit.

## Generations and history

Each generation records its number, the principal, the frontend
(`mi` for the CLI, `gnmi`, `netconf`, `datastore` for the CP's own
revert), the message and the time. Every commit, refused commit and
candidate opened is a line in the CP's log (here without the `time`
field):

```
{"level":"INFO","msg":"configuration committed","generation":1,"principal":"local","frontend":"mi","changes":14,"staged":0,"confirmed":false}
{"level":"INFO","msg":"committed","principal":"local","frontend":"mi","generation":1,"message":"docs example"}
```

The CP keeps the last `-config-retain` generations (50 by default) in
its store. There is no rollback command in this release. To go back,
commit the earlier tree again, which makes it a new generation. With
the file store, each generation is `config/gen-<number>.json` under
the CP's data directory, the tree base64-encoded in its `Tree` field:

```
jq -r .Tree /data/config/gen-00000000000000000001.json | base64 -d > gen1.json
osvbng configure
osvbng delete /
osvbng set / "$(cat gen1.json)"
osvbng diff
osvbng commit -m "back to generation 1"
```

The running tree, for a backup or for review, is a gNMI Get of type
CONFIG at `/` (`gnmic ... get --type config --path / -e json_ietf`) or
a NETCONF `<get-config>` of running.

## Where generations are stored

`-config-store` chooses the store, and every CP in one deployment uses
the same one:

| Store | Where | Used by |
| --- | --- | --- |
| `file` (default) | One JSON file per generation under `<-data>/config`, written to a temporary file, synced and renamed | One box under Docker Compose, bare metal |
| `kubernetes` | One Secret per generation, `<instance>-gen-<n>` in the pod's namespace (`-config-instance`, default `osvbng-cp`), gzipped; a generation over 1 MiB gzipped fails its commit | The Helm chart |
| `journal` | Records in the CP's journal, so journal shipping carries them to the follower | A pair of boxes (`-lease pair` requires it) |

The configuration is apart from the journal of sessions: with the
file store a lost journal does not lose the configuration.

`-config-seed <file>` names a JSON tree committed as generation 1
when the store holds none, through the same checks as any commit, and
ignored once a generation exists. The Helm chart's `config.seed` is
this flag. The seed acknowledges every impact class, since an empty
store has nothing to disrupt.

## Convergence

```
$ osvbng show components
name                   applied-generation  desired-generation  last-diff-size  runs  failures  last-error
aaa                    1                   1                   0               2     0         -
access                 1                   1                   0               3     0         -
...
user-planes            1                   1                   0               3     0         -
$ osvbng show /system/state
converged: true
replica
  role: SINGLE
```

A component that failed to apply shows it in `failures` and
`last-error`, and retries with backoff. `/system/state/converged` is
true when every component reports the running generation with an empty
diff. Each component also re-runs periodically without a commit, so
drift on a user plane is repaired. A user plane's own convergence is
`show user-planes`: `applied-generation` equal to `mirror-generation`
once the UP has applied what the CP placed on it.

## Limitations

- No rollback command and no history view; the generations are in the
  store (above).
- The CLI has no confirmed commit and no verb for `restart-dataplane`.
- A NETCONF lock is the only lock on running; there is no exclusive
  CLI mode.
