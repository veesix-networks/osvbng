# gNMI

The control plane serves gNMI (the OpenConfig gNMI service, version
0.10.0) for a controller or a collector: Capabilities, Get, Set and
Subscribe over the configuration datastore and the operational state.
The [osvbng CLI](cli.md) is a client of the same listener. What a
commit does is on [Configuration](configuration.md); this page is the
listener and the protocol. There is no REST API: v0's northbound
HTTP API is replaced by gNMI, [NETCONF](netconf.md) and the CLI.

## The listener

| Flag | Default | What it does |
| --- | --- | --- |
| `-gnmi-listen` | `127.0.0.1:9339` | The listen address |
| `-gnmi-insecure-loopback` | off | Allows a plaintext listener, on a loopback address only |
| `-gnmi-cert`, `-gnmi-key` | - | The TLS certificate and key. TLS is mandatory off loopback |
| `-gnmi-users` | - | The credentials file |
| `-gnmi-client-ca` | - | A CA bundle; with it every client must present a certificate signed by it |

The CP refuses to start a listener off loopback without TLS. The
deploy files run it on the CP's loopback in plaintext with no
credentials, which only a process on the same host (or in the same
container or pod) reaches. To reach gNMI from a controller, give the
CP a certificate and a credentials file and listen on an address the
controller reaches. The session negotiates TLS 1.3, and a client that
offers no more than TLS 1.1 is refused.

The credentials file holds one entry per line:

```
admin:admin-password
token:s3cret-token:ops
```

`user:password` is gNMI's username and password metadata;
`token:<value>:<principal>` is a bearer token, sent in the
`authorization` metadata, that the CP records as the principal. With
`-gnmi-client-ca`, every connection must present a client certificate
the CA signed, and a client so verified may send its username alone.
A wrong password, a wrong token, no credentials, and a username alone
without a client certificate are refused `Unauthenticated`.

Under the Helm chart, `gnmi.tlsSecretName` (a `kubernetes.io/tls`
Secret) and `gnmi.usersSecretName` (a Secret whose key `users` is the
credentials file) move the listener to the pod address with TLS,
behind the `osvbng-cp-gnmi` Service; `gnmi.clientCASecretName` names a
Secret holding `ca.crt` for client certificates.

The examples below use [gnmic](https://gnmic.openconfig.net), the
client the lab suites use, against a CP with that credentials file.

## Capabilities

Capabilities lists every YANG module the CP runs with its organization
and revision, and the encodings `JSON` and `JSON_IETF`:

```
$ gnmic -a 127.0.0.1:9339 --tls-ca ca.pem --tls-server-name osvbng-cp -u admin -p admin-password capabilities
gNMI version: 0.10.0
supported models:
  - osvbng-extensions, veesix ::networks, 2026-12-02
  - osvbng-types, veesix ::networks, 2026-12-07
  - osvbng-system, veesix ::networks, 2026-11-12
  - osvbng-user-planes, veesix ::networks, 2026-12-08
  ...
```

The modules themselves ship in the CP image, where `yangtree` prints
them as trees.

## Get

A Get reads running (`--type config`), the operational state (`state`
or `operational`), or both (`all`, the default), at one or more
paths. Each `state` container carries the configuration re-exported
beside what the CP adds, assembled from the components at the moment
of the request:

```
$ gnmic ... get --type state --path '/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state' -e json_ietf
[
  {
    "updates": [
      {
        "Path": "subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state",
        "values": {
          "subscriber-management/ipv4-pools/ipv4-pool/state": {
            "allocated": 0,
            "description": "homes",
            "dns-server": ["9.9.9.9"],
            "free": 90,
            "name": "homes",
            "prefix": "10.1.1.0/24",
            "range-end": "10.1.1.99",
            "range-start": "10.1.1.10"
          }
        }
      }
    ]
  }
]
```

A configuration leaf that is unset but has a schema default is
returned with its default. A Get of type `config` at `/` is the whole
running tree, which is a backup of the configuration. A leaf marked
sensitive in the schema (a RADIUS secret) is read as stored.

The whole `/subscriber-management/subscribers` list is one Get; at
50,000 sessions it answers in about a second.

## Set

A SetRequest is one transaction: its deletes, then its replaces, then
its updates, in message order, committed once as one generation, or
refused whole with nothing changed. `union_replace` is not supported.

```
$ gnmic ... set --update-path '/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/config/description' --update-value '"homes, gnmi"'
```

A whole configuration is one update at the root:

```
gnmic ... set --update-path / --update-file config.json
```

### Acknowledging an impact

A Set whose changes are `entity-disruptive` or `dataplane-restart`
fails with `FailedPrecondition` naming what would drop:

```
$ gnmic ... set --update-path '/access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid' --update-value 10
target "127.0.0.1:9339" set request failed: ... code = FailedPrecondition desc = commit carries entity-disruptive changes not acknowledged: /access/circuits/circuit[id=ac-1]/handover/tags/tag[position=2]/config/vid (entity-disruptive: circuit ac-1)
```

The acknowledgement and the commit message ride the Set as gNMI's
registered extension with the id `EID_EXPERIMENTAL`, whose payload is
the `SetOptions` message of
[api/proto/osvbng/mi/v1/mi.proto](https://github.com/veesix-networks/osvbng/blob/main/api/proto/osvbng/mi/v1/mi.proto):
`acknowledge_impact` (repeated, field 1) and `message` (field 2). gnmic
sends a registered extension only from a request written as
prototext; the payload is the encoded message, here
`acknowledge_impact: "entity-disruptive"` and `message: "move ac-1 to
10"`:

```
update {
  path {
    elem { name: "access" }
    elem { name: "circuits" }
    elem { name: "circuit" key { key: "id" value: "ac-1" } }
    elem { name: "handover" }
    elem { name: "tags" }
    elem { name: "tag" key { key: "position" value: "2" } }
    elem { name: "config" }
    elem { name: "vid" }
  }
  val { json_ietf_val: "10" }
}
extension {
  registered_ext {
    id: EID_EXPERIMENTAL
    msg: "\n\021entity-disruptive\022\017move ac-1 to 10"
  }
}
```

```
gnmic ... set --set-proto-request-file ack.txt
```

A controller built on the gNMI protos sets the extension from the
generated `SetOptions` type instead.

### Confirmed commits

The gNMI commit-confirmed extension is supported: a Set with a commit
id and a rollback duration is reverted at the end of the duration
unless a Set with the confirm action and the same id arrives first.
While one is pending, other Sets are refused. With gnmic:
`--commit-request --commit-id <id> --rollback-duration 30s`, then
`--commit-confirm --commit-id <id>` (or `--commit-cancel`).

## Subscribe

| Mode | Supported |
| --- | --- |
| `ONCE` | Yes |
| `STREAM` with `ON_CHANGE` | Yes, for state the CP publishes changes of (sessions, user plane association, generations) |
| `STREAM` with `SAMPLE` | Yes, with a sample interval of at least one second; `suppress_redundant` is honoured |
| `STREAM` with `TARGET_DEFINED` | Yes: the leaves under a `counters` container are sampled, the rest sent on change |
| `POLL` | No, refused `Unimplemented` |

`updates_only` is honoured. The subscription list is set once per RPC;
open another Subscribe for other paths.

```
$ gnmic ... subscribe --mode stream --stream-mode sample --sample-interval 1s \
    --path '/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state/free' --format flat
/subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state/free: 241
```

A counter carries the time it was collected as its timestamp, not the
time of the request.

## User plane shows

The origin `osvbng-show` reads a show from one user plane, the
dataplane's or the routing stack's own JSON passed through, outside
the YANG model: `osvbng-show:/bgp-summary[user-plane=up-1]`. The shows
are listed on [The osvbng CLI](cli.md#a-user-planes-shows).

A show is read by Get, and by Subscribe in `ONCE` mode or in `STREAM`
mode with `SAMPLE`. Each sample runs the show on the user plane, so
the sample interval is at least 10 seconds; a lower one is refused
`InvalidArgument`, and 0 means 10 seconds. `TARGET_DEFINED` samples at
10 seconds. `ON_CHANGE` is refused `Unimplemented`, since a show has
no change event. `suppress_redundant`, `heartbeat_interval` and
`updates_only` are honoured; a show is compared whole, so
`suppress_redundant` holds back nothing for a show whose answer
carries a counter or an uptime, as BGP's does. A sample the user plane does not answer
sends nothing and the subscription stays; the next answer is sent. A
subscription runs its shows one at a time and skips a sample that
comes while the previous one still runs. Show paths and schema paths
cannot be mixed in one subscription list.

```
$ gnmic ... subscribe --mode stream --stream-mode sample --sample-interval 30s \
    --path 'osvbng-show:/bgp-summary[user-plane=up-1]'
```

## Actions and the transaction service

YANG actions (`clear`, `announce`, `restart-dataplane`, `rebalance`,
the NAT reverse lookup) and the per-principal candidate the CLI uses
are the `osvbng.mi.v1.ManagementService` on the same listener, under
the same TLS and credentials:
[api/proto/osvbng/mi/v1/mi.proto](https://github.com/veesix-networks/osvbng/blob/main/api/proto/osvbng/mi/v1/mi.proto).
One action per call, each audit-logged with the principal.

## Paths and targets

Paths are gNMI paths over the osvbng modules, without module prefixes
(`/access/circuits/circuit[id=ac-1]`). The path `target` field may name
this CP's `system/name`; a request naming another target is refused.

## What is proven

- [tests/26-gnmi-tls](https://github.com/veesix-networks/osvbng/tree/main/tests/26-gnmi-tls):
  the listener with TLS off loopback, a password user and a token, a
  Subscribe carrying its credentials once, TLS 1.3 negotiated and 1.1
  refused, plaintext off loopback refused, the wrong credentials
  refused, an untrusted CA at the client refused, a username alone
  refused without a client certificate and accepted with one.
- [tests/28-gnmi-subscribers](https://github.com/veesix-networks/osvbng/tree/main/tests/28-gnmi-subscribers):
  fifty dual-stack sessions listed once each by one Get and by one
  Subscribe ONCE.
- Every lab suite configures its CP with a gNMI Set.
