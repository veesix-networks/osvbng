# CLI packs

The words the CLI takes are the model's, and some of them are long. A
pack is a file of shorter names of your own choosing, installed beside
the CLI, kept from one launch to the next, and plain enough to pass to
a colleague.

```
$ osvbng pack install short.pack
installed pack short: 8 aliases, /root/.config/osvbng/packs/short.pack
$ osvbng set interface lo-subs mtu 1400
set /network-instances/network-instance[name=default]/interfaces/interface[id=lo-subs]/config/mtu
```

## What an alias is

An alias is one word, the arguments that follow it, and the words it
stands for:

```
alias interface {name} = network-instances network-instance default interfaces interface {name}
```

It is replaced by what it stands for before the CLI reads the command,
so everything after that is the CLI's own: the value is typed against
the model, a refusal is the model's, `?` lists what the node takes,
and the path printed is the real one. Three rules keep a pack that
somebody else wrote safe to install:

- An alias stands for words after a verb and for nothing else. You
  still type `set`, `delete`, `show` or `request` yourself, and no
  pack can make one word do another verb's work.
- Only the first word after the verb is looked up. Further along, the
  same word may be the name of one of your own interfaces or pools,
  and is left alone.
- An alias may not be a command of the CLI, a view of `show`, or a
  word the model already has at its top.

`diff`, `show` and every message still use the model's names: a pack
changes what you type, not what the system says.

## A pack

```pack
# Short names for the nodes an engineer types most.
# Install: osvbng pack install short.pack
name short
description Short names for the nodes typed most
alias interface {name} = network-instances network-instance default interfaces interface {name}
alias vrf {name} = network-instances network-instance {name}
alias user-plane {name} = user-planes user-plane {name}
alias circuit {id} = access circuits circuit {id}
alias group {name} = access resilience-groups resilience-group {name}
alias pool {name} = subscriber-management ipv4-pools ipv4-pool {name}
alias subscriber {id} = subscriber-management subscribers subscriber {id}
alias tunnel {id} = subscriber-management l2tp tunnels tunnel {id}
```

That is [short.pack](packs/short.pack), a place to start. A pack has a
`name` (lower-case letters, digits and hyphens), an optional
`description`, and an `alias` a line. A line that begins with `#` is a
comment. Every argument an alias takes is written once in braces after
its word and used in what it stands for.

## Installing, listing, removing

| Command | What it does |
| --- | --- |
| `osvbng pack install <file>` | Checks the pack against the model and keeps it for you |
| `osvbng pack install -site <file>` | Keeps it for everyone on this machine, in `/etc/osvbng/packs` |
| `osvbng pack list` | The installed packs |
| `osvbng pack show <name>` | A pack's aliases and what each stands for |
| `osvbng pack remove <name>` | Removes it |

Your own packs are kept in `~/.config/osvbng/packs`, or in the
directory `OSVBNG_PACKS` names. Where the CLI runs inside the control
plane's container, mount a directory there and name it with
`OSVBNG_PACKS`, or the packs go with the container.

An install is refused, with the reason, when an alias stands for
something the model does not have. Installing a pack again replaces
it.

## More than one pack

Any number of packs are used together. Two packs that define the same
alias are not: the second is refused at its install, naming both.

```
$ osvbng pack install other.pack
osvbng: packs other and short both define alias interface: remove one of them (osvbng pack remove <name>)
```

If two such packs are in place anyway, copied in by hand or one for
the site and one of your own, nothing is chosen for you: every command
that takes words is refused with that message until one is removed.
`diff`, `commit`, `discard` and a command given a path still run.

The same holds for a pack that no longer fits after an upgrade changed
the model: the CLI names the pack and the alias, and the pack is
corrected or removed.

## Seeing what is there

`?` at the top lists the installed aliases after the model's own
words, each with its pack and what it stands for, and `?` after an
alias says what it still needs:

```
$ osvbng set interface ?
<name>  the name of alias interface (pack short), which stands for: network-instances network-instance default interfaces interface {name}
$ osvbng set interface lo-subs ?
enabled       true or false  Admin state; an interface is up unless an operator says otherwise, so the default is the operational need.
...
```
