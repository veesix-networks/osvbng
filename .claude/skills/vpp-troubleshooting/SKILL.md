---
name: vpp-troubleshooting
description: Troubleshoot VPP on an osvbng user plane. Use when VPP loses frames, forwards slowly or unevenly, stalls, flaps a link, restarts, or behaves differently from run to run; when a load suite (tests/66-load-mlx5, tests/67-load-steady) fails; or when Brandon says "troubleshoot vpp", "debug vpp", "why are we dropping" or "what is vpp doing".
argument-hint: "What VPP is doing wrong, on which box or suite, and the rate and duration if it is under load"
---

Written after osvbng #810 (2026-12-20): a soak that lost a few hundred
frames in half an hour took fourteen hours to explain, most of them
spent on causes a five minute test would have ruled out. This is what
that day taught about how VPP is laid out on a user plane, what each
tool shows and costs, and the order to look in. Rule 14 governs: no
timer, retry or tolerance until the cause is shown.

## How VPP sits on a user plane

- One container or unit holds the agent (`osvbng-up`), VPP and FRR.
  The agent renders `/run/vpp/startup.conf` and launches VPP; read
  that file first, it is what VPP was actually started with.
- Threads: `vpp_main` on the first CPU of the user plane's set, one
  `vpp_wk_N` a CPU after it (`show threads`). Workers poll the NIC and
  never make a system call. The main thread never touches a packet: it
  runs the API, the CLI, linux-cp, and the process nodes (`dpdk-process`
  polls each port's link every `link-state-poll-interval`, 100 ms here,
  and its counters every 10 s). It sleeps in `epoll_wait` between them,
  so its CPU is mostly idle.
- Everything in the container that is not a worker runs on the main
  thread's CPU: FRR's daemons, watchfrr, the agent, `dpdk-intr`, the
  statistics exporter and every `docker exec`. On an isolated host
  (`isolcpus=domain`) nothing balances them elsewhere. They preempt
  the main thread for milliseconds at a time. That delays the control
  plane; it does not stop a worker.
- The only way the main thread stops workers is the barrier
  (`vlib_worker_thread_barrier_sync`): API handlers and some CLI
  commands take it. `show runtime`, `show hardware-interfaces`, `show
  errors` and an event-logger resize all take it, so none is run while
  traffic that matters flows.
- A ConnectX port is bifurcated: the kernel's mlx5 driver keeps the
  interface while DPDK forwards on it. Link state, pause settings,
  the receive buffer and the port's own counters are the kernel
  interface's (`ethtool`, `dcb`), and the PMD reaches them by ioctl on
  it. An Intel port on vfio-pci has no kernel side at all.
- One receive queue a worker on each port, 8,192 descriptors a queue
  on mlx5. Worker N polls queue N of every port, so one stalled worker
  shows on every port at once. One transmit queue a thread.

## What each tool shows, and what it costs

| Tool | Shows | Cost |
| --- | --- | --- |
| The statistics segment (`vpp_prometheus_export`, `/if/*`, `/sys/*`) | Packets by worker and port, rx-miss, drops, vector rate, loops, buffers | None to the workers; the exporter takes the main thread's CPU for milliseconds |
| `show runtime`, `show errors`, `show hardware-interfaces`, `show interface` | Per-node calls, vectors and clocks; error counters; the PMD's own view | The barrier: every worker stops. Before and after a run only |
| `show log`, the agent's log (`docker logs`) | What VPP and the agent did and when | None |
| `event-logger trace barrier` then `show event-logger all` | Every barrier with who asked and how long | Enable before traffic, read after it; resizing or reading under load is itself a stall |
| `ethtool -S <kernel interface>` on a ConnectX | The port's own counters: `rx_discards_phy`, pause, `outbound_pci_stalled_wr`, `tx_pci_signal_integrity` | None measurable: 970,000 device queries under load lost nothing. Run it from a housekeeping CPU |
| ftrace with `tracing_cpumask` on VPP's CPUs (sched_switch, irq, softirq, timer, workqueue, raw_syscalls with epoll_wait filtered out) | Anything the kernel did on a worker's or the main thread's CPU | Small. On an isolated worker expect almost nothing; that silence is a finding |
| A kprobe on `mlx5_cmd_do` in its own trace instance | Every firmware command to the card: who sent it, which register, how long | Small |
| `perf record -C <cpus> -e cycles -c <period>` | Where the workers spend cycles | Use a fixed period, never `-F`: frequency mode turns the scheduler tick back on on nohz_full CPUs. Its samples have gaps of several milliseconds, so it cannot show a stall shorter than that |
| The generator's latency probes read every second | A delay in the box, to the second | None |

The image has no VPP debug symbols: `libvlib` and the plugins resolve
to addresses only.

## The first question: which counter moved

For anything that loses frames this decides everything else, and it
takes one command a port. Read both, before and after.

| What moved | Where the frame died | Next |
| --- | --- | --- |
| VPP's rx-miss (`/if/rx-miss`, the PMD's out of buffer) | A receive queue filled: a worker did not poll for longer than its ring lasts | "A worker stopped" |
| The port's `rx_discards_phy`, rx-miss 0 | In the NIC before any queue: the card could not hand frames to the host | "The card could not deliver" |
| `drops`, a node's error counter, `tx-error` | In the graph or at transmit | `show errors` and the node, after the run |
| The generator's count only | Not the box: the generator's own port, or control frames counted as traffic (#832) | The generator's counters |

Prove which side you are on by causing the other: a SCHED_FIFO spinner
pinned to a worker's CPU for 50 ms moves rx-miss and leaves
`rx_discards_phy` alone. One minute. On #810 it was run in hour ten.

## A worker stopped (rx-miss, uneven workers, latency spikes)

1. The ring in time: descriptors a queue over packets a second a
   queue. 8,192 at 30 Gb/s of IMIX over eight workers is 6.7 ms; a
   shorter stall delays and loses nothing.
2. The kernel on its CPU: ftrace as above. On a lab node without
   `node.sh isolate` the kernel's periodic work lands on a polling
   worker (design/load.md); on a host booted with isolcpus, nohz_full
   and rcu_nocbs it should not.
3. The barrier: the event logger, enabled before the run.
4. A worker that never appears in `show threads` on its own CPU, or
   two on one, is a launch fault: the agent's `vpp launch settings`
   log line and startup.conf.
5. Workers sharing unevenly is the NIC's hash and the traffic's flows,
   read from per-worker rx packets in the statistics segment.

## The card could not deliver (rx_discards_phy, rx-miss 0)

Each of these was a real cause or a real trap.

1. **The port's receive buffer.** `dcb buffer show dev <interface>`. A
   ConnectX card cuts buffer 0 from the whole (262,016 bytes on a
   ConnectX-5) to 20,352 when pause is turned off, which the user
   plane does by default (ADR 0115). The user plane sets it back
   (PFC-6, #842); if it reads short, look for "receive buffer" in the
   agent's log.
2. **Memory on the user plane's NUMA node.** The card writes into
   VPP's memory and shares that node's memory channels with everything
   else. A build, a CI job, a backup or an analysis script using
   memory there makes the card discard. Test it with a memory writer
   bound to that node (`numactl --membind`) against the same one bound
   to the other. The suites hold other units' memory away for a run
   (`node.sh memory-away`); a production host has nothing that does
   (#844).
3. **The host's margin.** `outbound_pci_stalled_wr` is the share of
   the last second the card had frames and no PCIe credit to write
   them: about one per cent for every 10 Gb/s each way on the lab with
   nothing else running. `dmidecode -t memory` for populated channels
   (the lab's nodes have three of six a socket), `lspci -vv` for the
   slot's speed against the card's.
4. **The PCIe link.** `tx_pci_signal_integrity` counts recoveries and
   the root port's CESta latches a bad TLP. Read them across an event
   before blaming the link.
5. **Flow control.** With pause on a port never discards here: it
   slows the sender, and every limit reads as the sender's. v0 ran
   that way. `ethtool -a` and the pause counters.

## Other things VPP does wrong, and where to look

- **VPP restarted or will not start**: the agent's log names the
  launch, the exit and the relaunch; `show log` after it; startup.conf.
  Two VPPs at boot was #824.
- **A link that flaps or reads down**: the PMD reads a ConnectX link
  from the kernel interface (`ip link`, `ethtool`), so start there. A
  failed query makes VPP read the link as down for one poll.
- **A slow API or a control plane that lags**: the main thread's CPU.
  ftrace `sched_switch` on that CPU shows who preempts it and for how
  long (the exporter for 4 to 7 ms a time on the lab).
- **A figure that is too low**: `show runtime` after the run for
  clocks a packet by node; vectors a call near 256 is a worker at its
  limit, near 1 is an idle one. `no-multi-seg` and the PMD's burst
  function (`show hardware-interfaces`) decide whether mlx5 uses its
  vectorized receive.

## How to work, so it takes an hour and not a day

- **Get a timestamp on the fault before any theory.** Log the counter
  every 2 s beside the run. The suites read ports only around a trial,
  so their result files cannot say when.
- **Know the pass rate before believing a pass.** The soak failed six
  times in ten unchanged. Two passes after a change proved nothing,
  and twice a change was called a fix on that. Say "n of m".
- **Make it happen on demand.** A cause is found when you can switch
  the fault on and off: the same box, minutes apart, one thing
  changed, both directions, twice. Then raise the dose until a trial
  takes a minute. If twenty times the dose does nothing, that was not
  the cause.
- **Replay a suspect from outside VPP.** The main thread's queries of
  the card were suspected for hours; the same ioctls from a script at
  ninety times the rate cleared them in ten minutes.
- **Your own instruments are suspects.** A trace dump, a build or a
  Python analysis on the box node uses memory on the user plane's
  node; a pull request's CI job runs on the lab nodes (`journalctl |
  grep "Running job"`); a profiler can change the tick.
- **Never `pkill -f` or `pgrep -f` a pattern your own command line
  contains.** It killed or hung the session four times.
- **Write what each run showed, not what it suggests**, on the issue,
  and say when an earlier conclusion is superseded.

## Where the detail is

`context/research/port-flow-control.md` (every measurement of #842),
`context/design/load.md` (the rig and what each check is for),
`context/research/vpp-dataplane-performance.md`,
`tests/lib/load/node.sh` (isolate, memory-away, flow-control-off),
`tests/lib/load/vpp_sampler.py` (reading VPP without stopping it),
`docs/hardware/throughput.md`, osvbng #810, #842, #844, #845.
