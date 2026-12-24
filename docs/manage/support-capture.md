# Send a support capture

When something is wrong and you want help with it, one command writes what a
helper will ask for to one file. It sends nothing, and holds no secret and no
subscriber.

## Take one

```
osvbng support-capture problem.tar.gz
```

It takes about twenty seconds, reads only what your login may read, and loses
no packet: nothing in it stops a user plane's workers. The file is readable by
you alone. The command prints what is in it, and so does its `README.txt`.

**Add the logs.** The CLI does not know where yours are kept, so save them
first and name them. Each address, MAC address and username in them is
replaced:

```
docker compose logs > osvbng.log
osvbng support-capture -log osvbng.log problem.tar.gz
```

On a host without containers they are `journalctl -u 'osvbng*' > osvbng.log`,
and under Kubernetes `kubectl logs` of each pod.

| Flag | Default | What it does |
| --- | --- | --- |
| `-log <file>` | - | Adds a log file. Give it once for each |
| `-times <n>` | 3 | How many times the state is read, so that what is rising can be seen |
| `-every <time>` | `10s` | The time between two reads |
| `-subscriber <id>` | - | Adds one subscriber, **with their address, MAC and username**. The id is the `id` column of `osvbng show subscribers` |

Take it while the problem is there. One from before or after says little.

## What is in it

| File | What it holds |
| --- | --- |
| `configuration.json` | The running configuration |
| `state-1.json` and on | The state, each time it was read: components, user planes and their workers, queues and losses, resilience groups, pools, RADIUS servers, and how many subscribers there are |
| `<user plane>/support.json` | The host: kernel, CPUs, memory, hugepages, and each network card with its driver, firmware and slot. The dataplane's settings, the end of its log, and its counters |
| `<user plane>/errors.json`, `punt.json` | The dataplane's reason for each packet it dropped, and its path to the control plane |
| `logs/` | The logs you named |

## What is not in it

- **Secrets.** Every password, shared secret, token and private key in the
  configuration reads `(left out)`.
- **Subscribers**, local users included. In logs, one subscriber's address is
  the same made-up word all through the file, so their lines can be followed
  without saying whose they are. The words cannot be turned back.

**It does hold your network:** the names you gave things, your own addresses
and your peers'. Look through it before you give it to anyone, and send it to
people and not to a public issue.
