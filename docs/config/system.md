# System

`/system` describes the control plane instance as a whole: its name and
a description. Its state says whether every component has applied the
running configuration, which replica of the control plane is answering,
and how each component's last reconcile went.

## The tree

Configuration:

```text
module: osvbng-system
  +--rw system
     +--rw config
        +--rw name?          vt:name
        +--rw description?   string
```

State, as `yangtree -model osvbng-system` prints it:

```text
     +--ro state
     |  +--ro name?          vt:name
     |  +--ro description?   string
     |  +--ro converged?     boolean
     |  +--ro replica
     |     +--ro role?          enumeration
     |     +--ro name?          string
     |     +--ro holder?        string
     |     +--ro term?          uint32
     |     +--ro acquired-at?   vt:timestamp
     |     +--ro followers
     |        +--ro follower* [name]
     |           +--ro state
     |              +--ro name?                      string
     |              +--ro acknowledged-generation?   uint64
     |              +--ro lag?                       uint64
     |              +--ro last-ack-at?               vt:timestamp
     +--ro components
        +--ro component* [name]
           +--ro state
              +--ro name?                 vt:name
              +--ro applied-generation?   vt:generation
              +--ro desired-generation?   vt:generation
              +--ro last-diff-size?       uint32
              +--ro last-error?           string
              +--ro last-run-at?          vt:timestamp
              +--ro runs?                 uint64
              +--ro failures?             uint64
```

## Settings

| Leaf | Type | Default | What it does |
| --- | --- | --- | --- |
| `name` | name: 1 to 63 characters, letters, digits, `.`, `_`, `-`, starting with a letter or digit | unset | The instance name. It is the gNMI path target: a request naming another target is refused, so a request sent to the wrong control plane fails. Unset, only the empty target is accepted. |
| `description` | string, up to 255 characters | unset | Free text, shown and never interpreted. |

## Example

```json
{
  "system": {
    "config": {
      "name": "bng-lon-1",
      "description": "London BNG control plane"
    }
  }
}
```

```bash
osvbng configure
osvbng set / "$(cat config.json)"
osvbng commit -m "name the instance"
```

Once `name` is set, a gNMI client names `bng-lon-1` as its path target
or sends none.

## State

`osvbng show /system` prints the instance's state:

- `converged` is true when every component reports the running
  generation applied with nothing left to change. When it is false, the
  components list says which one has not.
- `replica` is this control plane's place in its shard. `role` is
  `LEADER` (it holds the Kubernetes Lease and serves), `FOLLOWER`
  (another replica holds it; a follower serves only its metrics) or
  `SINGLE` (started without a Lease, it leads at once). A leader lists
  its `followers` with the last generation each has stored on disk and
  how many generations it is behind. See
  [Control plane failover](../resilience/cp-failover.md).

`osvbng show components` is a table of every component (access, ipam,
ipoe, pppoe, routing, user-planes and the rest): the generation it last
applied, the generation it was asked for, the size of its last diff
(zero when converged), its runs and failures, and the error of its last
failed run. `osvbng show replica` prints the replica container alone.

## What is refused

`name` outside its pattern or longer than 63 characters, and a
`description` over 255 characters, are refused by the schema. Nothing
else in this tree is checked across nodes.
