---
name: dataplane-loss
description: Find why a VPP user plane loses frames, or forwards unevenly, on real NICs. Use when a load suite (tests/66-load-mlx5, tests/67-load-steady) loses frames, when a port's discard or miss counter moves, when a figure passes only some of the time, or when Brandon says "troubleshoot vpp", "why are we dropping" or "frames are being lost".
argument-hint: "The suite or box that loses, and the rate and duration if known"
---

Written after osvbng #810 (2026-12-20): a soak that lost a few hundred
frames in half an hour took fourteen hours to explain, most of them
spent on causes a five minute test would have ruled out. The order
below is the order that would have found it in one. Rule 14 governs:
no timer, retry or tolerance until the cause is shown.

## First, which counter moved

Everything follows from this, and it takes one command a port. Read
both before and after a short run, never infer one from the other.

| What moved | Where the frame died | Look at |
| --- | --- | --- |
| The port's `rx_discards_phy` (`ethtool -S <kernel interface>`), VPP's rx-miss 0 | In the NIC, before any queue. The host was not slow; the card could not deliver | "The card could not deliver" below |
| VPP's rx-miss (`/if/rx-miss`, the PMD's out of buffer) | The receive queue was full: a worker did not poll for longer than the ring lasts | "A worker did not poll" below |
| VPP's `drops`, a node's error counter, `tx-error` | In the graph or at transmit | `show errors`, the node's own counters, after the run |
| The generator's count only, nothing at the box | Not the box: the generator's own port, or control frames counted as traffic (#832) | The generator's `rx_discards_phy`, its pause counters |

A ConnectX port stays the kernel's too, so its counters are read
through the kernel interface while DPDK forwards. An Intel port on
vfio-pci has only VPP's counters.

Prove which side you are on by making the other one happen: take a
worker off its CPU on purpose (a SCHED_FIFO spinner pinned to it for
50 ms) and see rx-miss move and `rx_discards_phy` stay. That test took
one minute and was run in hour ten.

## The card could not deliver (rx_discards_phy, rx-miss 0)

Check in this order; each was a real cause or a real trap on the lab.

1. **The port's receive buffer.** `dcb buffer show dev <interface>`.
   A ConnectX card cuts buffer 0 from the whole (262,016 bytes on a
   ConnectX-5) to 20,352 when pause frames are turned off, which the
   user plane does by default (ADR 0115). The user plane sets it back
   (PFC-6, #842); if it reads short, that code did not run or was
   refused: look for "receive buffer" in the agent's log.
2. **Memory on the user plane's NUMA node.** The card writes into the
   user plane's memory and shares that node's memory channels with
   everything else. A build, a CI job, a backup or a test binary
   using memory there makes the card discard. Test it: a memory
   writer bound to the node (`numactl --membind=<node>`) against the
   same one bound to the other node. The suites hold other units'
   memory away for a run (`tests/lib/load/node.sh memory-away`); a
   production host has nothing that does (#844).
3. **How close the host is to its edge.** `ethtool -S | grep
   outbound_pci_stalled_wr` is the share of the last second the card
   had frames and no PCIe credit to write them. On the lab it reads
   about one per cent for every 10 Gb/s each way with nothing else
   running. `dmidecode -t memory` says how many memory channels are
   populated (the lab's nodes have three of six a socket), `lspci
   -vv` the slot's speed against the card's.
4. **The PCIe link itself.** `tx_pci_signal_integrity` in `ethtool
   -S` counts link recoveries; the root port's correctable error
   status (`lspci -vvv`, CESta) latches a bad TLP. Read both across an
   event before blaming the link: on the lab they did not move.
5. **Flow control.** With pause on, a port never discards here: it
   slows the sender instead, and every limit reads as the sender's.
   v0 ran that way. `ethtool -a`, and the pause counters.

## A worker did not poll (rx-miss)

1. The ring's depth in time: descriptors a queue divided by packets a
   second a queue. An mlx5 queue has 8,192, about 6.7 ms at 30 Gb/s
   over eight workers. A stall shorter than that loses nothing.
2. What ran on the worker's CPU: ftrace `sched_switch`, irq, softirq,
   timer and workqueue events with `tracing_cpumask` on the workers'
   CPUs only. On an isolated host (isolcpus, nohz_full, rcu_nocbs)
   expect almost nothing. The kernel's periodic work on a polling CPU
   is `node.sh isolate`'s subject (design/load.md).
3. The barrier: `event-logger trace barrier`, read after the run.
   Never `show runtime`, `show hardware-interfaces` or an event-logger
   resize while traffic flows: each stops the workers and the loss
   you then measure is your own.
4. The main thread never touches a packet. It stalls workers only
   through the barrier. Moving things off its CPU changes rx-miss if
   it changes anything; it cannot change `rx_discards_phy`.

## How to work, so it takes an hour and not a day

- **Get a timestamp on the loss before any theory.** Log the counter
  every 2 s beside the run (`ethtool -S` from a housekeeping CPU is
  harmless: 970,000 device queries under load cost nothing). The
  suites read it only around a trial, so their result files cannot
  say when.
- **Know the pass rate before believing a pass.** The soak failed six
  times in ten unchanged. Two passes after a change mean nothing, and
  three did not either. Say "n of m", never "fixed".
- **Make it happen on demand.** A cause is found when you can switch
  the loss on and off: the same box, minutes apart, one thing changed,
  both directions, twice. Then raise the rate or the dose until one
  trial takes a minute. If a twenty times larger dose loses nothing,
  that was not the cause.
- **Replay a suspect from outside VPP.** The main thread's queries of
  the card were suspected for hours; the same ioctls from a script at
  ninety times the rate cleared them in ten minutes.
- **Your own instruments are suspects.** A profiler in frequency mode
  turns the tick back on on nohz_full CPUs; a trace dump, a build or a
  Python analysis on the box node uses memory on the user plane's
  node; a pull request's CI job runs on the lab nodes. Check the
  journal (`Running job`) and your own commands against every event.
- **Never use `pkill -f` or `pgrep -f` with a pattern your own
  command line contains.** It killed or hung the session four times.
- **Write what each run showed, not what it suggests.** The issue is
  the record; superseded conclusions are said to be superseded.

## Where the detail is

`context/research/port-flow-control.md` (every measurement of #842),
`context/design/load.md` (the rig, what each check is for),
`tests/lib/load/node.sh` (isolate, memory-away, flow-control-off),
`docs/hardware/throughput.md`, osvbng #810, #842, #844, #845.
