---
name: vpp-troubleshooting
description: Troubleshoot VPP on an osvbng user plane. Use when VPP loses frames, forwards slowly or unevenly, stalls, flaps a link, restarts, or behaves differently from run to run; when a load suite (tests/66-load-mlx5, tests/67-load-steady) fails; or when Brandon says "troubleshoot vpp", "debug vpp", "why are we dropping" or "what is vpp doing".
argument-hint: "What VPP is doing wrong, on which box or suite, and the rate and duration if it is under load"
---

Written after osvbng #810 (2026-12-20 and 21). A soak that lost a few
hundred frames in half an hour took about thirty hours to explain.
Four causes were found, and only one was in osvbng: the ConnectX
receive buffer (#842). The others were the host's memory placement,
the soak's fixed rate and, the largest, the load generator itself.
Almost all of that time went on theories tested with slow soaks and
four-run comparisons; the answer came in a few hours once every
question was a control with one variable. Rule 14 governs: no timer,
retry or tolerance until the cause is shown.

## The method, in order

1. **Which counter moved** (below). One command a port, before and
   after. It says where the frame died and which half of this skill
   applies.
2. **Run the control before investigating osvbng.** Put DPDK's
   testpmd in place of the user plane on the same box, the same
   ports, CPUs, queues and rings, and send the same traffic. If
   testpmd loses the same way, it is the platform or the generator,
   and nothing in osvbng is to be looked at. If testpmd is clean,
   bisect upwards: VPP alone with osvbng's startup settings, VPP with
   osvbng's plugins loaded, then the real box. On #810 this would
   have found the cause on the first day.
3. **One variable a test, eight runs a side.** The soak failed six
   times in ten unchanged and plain VPP dropped in 3 runs of 12, so
   two or four clean runs prove nothing: they fooled this
   investigation twice. Eight runs each side under identical
   conditions, nothing monitoring, one counter read before and after.
   Say "n of m and so many frames", never "fixed".
4. **A one-minute trial, never a soak, as the search tool.** Find a
   shape that reproduces in a minute (here: 1518 octet frames, both
   directions, 10 Gb/s, after the rig's warm-up). The soak is the
   final confirmation, once.
5. **Switch the cause on and off before calling it the cause.** Same
   box, minutes apart, the one thing changed, both ways, eight runs
   each.
6. **Write what each run showed**, on the issue, and say plainly when
   an earlier conclusion is withdrawn.

## How VPP sits on a user plane

- One container or unit holds the agent (`osvbng-up`), VPP and FRR.
  The agent renders `/run/vpp/startup.conf` and launches VPP; read
  that file first, it is what VPP was actually started with.
- Threads: `vpp_main` on the first CPU of the user plane's set, one
  `vpp_wk_N` a CPU after it (`show threads`). Workers poll the NIC and
  never make a system call. The main thread never touches a packet:
  it runs the API, the CLI, linux-cp and the process nodes
  (`dpdk-process` reads each port's link every 100 ms here and its
  counters every 10 s).
- Everything in the container that is not a worker runs on the main
  thread's CPU: FRR, watchfrr, the agent, `dpdk-intr`, the exporter,
  every `docker exec`. They delay the control plane; they do not stop
  a worker. The workers also poll the linux-cp tap queues.
- The main thread stops workers only through the barrier. `show
  runtime`, `show hardware-interfaces`, `show errors` and an
  event-logger resize take it, so none is run while traffic that
  matters flows.
- A ConnectX port is bifurcated: the kernel's mlx5 driver keeps the
  interface while DPDK forwards on it. Link, pause, the receive
  buffer and the port's own counters are the kernel interface's
  (`ethtool`, `dcb`). An Intel port on vfio-pci has no kernel side.
- One receive queue a worker on each port (8,192 descriptors on mlx5)
  and one transmit queue a thread, none shared (`show interface
  rx-placement`, `show hardware-interfaces`).

## What each tool shows, and what it costs

| Tool | Shows | Cost |
| --- | --- | --- |
| The statistics segment (`vpp_prometheus_export`) | Packets by worker and port, rx-miss, drops, vectors, buffers | None to the workers |
| `show runtime`, `show errors`, `show hardware-interfaces` | Per-node clocks, errors, the PMD's view | The barrier. Before and after only |
| `trace add dpdk-input N`, `show trace` | One frame's path and its buffer and mbuf fields at each node, at transmit too | Taken while traffic runs it costs frames: do not count that run |
| `event-logger trace barrier` | Every barrier, who and how long | Enable before, read after |
| `ethtool -S <kernel interface>` | The port's own counters | Read before and after a run. Polled under load it is not proven harmless with full-size frames (a 5 Hz monitor with a kprobe coincided with discards on plain VPP once) |
| ftrace on VPP's CPUs | What the kernel did there | Small; silence on a worker is a finding |
| A kprobe on `mlx5_cmd_do` | Every firmware command, by process and opcode | Small. At steady state expect only register reads and the counter poll |
| `perf record -c <period>` | Where workers spend cycles | Never `-F`: it turns the tick back on on nohz_full CPUs |
| The generator's latency probes | Delay through the box | None |

## The first question: which counter moved

| What moved | Where the frame died | Next |
| --- | --- | --- |
| VPP's rx-miss (`/if/rx-miss`, the PMD's out of buffer) | A receive queue filled: a worker did not poll for longer than its ring lasts | "A worker stopped" |
| The port's `rx_discards_phy`, rx-miss 0 | In the NIC before any queue | "Frames lost before any queue" |
| `drops`, a node's error counter, `tx-error` | In the graph or at transmit | `show errors` and the node, after the run |
| The generator's count only | Not the box: the generator's own port, or control frames counted as traffic (#832) | The generator's counters |

The two left columns are separate causes, shown directly: a
SCHED_FIFO spinner on one worker for 50 ms, or on all eight for 8 ms,
moves rx-miss and leaves `rx_discards_phy` alone, and testpmd with
seven of its eight queues unpolled counted 343 million `RX-dropped`
with `rx_discards_phy` at 0.

## Frames lost before any queue (rx_discards_phy, rx-miss 0)

The control first (method, step 2). Then, in the order they were
found to matter:

1. **The generator's own bursts.** TRex streams whose field engine
   has every core walk the same lists from their start
   (`split_to_cores=False`) make the cores send their batches at the
   same instant. With full-size frames on both ports that put a
   megabyte on the box's port at line rate and the card discarded the
   rest, at 10 Gb/s, with testpmd as with osvbng. Rate and frame size
   are not the trigger, burst size is. `tests/lib/load/loadrig.py`
   splits the lists between cores now; check any new stream does.
   The box makes the same burst towards the generator when its workers
   are held (a session changed, a CLI read that stops them): it sends
   what its rings kept at line rate out of both ports, and the
   generator's card discards (#891). `event-logger trace barrier` has
   each hold's length beside the discards.
2. **The port's receive buffer.** `dcb buffer show dev <interface>`.
   A ConnectX card cuts buffer 0 from the whole (262,016 bytes on a
   ConnectX-5) to 20,352 when pause is turned off; the user plane
   sets it back (PFC-6, #842).
3. **Memory on the user plane's NUMA node.** The card writes into
   VPP's memory and shares that node's memory channels with
   everything else. Test with a memory writer bound to that node
   against one bound to the other. `node.sh memory-away` holds other
   units' memory away for a load run; a production host has nothing
   that does (#844).
4. **The host's margin.** Two 100G ports of one card share its PCIe
   link: in a PCIe 3.0 slot (`lspci -vv` says `8GT/s (downgraded)`)
   full-size frames at 50 Gb/s each way are past it, and at 30 to 40
   a few frames a step are lost with testpmd as with osvbng (#845).
   `outbound_pci_stalled_wr` reads about one per cent for every
   10 Gb/s each way. It rounds a microsecond burst to zero, so a zero
   does not clear the link.
5. **The PCIe link's errors.** `tx_pci_signal_integrity` and the root
   port's CESta. On the lab they never moved.
6. **Flow control.** With pause on a port never discards here: it
   slows the sender. `ethtool -a`, the pause counters.

Tested on #810 and found not to matter: 1 GB hugepages in place of
2 MB, 2 workers in place of 8, the tap queues out of the workers'
polling, the card's SR-IOV virtual functions, the SRG virtual MAC as a
secondary address and as the source, 1,000 MACs each way, ring sizes
of 512 to 8,192, `mprq_en=1`, CQE compression off (worse), the
main thread and every non-worker process on the other socket, the
agent, FRR and the exporter frozen, the rig's sampler, the link poll
at 5 ms and at 3 s, 970,000 link queries from outside VPP.

## A worker stopped (rx-miss, uneven workers, latency spikes)

1. The ring in time: descriptors a queue over packets a second a
   queue. 8,192 at 30 Gb/s of IMIX over eight workers is 6.7 ms.
2. The kernel on its CPU: ftrace. With isolcpus, nohz_full and
   rcu_nocbs it should be almost silent.
3. The barrier: the event logger, enabled before the run.
4. A worker missing from `show threads`, or two on one CPU: the
   agent's `vpp launch settings` log line and startup.conf.
5. Uneven workers: the NIC's hash and the flows, from per-worker rx
   packets in the statistics segment.

## Bisecting osvbng against VPP, without guessing

These worked on #810; each answers one question in minutes.

- **VPP alone** with osvbng's settings: run the `osvbng-up` image's
  `vpp` with the rendered startup.conf's `cpu`, `memory`, `buffers`
  and `dpdk` sections and only `dpdk_plugin.so`, and route the same
  traffic by CLI (a VLAN sub-interface, static neighbours). Then the
  same with every osvbng plugin loaded.
- **Freeze everything but VPP** after the subscribers are bound and
  before the traffic: SIGSTOP the container's processes but `vpp` and
  the `vhost-*` kernel threads, read the counter, resume after.
- **Replay the rig's traffic to live sessions without DHCP**: `show
  bng_ipoe sessions` lists each session's MAC and address; build the
  rig's own streams from that list. This splits what the sessions do
  from what bringing them up does.
- **Split the traffic's shape from its start sequence**: the same
  streams started once, and after the rig's warm-up and pause.
- **Diff the frames**: a trace of one downstream frame at transmit
  from each stack, field by field; and every card counter across one
  trial of each.

## Pitfalls that cost hours

- testpmd: `--txq` must be given with `--rxq` or it forwards from one
  queue only; with unicast promiscuous off the card drops frames sent
  to a secondary MAC; `-i` with `--cmdline-file` needs stdin held
  open (`sleep infinity |`).
- `lab-case` of one load case finds no box unless the box's case runs
  too (the setup leaves a standing box alone since #725, but does not
  make one); a glob like `TheBox*` matches other cases.
- The rig binds its subscribers over DHCP at every run: freezing the
  agent before that means nothing is bound and the run is void.
- A trial checkout on a node can be behind the fix being tested: say
  `git log -1` and grep the line before believing a run.
- Your own instruments are suspects: a trace dump, a build or an
  analysis on the box node uses memory on the user plane's node; a
  pull request's CI job runs on the lab nodes (`journalctl | grep
  "Running job"`).
- Never `pkill -f` a pattern your own command line contains.

## Where the detail is

`context/design/load.md` (the rig, each check and what it was found
for), `context/research/port-flow-control.md`, `context/research/
vpp-dataplane-performance.md`, `tests/lib/load/` (`node.sh`,
`loadrig.py`, `vpp_sampler.py`), `docs/hardware/throughput.md`,
osvbng #810, #842, #844, #845, #847.
