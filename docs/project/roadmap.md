# Roadmap

What is coming is kept where the work is: in the issues of
[osvbng](https://github.com/veesix-networks/osvbng), grouped by
milestone. This page says how to read them and what the shape of the
next year is.

## How to read it

| Where an issue is | What it means |
| --- | --- |
| In a release's milestone, such as [1.3.0](https://github.com/veesix-networks/osvbng/milestone/4) | Confirmed for that release |
| In [later](https://github.com/veesix-networks/osvbng/milestone/3) | Wanted and not scheduled: a candidate, not a promise |
| In no milestone | Not decided yet |

Inside a release the order is the [project board's](https://github.com/orgs/veesix-networks/projects/6) Roadmap
view: each release's issues from the top down, with where each one
stands. The top issue that is Ready is the next to be worked.

The maintainers review all of it every Monday: new issues are given a
milestone or closed with the reason, and the order is checked against
what has merged. Each review is an issue titled `Review, <date>`.

There are no dates. A release is cut when what its milestone holds is
done and every suite, each NIC's own and the acceptance suite pass on
it.

## 1.1.0

The release of the second milestone of the plan: a box, or a pair of
boxes, that a small ISP can run production on and that survives the
loss of one. Fourteen acceptance cases on an installed pair define it,
and all of them pass. Its notes are on the
[Changelog](../changelog.md); what is still to land is in its
[milestone](https://github.com/veesix-networks/osvbng/milestone/1).

## 1.2.0

Built, or being finished:

- **Traffic over every worker.** The card, or the user plane where the
  card cannot, shares out QinQ, PPPoE, L2 lines, MPLS and the calls of one
  L2TP tunnel. [Choosing hardware](../hardware/index.md) says what each
  card does.
- **Workers beside the cards.** The user plane works out where its workers
  run at each start, so a change of CPUs, sockets or cards needs nothing
  set again. The rates with a card in each of two sockets are not
  measured yet.
- **The load of a user plane, shown.** Its workers, queues and losses are
  in its state, and one command writes a capture for support.
- **Large packets and more tag types.** Packets over 1500 octets and
  fragments checked over every access type, and outer tags of 0x9100 and
  0x9200.
- **A VM by one script.** A KVM host set up and osvbng installed in its VM.
- **A test for your own card.** One command measures a server or a network
  card.
- **NAT that needs no sizing.** A pool works with its addresses alone and
  holds what the machine has the memory for.
- **What an operator is told.** What a user plane refuses is shown with its
  reason, and a commit that deletes a circuit or needs a dataplane restart
  asks first.
- **A dead routing daemon back at once,** not five seconds later.
- **More proven before every release.** An update from the last release and
  back with subscribers online, the subscribers one box holds, and sessions
  ended under traffic.

## 1.3.0

Confirmed:

- **A shell for the CLI.** Tab completion, `?` in place, and edit
  modes (`edit network-instances network-instance default`), beside
  the one-shot commands there are today.
- **A show that is bounded.** A list of tens of thousands of
  subscribers paged and filtered in the control plane, where today it
  is built whole.
- **A suite for every guide, and packs.** The remaining guides
  followed as written by a suite each, and the `junos-style`,
  `ios-style` and `xr-style` packs of CLI aliases.
- **A standing audit.** The kernel, the dataplane and the intended
  configuration checked against each other continuously, with what is
  still polled started by events.
- **A faster port where DPDK cannot run.** AF_XDP for virtual machines
  and for NICs osvbng does not support under DPDK, where `af_packet`
  is the only choice today. It is measured first, and built if it is
  clearly faster.
- **One container image.** A whole osvbng in one container, or one role
  of it.
- **Two CPU sockets, measured.** The rates with a card in each.

## Later

Candidates, in no order: pseudowire and SR-MPLS as access transports,
lawful intercept, 464XLAT for IPv6-only subscribers, authentication
driven by DHCP options, and the distribution work of the plan's last
milestone (one control plane cluster over user planes at many sites).

## Being researched

Not a feature and not a promise: a question being answered beside the
1.x releases, which it does not delay.

- **User planes without VPP.** osvbng's user plane is an agent beside
  a dataplane, and VPP is the only dataplane today. Two others are
  being looked at: the Linux kernel with eBPF, for cloud instances and
  small machines where VPP and DPDK fit poorly, and a switch chip
  under a network operating system (NOSaic first, Broadcom in
  general), for a BNG on the switch that already faces the access
  network. A first experiment forwarded an IPoE subscriber in hardware
  on a Broadcom switch with the control plane unchanged. The question
  is whether building these properly is worth it, and it is answered
  by getting the Linux one close to what VPP does and measuring it.
  VPP stays the reference. What has been found, the code of the
  experiment and where it stands are in
  [#943](https://github.com/veesix-networks/osvbng/issues/943).

## Asking for something

Open an issue from the feature template with the problem an operator
has. It becomes part of this page when a maintainer has agreed the
problem and given it a milestone. See
[Contributing](contributing.md).
