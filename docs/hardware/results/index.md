# Tested hardware

What osvbng did on real boxes. Each one has a page of its own, with the
same headings, so two can be put side by side. A figure belongs to its
box: the CPU, the card, the slot and the memory decide it as much as
osvbng does.

| Box | CPU | Card | Tested by | Notes |
| --- | --- | --- | --- | --- |
| [HPE DL360 Gen10](hpe-dl360-gen10.md) | 2x Xeon Gold 5120, 2.2 GHz (2017) | ConnectX-5, 2x 100G, in a PCIe 3.0 slot | veesix ::networks | The development lab. Older servers in a poor setup, not a target to aim for |

A dedicated hardware lab is being built, and its boxes will be added
here.

## Add yours

Results from other people's hardware are welcome, good or bad. Open an
[issue](https://github.com/veesix-networks/osvbng/issues) with what you
have, or a pull request that adds a page beside this one:

```markdown
# <Vendor and model>

## The box
CPU, sockets, memory and how many channels are filled, the card and its
slot, osvbng's version, bare metal or a virtual machine.

## How it was set up
The CPUs of the user plane, the workers, the settings changed from their
defaults.

## Forwarding
The access type and tags, the packet sizes, the rate each way with
nothing lost, by number of workers. What stopped it going faster.

## Subscribers
How many, of what kind, and how long until all were online.

## Worth knowing
Anything another person with this box should be told.
```
