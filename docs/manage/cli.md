# The osvbng CLI

`osvbng` is the command-line client of the control plane. It reads
state, edits the configuration and runs operator actions, each command
one call to the CP's gNMI listener. It computes nothing itself: the
tables, the diffs and every refusal are the CP's answer, laid out
against the YANG schema built into the binary. It replaces v0's
`osvbngcli`.

The CLI is in the CP image (`docker compose exec cp osvbng ...`,
`kubectl exec osvbng-cp-0 -- osvbng ...`) and is published as a binary
on each GitHub release, for use from another machine.

## Connecting

```
osvbng [-addr host:port] [-ca file] [-server-name name] [-token-file file | -user name] [-cert file -key file] <command>
```

| Flag | Default | What it does |
| --- | --- | --- |
| `-addr` | `127.0.0.1:9339` | The CP's gNMI listener |
| `-ca` | - | A PEM file to verify the CP's certificate against. With it, the connection is TLS |
| `-server-name` | - | The name the CP's certificate is checked for |
| `-token-file` | - | A file holding a bearer token from the CP's credentials file |
| `-user` | - | A username sent alone, which the CP accepts only behind a client certificate it verified |
| `-cert`, `-key` | - | The client certificate and its key |

With no `-ca`, an address on loopback is the CP's plaintext listener
(`-gnmi-insecure-loopback`), which needs no credentials and is how the
deploy guides run it. Any other address is TLS, and a token, a username
or a certificate never travels in plaintext. Against a CP with TLS and
a credentials file:

```
$ osvbng -addr 127.0.0.1:9339 -ca ca.pem -server-name osvbng-cp -token-file token show replica
role: SINGLE
$ osvbng -addr 127.0.0.1:9339 -ca ca.pem -server-name osvbng-cp show replica
osvbng: Unauthenticated: no credentials in metadata
```

Setting up the CP's TLS and credentials is on [gNMI](gnmi.md).

The exit code is 0 for an answer, 1 for a refusal or an error, 2 for a
usage error.

## Commands

| Command | What it does |
| --- | --- |
| `show <words>` | The state the words name: a table for a list, a tree for anything else |
| `show <list> [-where <leaf> <value>] [-all]` | A list prints its first 1000 rows and says how many it holds. `-where` keeps the rows whose leaf is the value, `-all` prints every row: see [A large list](#a-large-list) |
| `show <view> [-over <time>]` | A named view: `components`, `pools`, `radius`, `replica`, `srg`, `subscribers`, `user-planes`, `workers`. With `-over 10s` it is read twice, ten seconds apart, and each counter is what it rose by |
| `show osvbng-show:/<show>[user-plane=<name>]` | A user plane's own show, as its dataplane or routing stack answers it |
| `watch <path>` | Streams the changes under the path |
| `clear subscriber <id> [-m text]` | Ends the session (Admin Reset) |
| `clear circuit <id> [-m text]` | Ends every session on the circuit and releases its bindings |
| `announce <group> [-m text]` | Re-announces the group's gateways from its active members |
| `nat reverse <address> <port>` | The subscriber behind a CGNAT outside address and port |
| `request <words> <action> [<input> <value>]... [-m text]` | Runs any action of the model on the node the words name |
| `configure` | Opens a candidate configuration, a copy of running |
| `set <words> <value>` | Sets a leaf to the value, adds one value to a leaf that holds several, or merges a JSON document into a node, in the candidate; with no value after a list entry, makes the entry |
| `delete <words> [value]` | Removes the node from the candidate, or the one value of a leaf that holds several |
| `show`, `set` or `delete <words> ?` | What may come next, with what it is and its description |
| `diff` | The candidate's changes against running, with their impact |
| `commit [-m text] [-acknowledge class]...` | Makes the candidate running; a disruptive class must be acknowledged |
| `discard` | Drops the candidate |
| `support-capture [flags] <file>` | Writes what someone who helps you needs to one file: see [Support capture](support-capture.md) |
| `pack install`, `list`, `show`, `remove` | Packs of aliases, shorter words of your own: see [CLI packs](cli-packs.md) |
| `help` | The usage text |

## Words and paths

A node is named by the words down the model, from the top: a
container by its name, a list entry by the list's name and then its
key, a leaf by its name.

```
$ osvbng set network-instances network-instance default interfaces interface lo-subs mtu 1400
set /network-instances/network-instance[name=default]/interfaces/interface[id=lo-subs]/config/mtu
$ osvbng show subscriber-management ipv4-pools ipv4-pool homes free
90
```

The model keeps what is set in a `config` container and what is read
in a `state` container at every node. Neither is typed: `set` and
`delete` write the node's configuration, `show` reads its state. A
list with two keys takes both, in the order `?` gives them. A value
with a space in it is quoted for the shell.

`?` as the last word prints what may follow, and sends nothing:

```
$ osvbng set network-instances network-instance default interfaces interface lo-subs ?
enabled       true or false  Admin state; an interface is up unless an operator says otherwise, so the default is the operational need.
ipv4-address  values: string  IPv4 addresses with prefix length.
ipv6-address  values: string  IPv6 addresses with prefix length.
mpls-enabled  true or false  Enable MPLS on the interface.
mtu           uint16 68..9216  The L3 MTU.
port          string of length 1..63  The logical port an UPLINK rides; must be a port of the user-plane.
type          one of LOOPBACK, UPLINK  The interface kind.
user-plane    string of length 1..63  The UP that holds this interface.
vlan          uint16 1..4094  The 802.1Q tag of an UPLINK sub-interface.
$ osvbng set network-instances network-instance default interfaces interface lo-subs type ?
<value>  one of LOOPBACK, UPLINK  The interface kind.
```

A word the node does not have is refused before anything is sent,
with what it does have:

```
$ osvbng set network-instances network-instance default mtu 1400
osvbng: network-instances network-instance default has no "mtu": it takes description, interfaces, protocols, type
```

A view's name is looked up first: `show user-planes` is the view, and
`show user-planes user-plane up-1` is that entry's tree. Where a node
has a state leaf and a container of one name (a user plane's
`dataplane`), the word is the container's, and the leaf is read in
the entry's own show or by its path.

The words are the model's and are long in places. A
[pack](cli-packs.md) gives them shorter names of your own, such as
`set interface lo-subs mtu 1400`.

An argument that begins with a slash is a datastore path instead, the
form `diff` prints and scripts use: `/access/circuits/circuit[id=ac-1]`,
list keys in brackets, `config` and `state` spelled. Quote it in the
shell. Both forms name the same node and may be mixed freely.

The output below is from CPs running the configurations on
[Configuration](configuration.md) and
[A resilient pair](../guides/resilient-pair.md), with no user plane
connected.

## show

`show` with no argument lists the views:

```
$ osvbng show
components, pools, radius, replica, srg, subscribers, user-planes, workers
```

A view is a list printed with chosen columns:

| View | Path | Columns |
| --- | --- | --- |
| `subscribers` | `/subscriber-management/subscribers/subscriber` | id, access-protocol, status, circuit, username, mac-address, ipv4-address, resilience-group, forwarding-member, established-at |
| `srg` | `/access/resilience-groups/resilience-group/members/member` | resilience-group, user-plane, requested-state, operational-state, condition, detail |
| `user-planes` | `/user-planes/user-plane` | name, associated, dataplane, applied-generation, mirror-generation, desired-generation, last-audit-clean, pending-dataplane-restart, refused-entities, host-findings; then each thing a user plane refuses with its reason, and the devices it can carry a port on |
| `workers` | `/user-planes/user-plane/load` | each worker, each receive queue, what each port lost and the packet memory: see [Monitoring](monitoring.md#how-a-user-plane-shares-its-work) |
| `pools` | the IPv4, IPv6 and PD pools | name, prefix, network-instance, resilience-group, allocated, free |
| `radius` | the RADIUS servers of every server group | the server, its ports, dead-since and its request counters |
| `components` | `/system/components/component` | name, applied-generation, desired-generation, last-diff-size, runs, failures, last-error |
| `replica` | `/system/state/replica` | printed as a tree |

```
$ osvbng show pools
ipv4-pool
name   prefix       network-instance  resilience-group  allocated  free
homes  10.1.1.0/24  -                 srg-1             0          241

ipv6-pool
name    prefix           network-instance  resilience-group  allocated  free
homes6  2001:db8:2::/64  -                 srg-1             0          4294967295

pd-pool
name         prefix             network-instance  resilience-group  allocated  free
homes-pd     2001:db8:200::/40  -                 srg-1             0          65536
homes-slaac  2001:db8:3::/48    -                 srg-1             0          65536
$ osvbng show srg
resilience-group  user-plane  requested-state  operational-state  condition  detail
srg-1             up-1        ACTIVE           -                  -          -
srg-1             up-2        BACKUP           -                  -          -
```

An empty cell is `-`: here the members have not connected, so they
report no operational state. Any other path prints the state under it
as a tree, the configuration re-exported in each `state` container
beside what the CP adds:

```
$ osvbng show '/access/circuits/circuit[id=ac-ipoe]'
state
  id: ac-ipoe
  enabled: true
  unnumbered-interface: lo-subs
  punt-protocol: DHCPV4,DHCPV6
  untrusted: false
  ipoe-profile: dhcp-std
  subscriber-profile: homes-ipoe
handover
  state
    parent-type: PORT
    port: access0
  tags
    tag[position=1]
      state
        position: 1
        vid: 200
        any: false
$ osvbng show /system/state
converged: true
replica
  role: SINGLE
```

A container that holds nothing yet prints nothing and exits 0, as a
list with no entries prints its header alone:
`osvbng show /subscriber-management/l2tp/dead-peers` with no dead peer
is an empty answer. An entry named by its key that does not exist, and
a leaf with no value, are `NotFound`.

A path the schema does not have is refused before anything is sent:

```
$ osvbng show /nosuch
osvbng: /nosuch names nothing in the schema
```

### A large list

A show of a list prints its first 1000 rows, in the order of the
list's key. When the list holds more, a line under the table says how
many, and how to see the rest:

```
$ osvbng show subscribers
id                      access-protocol  status       circuit  ...
sess-ac-1-020000000001  IPOE             ESTABLISHED  ac-1     ...
...
1000 of 50000 rows; -where <leaf> <value> narrows the list, -all prints every row
```

`-where` names one column and a value. The control plane keeps the
rows whose leaf is that value, or begins with it when the value ends
in `*`, and the first 1000 of those are printed:

```
$ osvbng show subscribers -where circuit olt1-pon3
$ osvbng show subscribers -where username 'alice*'
$ osvbng show subscribers -where id sess-ac-1-020000000001
```

The leaf is any column `show` prints for the list, or a path below the
entry's state as a view's columns are written (`counters/in-octets`).
One leaf and one value. A row is matched on the leaf's text as a table
prints it, so a time is its date: `-where established-at '2027-01-02T*'`.

`-all` prints every row, or with `-where` every row that matches:

```
$ osvbng show subscribers -all
$ osvbng show subscribers -where forwarding-member up-2 -all
```

The flags apply to a list by its view, its words or its path, and may
stand before or after it.

The control plane sends the table itself: for each session, the text
of the columns asked for, read straight from the session's record. The
CLI prints each page as it arrives, so the first rows appear at once
and neither end holds the list. Column widths are the first page's; a
longer value on a later page moves its own line.

On the lab's hardware (a 2.2 GHz Xeon Gold 5120), with IPoE sessions up
and a release build:

| Sessions | `show subscribers` | `show subscribers -all` | Control plane CPU for `-all` |
| --- | --- | --- | --- |
| 5,000 | 0.02 s | 0.03 s | 0.01 s |
| 50,000 | 0.03 s | 0.08 s | 0.13 s |

Those are the CLI run beside the control plane with its output
discarded. Run through `docker exec` in the control plane's container,
every command takes 0.07 s more before it does anything, and the
50,000 rows take 0.16 s. Printed to a terminal, the terminal decides.
The control plane's memory is the same before and after. Before 1.4.0
the show of 50,000 sessions took 12.5 s and 20 CPU-seconds, and three
of them grew the control plane by 1.4 GiB.

`-where` filters inside the control plane, which reads every session
to test it: narrowing a list of 50,000 costs about what printing it
does. To read one subscriber you know, name its
entry, which reads that session alone:

```
$ osvbng show '/subscriber-management/subscribers/subscriber[id=sess-ac-1-020000000001]'
```

A list inside another list's entries (the members of every resilience
group, the devices of every user plane) is small and is always printed
whole; `-where` is refused there. A show of a container above a large
list (`show /subscriber-management/subscribers`) prints a tree of
everything under it and is not bounded: show the list.

gNMI and NETCONF are unchanged. A Get of the list answers all of it in
one reply, as the protocols require.

### A user plane's shows

`osvbng-show:` reads a show from one user plane, passed through as its
dataplane or routing stack answers it rather than from the YANG model.
The shows are `bgp-summary`, `bgp-neighbors`, `ospf-neighbors`,
`ospfv3-neighbors` and `ldp-neighbors` (the routing stack's, with an
optional `network-instance` key; none is the default instance, the
only one LDP runs in), and `srg`,
`pppoe-sessions`, `pppoe-groups`, `errors` and `punt` (the
dataplane's):

```
osvbng show 'osvbng-show:/bgp-summary[user-plane=up-1]'
osvbng show 'osvbng-show:/errors[user-plane=up-1]'
```

The user plane must be connected, and the show must be one of these:

```
$ osvbng show 'osvbng-show:/srg[user-plane=up-1]'
osvbng: Unavailable: show: up-1 is not associated
$ osvbng show 'osvbng-show:/nosuch[user-plane=up-1]'
osvbng: Unavailable: show: unknown show "nosuch"
```

## watch

`watch` opens an on-change subscription and prints a line per changed
leaf, with the time, the path and the value, until it is interrupted.
A commit seen by `watch /system/components` (trimmed):

```
$ osvbng watch /system/components
2026-12-08T10:33:17.433740471Z /system/components/component[name=aaa]/state/applied-generation 4
...
2026-12-08T10:33:19.260193897Z /system/components/component[name=aaa]/state/applied-generation 5
```

## Configuration commands

`configure`, `set`, `delete`, `diff`, `commit` and `discard` work on a
candidate held in the CP under the connection's principal, so a
sequence of commands from separate shells is one transaction. Their
use, the impact classes and the acknowledgements are on
[Configuration](configuration.md). The CLI types a leaf's value
against its schema before the call:

```
$ osvbng set '/access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid' nine
osvbng: vid takes a number (uint16), not "nine"
```

With no candidate open, `diff`, `commit` and `discard` are refused:

```
$ osvbng diff
osvbng: FailedPrecondition: no candidate is open; configure first
```

## Actions

`clear`, `announce` and `nat reverse` run YANG actions on the CP, each
recorded on the CP's audit log line with the principal and the `-m`
message.

- `clear subscriber <id>` ends one session, with Admin Reset as its
  terminate cause; the id is the `id` column of `show subscribers`.
- `clear circuit <id>` ends every session on the circuit and releases
  its address bindings, and prints how many of each.
- `announce <group>` sends the group's gateway announcement again from
  its active member. It is refused when no member holds the group
  active:

    ```
    $ osvbng announce srg-1 -m test
    osvbng: FailedPrecondition: group srg-1: no member holds the group active
    ```

- `nat reverse <address> <port>` names the subscriber behind a CGNAT
  outside address and port (RFC 7422); see [CGNAT](../config/cgnat.md).

`clear`, `announce` and `nat reverse` are short names for four
actions. `request` runs any action the model has, on the node its
words name, with the action's input as a leaf and its value:

```
$ osvbng request user-planes user-plane up-1 restart-dataplane acknowledge-disruption true -m "two workers"
dataplane-epoch: 2
pending-dataplane-restart: false
$ osvbng request subscriber-management l2tp tunnels tunnel l2tp-123c56975d7dca95 clear
```

`?` lists what a node can be asked to do, and an action's input:

```
$ osvbng request user-planes user-plane up-1 ?
restart-dataplane  action  Restarts the UP's dataplane so it starts with the launch settings the UP holds (ADR 0049).
$ osvbng request user-planes user-plane up-1 restart-dataplane ?
acknowledge-disruption  true or false  Restart even though the UP forwards: what it carries stops forwarding until the new dataplane is programmed.
message                 string  Why, for the audit line; never acted on.
```

`request ?` alone lists the parts of the model that hold an action.
`-m` is the action's message, recorded on the CP's audit line.

An action on something absent is refused by the CP:

```
$ osvbng clear subscriber 42 -m test
osvbng: NotFound: /subscriber-management/subscribers/subscriber[id=42] does not exist in the operational state (rfc8342 6.2)
```

The dataplane restart and the resilience groups' `rebalance` are YANG
actions without a CLI verb in this release; NETCONF invokes them (see
[Configuration](configuration.md)).

## What is proven

[tests/27-cli-config](https://github.com/veesix-networks/osvbng/tree/main/tests/27-cli-config)
runs the configuration commands over TLS with two principals: the
help, a whole configuration committed, a set and a discard, a second
`configure` refused, another principal's stale candidate refused, a
disruptive change refused until acknowledged, values the schema
refuses never reaching the CP, and the principal and frontend on every
generation.
[tests/28-gnmi-subscribers](https://github.com/veesix-networks/osvbng/tree/main/tests/28-gnmi-subscribers)
lists fifty sessions with `show subscribers`, and tests/03 and tests/10
run `show srg` and `announce` across switchovers.
[tests/19-reconnect-storm](https://github.com/veesix-networks/osvbng/tree/main/tests/19-reconnect-storm)
holds 4000 sessions and shows them: the first 1000 with the line under
them, every one with `-all` and each once, `-where` by a value and by
how it begins, and a gNMI Get of the list still whole.
