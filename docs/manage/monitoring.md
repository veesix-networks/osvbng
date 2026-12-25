# Monitoring

What osvbng exposes for watching it run: Prometheus metrics from the
control plane, streaming telemetry over gNMI and NETCONF, and the logs
of both programs. Everything here reads the same operational state the
CLI shows; nothing is collected between reads.

## Prometheus metrics

The CP serves `/metrics` over plain HTTP on its own listener:

| Flag | Default | What it does |
| --- | --- | --- |
| `-metrics-listen` | `127.0.0.1:9502` | The listen address; empty turns it off |

The default is loopback, like gNMI's. To scrape from another host,
listen on an address the scraper reaches and keep it on a management
network; the endpoint has no authentication.

Each scrape makes one read of the operational state and turns it into
samples, so every value is what the CP holds at that moment and a
scrape costs nothing between scrapes. Labels are the keys of lists the
configuration or the code sizes (components, user planes, ports,
groups, pools, servers, policies, drop reasons) and never a session's
id, MAC, address or username, so the number of series does not grow
with subscribers. The subscribers list is never scraped; the session
counts come from `/subscriber-management/statistics`.

A metric's name is `osvbng_` and the path of its state leaf, with
hyphens as underscores. A leaf in a `counters` container is a counter
and ends in `_total`. A timestamp is in seconds and ends in
`_timestamp_seconds`. A boolean is 1 or 0. An enumeration is a state
set, one series per value with the value as a label and 1 on the
current one. The help text is the leaf's YANG description.

| Family | Labels | From |
| --- | --- | --- |
| `osvbng_system_converged` | - | Every component applied the running generation |
| `osvbng_component_*` (applied and desired generation, last diff size, last run, runs, failures) | `component` | `/system/components` |
| `osvbng_user_plane_*` (associated, association and dataplane epochs, applied, mirror and desired generations, last audit, pending dataplane restart) | `user_plane` | `/user-planes/user-plane/state` |
| `osvbng_user_plane_port_link_up`, `_speed_mbps` | `user_plane`, `port` | The ports each UP reports |
| `osvbng_resilience_group_member_*` (requested state, operational state, condition) | `resilience_group`, `user_plane` | The members of each group |
| `osvbng_subscriber_sessions` | `status`, `access_protocol`, `resilience_group`, `user_plane` | The session counts |
| `osvbng_subscriber_bfd_sessions` | `bfd_state` | The sessions BFD is enabled for, by the state of their BFD session ([IPoE subscriber liveness](../config/subscriber-bfd.md)) |
| `osvbng_subscriber_management_*_total`, `osvbng_subscriber_management_drops_total` | `reason` for drops | The pipeline's counters and drops |
| `osvbng_ipoe_*_total`, `osvbng_ipoe_drops_total` | `reason` for drops | DHCPv4 and DHCPv6 counters |
| `osvbng_ipoe_ipv4_server_last_reply_at_timestamp_seconds`, `osvbng_ipoe_ipv6_server_*` | `ipoe_profile`, `server` | Relay and proxy servers |
| `osvbng_pppoe_*_total`, `osvbng_pppoe_drops_total` | `reason` for drops | PPPoE discovery and session counters |
| `osvbng_radius_server_group_*`, `osvbng_radius_server_*`, `osvbng_radius_drops_total` | `server_group`, `server` | RADIUS requests, answers, timeouts, `dead_since` |
| `osvbng_aaa_policy_radius_*` | `policy` | Per AAA policy |
| `osvbng_ipv4_pool_*`, `osvbng_ipv6_pool_*`, `osvbng_pd_pool_*` (allocated, free) | `pool`, `network_instance` | The pools |
| `osvbng_cp_leader`, `osvbng_cp_lease_transitions_total`, `osvbng_cp_ship_lag_generations` | `follower` for the lag | A CP run with a lease; see [CP failover](../resilience/cp-failover.md) |
| `go_*`, `process_*` | - | The CP's own CPU, memory, threads and garbage collector |

A family appears once its source has state: on a CP with no user
plane connected and no session, a scrape holds the components, the
pools and `osvbng_system_converged`:

```
$ curl -s 127.0.0.1:9502/metrics | grep osvbng_ipv4_pool
# HELP osvbng_ipv4_pool_allocated Addresses held by a lease, offered or bound.
# TYPE osvbng_ipv4_pool_allocated gauge
osvbng_ipv4_pool_allocated{network_instance="",pool="homes"} 0
# HELP osvbng_ipv4_pool_free Addresses available to a new lease.
# TYPE osvbng_ipv4_pool_free gauge
osvbng_ipv4_pool_free{network_instance="",pool="homes"} 241
```

A follower CP serves its lease metrics alone, since it holds no state
to read. Counters restart from zero with the CP process, as Prometheus
counters do.

The user plane has no metrics endpoint. Its dataplane's own counters
are the `osvbng-show` shows, `errors` and `punt` among them (see
[The osvbng CLI](cli.md#a-user-planes-shows)); the counters it reports
to the CP (per session, per port) are in the CP's state.

## How a user plane shares its work

`osvbng show workers` says whether a user plane is near its limit, and which
part of it is. Reading it costs no packet: the user plane answers from what
its dataplane counts already.

```
$ osvbng show workers -over 10s
```

| Table | What to look at |
| --- | --- |
| `worker` | `packets-per-poll`: one or a few when the worker has room, a hundred and more when it is full, as of the last ten seconds. The CPU's own load says nothing, since a worker that polls is always at 100 percent. `handed-over`: packets it received and gave to the worker they belong to, because the card did not |
| `receive-queue` | Which worker reads each queue, and what came in by it. One queue with everything is traffic the card does not spread: see [Spreading](../hardware/spreading.md) |
| `receive-spread` | `software`: the traffic of the port that software shares out, which is held to 10 to 12 million packets a second. Empty is the best there is. `rules-refused`: rules the card did not take; the user plane's log says which and why |
| `port-loss` | `queue-full-drops`: a worker fell behind. `no-buffer-drops`: the packet memory ran out. `port-buffer-drops`: a ConnectX had no room to keep a packet until a queue could take it, as with bursts of 9,000 byte packets to one or two workers. `in-errors`: frames arrived damaged or too long, so look at the cable, the optics and the other end's MTU |
| `buffer-pool` | The packet memory of each NUMA node |

The state is `/user-planes/user-plane[name=...]/load`, over gNMI and NETCONF
as well, and the metrics are `osvbng_user_plane_worker_*`,
`osvbng_user_plane_receive_queue_*`, `osvbng_user_plane_port_*_total` and
`osvbng_user_plane_buffers_*`. The reason for each packet the dataplane itself
dropped is in the `errors` show.

## Streaming telemetry

gNMI Subscribe and NETCONF YANG-push stream the same state:

- gNMI `STREAM` subscriptions in `ON_CHANGE`, `SAMPLE` (one second or
  more) or `TARGET_DEFINED` mode, where the counters are sampled and
  the rest is sent on change. See [gNMI](gnmi.md#subscribe).
- gNMI `SAMPLE` subscriptions (10 seconds or more) and `ONCE` on a
  user plane's `osvbng-show` shows, such as `bgp-summary`. See
  [gNMI](gnmi.md#user-plane-shows).
- NETCONF `establish-subscription` on `ds:operational`, periodic or
  on-change. See [NETCONF](netconf.md#notifications).
- `osvbng watch <path>` is an on-change subscription from the CLI.

A subscriber that cannot keep up never slows the CP. An on-change
subscriber that falls behind gets each entry's latest values once
instead of every step between; no entry is left out.

## Logs

Both programs log JSON lines to standard error, one object per line
with `time`, `level` and `msg`:

```
{"time":"2026-12-08T10:32:41.522846472Z","level":"INFO","msg":"osvbng-cp serving","version":"dev","listen":"127.0.0.1:21000","cpri":"127.0.0.1:21001","gnmi":"127.0.0.1:21009","metrics":"127.0.0.1:21002","ship":"","shard":"shard-0"}
{"time":"2026-12-08T10:32:43.100093376Z","level":"INFO","msg":"configuration committed","generation":1,"principal":"local","frontend":"mi","changes":14,"staged":0,"confirmed":false}
```

Under Docker Compose they are `docker compose logs cp` and `docker
compose logs up`; under Kubernetes, `kubectl logs`.

- **The level** is `-log-level` on both programs (`debug`, `info`,
  `warn`, `error`; `info` by default), `OSVBNG_LOG_LEVEL` in the
  compose `.env` and the UP's environment, `logLevel` in the charts.
  It is set at start. Per-event detail (each DHCP reply, each relay)
  is `debug`; `info` is the production level.
- **Storms are sampled.** A warning or error that a storm repeats (a
  RADIUS timeout for thousands of subscribers) is logged once per 10
  seconds per message at its level, with a `suppressed` field counting
  what the interval held back; the repeats are logged at `debug`.
- **The log never blocks the CP.** Lines go through a bounded queue to
  standard error; when the sink stalls, whole lines are dropped rather
  than subscribers delayed.
- **Every state-changing action is a log line** with its principal:
  every commit and refused commit with the frontend and the message,
  every action with its `-m` message, every NETCONF session start,
  end, lock and kill.

## Profiling

`-profile-listen` (off by default) serves Go's pprof over plain HTTP,
with block and mutex profiling on, on both programs. Keep it on
loopback.

## Health

- `osvbng show /system/state` (`converged`) and `osvbng show
  components` (`failures`, `last-error`): is what runs what was
  committed. See [Configuration](configuration.md#convergence).
- `osvbng show user-planes`: each UP's association, its applied and
  mirror generations, and whether its last audit was clean.
- `osvbng show srg`: each group member's requested and reported state.
- `osvbng show radius`: each RADIUS server's counters and
  `dead-since`.
