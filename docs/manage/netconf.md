# NETCONF

The control plane serves NETCONF over SSH (RFC 6241, RFC 6242) for an
element management system. It edits the same datastore as the CLI and
gNMI and reads the same operational state; what a commit does is on
[Configuration](configuration.md). This page is what an EMS integrator
needs to know.

## Turning it on

NETCONF is off until the CP is given an SSH host key:

| Flag | Default | What it does |
| --- | --- | --- |
| `-netconf-host-key` | - | The SSH host key, a PEM private key. Without it the listener is off |
| `-netconf-listen` | `:830` | The listen address |
| `-netconf-users` | - | Password users: a file of `user:password` lines, the same format as gNMI's credentials file (the same file may be given to both) |
| `-netconf-authorized-keys-dir` | - | A directory of OpenSSH `authorized_keys` files, one per user, each named by the username |

Generate the host key once and keep it:

```
ssh-keygen -t ed25519 -f host_key -N ''
```

The CP never generates one: a new key on every install breaks every
client's `known_hosts` and teaches operators to stop checking it. A
host key with neither users nor keys is refused at start, since nobody
could log in. Tokens in a credentials file do not apply to SSH.

`-netconf-users` is its own flag so that the CLI's plaintext loopback
gNMI listener stays unauthenticated when only NETCONF has passwords.

Under the Helm chart, `netconf.hostKeySecretName` names a Secret whose
key `host_key` is the private key, the users are the gNMI credentials
file's password lines (`gnmi.usersSecretName`), and
`netconf.authorizedKeysSecretName` names a Secret with one
`authorized_keys` file per user. The listener is on port 830 behind
the `osvbng-cp-netconf` Service.

Under Docker Compose, add the flags to the `cp` service's `command`,
mount the key and the files into the container, and publish the port.

## A session

Any NETCONF client works; the lab uses ncclient and netopeer2-cli.
The SSH subsystem is `netconf`:

```
ssh -p 830 -i client admin@<cp> -s netconf
```

The server's hello advertises base 1.0 and 1.1 and these capabilities:
`:writable-running`, `:candidate`, `:confirmed-commit:1.1`,
`:rollback-on-error`, `:validate:1.1`, `:with-defaults` (basic mode
explicit, `report-all` also supported), `:yang-library:1.0`,
`:notification`, `:interleave` and
`urn:v6n:osvbng:netconf:capability:commit-options:1.0`, then every
module the CP runs with its revision.

A `<get-config>` of running with a subtree filter, an edit of the
candidate and its commit (the replies as the CP sent them):

```xml
<rpc message-id="1" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <get-config>
    <source><running/></source>
    <filter type="subtree">
      <subscriber-management xmlns="urn:v6n:osvbng:subscriber-management">
        <ipv4-pools xmlns="urn:v6n:osvbng:ipam"/>
      </subscriber-management>
    </filter>
  </get-config>
</rpc>

<rpc-reply xmlns="urn:ietf:params:xml:ns:netconf:base:1.0" message-id="1"><data><subscriber-management xmlns="urn:v6n:osvbng:subscriber-management"><ipv4-pools xmlns="urn:v6n:osvbng:ipam"><ipv4-pool><name>homes</name><config><description>homes, gnmi</description><dns-server>9.9.9.9</dns-server><name>homes</name><prefix>10.1.1.0/24</prefix><range-end>10.1.1.99</range-end><range-start>10.1.1.10</range-start></config></ipv4-pool></ipv4-pools></subscriber-management></data></rpc-reply>

<rpc message-id="2" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <edit-config>
    <target><candidate/></target>
    <config>
      <subscriber-management xmlns="urn:v6n:osvbng:subscriber-management">
        <ipv4-pools xmlns="urn:v6n:osvbng:ipam">
          <ipv4-pool>
            <name>homes</name>
            <config><name>homes</name><description>homes, netconf</description></config>
          </ipv4-pool>
        </ipv4-pools>
      </subscriber-management>
    </config>
  </edit-config>
</rpc>

<rpc-reply xmlns="urn:ietf:params:xml:ns:netconf:base:1.0" message-id="2"><ok/></rpc-reply>

<rpc message-id="3" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <commit>
    <message xmlns="urn:v6n:osvbng:netconf">describe the pool</message>
  </commit>
</rpc>

<rpc-reply xmlns="urn:ietf:params:xml:ns:netconf:base:1.0" message-id="3"><ok/></rpc-reply>
```

Each element is in its module's namespace,
`urn:v6n:osvbng:<module>`: the pools are augmented into
`subscriber-management` by the `ipam` module, so their element carries
the ipam namespace. `<get-schema>` returns any module's text.

## The candidate

- The candidate is private to the session: `<candidate/>` is a copy
  of running made by the first operation that names it, and no other
  session sees or edits it. There is no shared candidate to lock
  against. A `<lock>` on the candidate is accepted and discards the
  candidate's changes when it is released.
- A commit of a candidate opened before another commit landed is
  refused with error-app-tag `candidate-stale` and the candidate is
  kept: `<get-config>` it, `<discard-changes/>`, edit again.
- `<edit-config>` and `<copy-config>` on running are one transaction
  per RPC, one generation each, refused whole on any error.

## Locks

A `<lock>` on running blocks every other writer, gNMI, the CLI and
other NETCONF sessions included, until `<unlock>` or the session's
end. A lock held by a dead client is broken with `<kill-session>`.
There is no lock timeout.

## Impact acknowledgement

A commit whose changes drop sessions or need a dataplane restart is
refused until acknowledged, as on every frontend. The `osvbng-netconf`
module adds `acknowledge-impact` (a leaf-list of `entity-disruptive`
and `dataplane-restart`) and `message` to `<commit>` and to
`<edit-config>`. Nothing is acknowledged by default:

```xml
<rpc message-id="2" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0"><commit/></rpc>

<rpc-reply xmlns="urn:ietf:params:xml:ns:netconf:base:1.0" message-id="2"><rpc-error><error-type>application</error-type><error-tag>operation-failed</error-tag><error-severity>error</error-severity><error-app-tag>impact-unacknowledged</error-app-tag><error-message xml:lang="en">commit carries entity-disruptive changes not acknowledged: /access/circuits/circuit[id=ac-ipoe]/handover/tags/tag[position=1]/config/vid (entity-disruptive: circuit ac-ipoe)</error-message><error-info><entity>entity-disruptive /access/circuits/circuit[id=ac-ipoe]/handover/tags/tag[position=1]/config/vid: circuit ac-ipoe</entity></error-info></rpc-error></rpc-reply>

<rpc message-id="3" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <commit>
    <acknowledge-impact xmlns="urn:v6n:osvbng:netconf">entity-disruptive</acknowledge-impact>
    <message xmlns="urn:v6n:osvbng:netconf">move ac-ipoe to vlan 201</message>
  </commit>
</rpc>

<rpc-reply xmlns="urn:ietf:params:xml:ns:netconf:base:1.0" message-id="3"><ok/></rpc-reply>
```

## Confirmed commits

`<commit><confirmed/>` with a `confirm-timeout` (seconds, one or more)
is reverted when the timeout passes, or when the issuing session ends,
unless a confirming `<commit>` arrives first. With `persist`, another
session can confirm it by `persist-id`, or cancel it with
`<cancel-commit>`. While a confirmed commit is pending, another
session's lock and commits are refused.

## Reading state

`<get>` returns running with the operational state. `<get-config>`
returns the stored tree, which is with-defaults explicit mode;
`report-all` adds the schema defaults. Filters are subtree filters
only (`:xpath` is not advertised). `/netconf-state` and
`/yang-library` describe the sessions, the locks and the modules.

## Actions

YANG actions are invoked with `<action>` (RFC 7950 7.15), for example
the dataplane restart of a user plane:

```xml
<rpc message-id="4" xmlns="urn:ietf:params:xml:ns:netconf:base:1.0">
  <action xmlns="urn:ietf:params:xml:ns:yang:1">
    <user-planes xmlns="urn:v6n:osvbng:user-planes">
      <user-plane>
        <name>up-1</name>
        <restart-dataplane>
          <message>two workers</message>
          <acknowledge-disruption>true</acknowledge-disruption>
        </restart-dataplane>
      </user-plane>
    </user-planes>
  </action>
</rpc>
```

An action on a user plane that is not connected is refused
`operation-failed` with the reason.

## Notifications

The hello advertises `:notification` and `:interleave`.

- `<create-subscription>` (RFC 5277) on the `NETCONF` stream, the only
  stream, delivers RFC 6470's `netconf-config-change` for every
  commit, whichever frontend made it (a NETCONF session by username
  and session-id, gNMI and the CLI by username with session-id 0, the
  CP's own revert as `server`; `changed-by/frontend` from
  `osvbng-netconf` names the frontend; one `edit` per changed node),
  and `netconf-session-start`, `netconf-session-end` and
  `netconf-confirmed-commit`. Replay (`startTime`) is not supported.
- `establish-subscription` (RFC 8639, RFC 8640) takes the same stream
  with a subtree filter, or a datastore (RFC 8641 YANG-push):
  `ds:operational` or `ds:running` with a subtree filter, either
  `periodic` (a period in centiseconds, one second or more, and an
  anchor time) for a `push-update` at every tick, or `on-change`
  (dampening period, sync-on-start, excluded changes) for a
  `push-update` first and a `push-change-update` YANG patch per
  change. `modify-subscription`, `delete-subscription`,
  `kill-subscription` and `resync-subscription` work as the RFCs say,
  and `/subscriptions` lists what is live.
- One session carries either RFC 5277 or RFC 8639 subscriptions,
  never both. A subscription ends with its session. Leaves under a
  `counters` container are sampled, never pushed on change.

## A CP restart or failover

It ends every session: locks, candidates and subscriptions are gone,
and an unconfirmed confirmed commit is reverted. The EMS reconnects,
gets a new session-id and subscribes again.

## What is proven

- [tests/34-netconf](https://github.com/veesix-networks/osvbng/tree/main/tests/34-netconf),
  against ncclient and netopeer2-cli: the hello, password and key
  users, a shell request refused, `<get-config>` equal to the gNMI
  tree, subtree filters, `<get>` with the subscribers, lock, edit,
  validate, commit and unlock creating a circuit the UP programs,
  edit-config on running, secrets kept off the log, the lock refusing
  a second session and gNMI, a stale candidate refused, confirmed
  commits with timeout, persist and session close, the impact
  acknowledgement, `<get-schema>`, `netconf-state`, a clear action,
  the audit lines, and a CP restart under an open session.
- [tests/35-netconf-notifications](https://github.com/veesix-networks/osvbng/tree/main/tests/35-netconf-notifications):
  config-change for a gNMI commit, session and confirmed-commit
  events, periodic and on-change YANG-push of the subscribers tree,
  dampening, the one-kind-per-session rule, a slow subscriber, and a
  CP restart.
