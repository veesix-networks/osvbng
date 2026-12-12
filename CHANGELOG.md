# Changelog

## [1.1.0](https://github.com/veesix-networks/osvbng/compare/v1.0.0...v1.1.0) (2026-12-12)


### Added

* **cli:** show timestamps as UTC times and say that set merges ([#538](https://github.com/veesix-networks/osvbng/issues/538)) ([78872e9](https://github.com/veesix-networks/osvbng/commit/78872e9fb3f2092fcbfa69f0c5e508b4cc375673))
* **cp:** frames toward a user plane wait in a queue of 4096 and the ones shed are counted, with a vxlan wave in the scale suite ([#578](https://github.com/veesix-networks/osvbng/issues/578)) ([91438a5](https://github.com/veesix-networks/osvbng/commit/91438a500f17bc9f1f54b14b5fcd08010cbcad24))
* debian 13 packages, a signed release bundle and osvbng update with a dry run, a health check and its own rollback ([#552](https://github.com/veesix-networks/osvbng/issues/552)) ([47b1b78](https://github.com/veesix-networks/osvbng/commit/47b1b788d46ec31bc6adc4191d948f8b9ab9d91d))
* **image:** the vm image logs in as osvbng on the console, with a password that must be changed ([#563](https://github.com/veesix-networks/osvbng/issues/563)) ([ebfcef3](https://github.com/veesix-networks/osvbng/commit/ebfcef3dab510b3ebe533d51819a9c201950e484))
* **install:** a packages-only run and the release's vm image built with it ([#559](https://github.com/veesix-networks/osvbng/issues/559)) ([a48f019](https://github.com/veesix-networks/osvbng/commit/a48f0191e34e73b9c02ccfe5095eb6e935824373))
* **install:** an intel port runs under dpdk on a host install, bound to vfio-pci by the user plane's unit ([#560](https://github.com/veesix-networks/osvbng/issues/560)) ([39ae5c0](https://github.com/veesix-networks/osvbng/commit/39ae5c03dcd412ad61af5cd14d53dcea026773ad))
* **ipoe:** a relayed subscriber's renewals and release reach the relay, and a server's replies are spread over the punt workers ([#580](https://github.com/veesix-networks/osvbng/issues/580)) ([5cc1a23](https://github.com/veesix-networks/osvbng/commit/5cc1a23057560550a6546e54352525114519bafc))
* **ipoe:** a router solicitation starts a session and a neighbour probe ends it ([#591](https://github.com/veesix-networks/osvbng/issues/591)) ([e35bd82](https://github.com/veesix-networks/osvbng/commit/e35bd82edb2ee7a8d1301eb171cd3c6bc44aac8f))
* **ipoe:** slaac, a /64 of the subscriber's own advertised to it alone ([#590](https://github.com/veesix-networks/osvbng/issues/590)) ([d45fc11](https://github.com/veesix-networks/osvbng/commit/d45fc111010b86d09dfb37d1a620354d35e915d2))
* **l2tp:** a burst of tunnelled calls no longer stalls every tunnel, and the data format is 2 with a way back ([#576](https://github.com/veesix-networks/osvbng/issues/576)) ([0bc660b](https://github.com/veesix-networks/osvbng/commit/0bc660bb779c04f7e132e182ff9ff1bb1e428c83))
* **l2tp:** the receive window a tunnel profile advertises defaults to 16 ([#582](https://github.com/veesix-networks/osvbng/issues/582)) ([b35bf37](https://github.com/veesix-networks/osvbng/commit/b35bf377d5a9291c7d2c77bee9e91cf106470aea))
* osvbng install, a release installed on a debian host in five bounded, logged and resumable steps ([#554](https://github.com/veesix-networks/osvbng/issues/554)) ([b6ae567](https://github.com/veesix-networks/osvbng/commit/b6ae567e86746f0165cf2f088b70e334950c8fbb))
* **pppoe:** dhcpv6 inside a pppoe or l2tp lns session can be relayed or proxied to external servers ([#595](https://github.com/veesix-networks/osvbng/issues/595)) ([f74f2e5](https://github.com/veesix-networks/osvbng/commit/f74f2e5d418aa60f31f356343ff2695aec546ca5))
* under overload the punt path drops what starts a session before what continues or ends one, and counts each ([#561](https://github.com/veesix-networks/osvbng/issues/561)) ([d942641](https://github.com/veesix-networks/osvbng/commit/d9426414a84ade3c6e2d3ac6761be134fb1d024f))
* **up:** a batch's sessions are applied together, and the dhcp and pppoe discovery policers default to 20000 ([#570](https://github.com/veesix-networks/osvbng/issues/570)) ([f780b2a](https://github.com/veesix-networks/osvbng/commit/f780b2abfc1571850207355b5fc586fee5bae2d1))
* **up:** the agent runs on the cpus its dataplane leaves spare ([#575](https://github.com/veesix-networks/osvbng/issues/575)) ([92a140d](https://github.com/veesix-networks/osvbng/commit/92a140d668158cd0fb49ce8b831fa2da76649e9c))


### Fixed

* **accounting:** a release of many accounted subscribers no longer sheds releases, a final report finds its stop by session ([#587](https://github.com/veesix-networks/osvbng/issues/587)) ([f328bfb](https://github.com/veesix-networks/osvbng/commit/f328bfbdd9c102637077ec6511d54680180b3db7))
* **cp:** a control plane stopped as it starts no longer exits 1 from a grpc server that never served ([#556](https://github.com/veesix-networks/osvbng/issues/556)) ([a6bf1cf](https://github.com/veesix-networks/osvbng/commit/a6bf1cff0958cfe07344980b70ae55bb1d12dbe6))
* **gnmi:** report each module's own organization in capabilities ([#536](https://github.com/veesix-networks/osvbng/issues/536)) ([b118f9f](https://github.com/veesix-networks/osvbng/commit/b118f9f49ac6282792a28ebaf58cc977183ea5e2))
* **install:** an install waiting at a question ends on ctrl-c ([#555](https://github.com/veesix-networks/osvbng/issues/555)) ([7fc1ee1](https://github.com/veesix-networks/osvbng/commit/7fc1ee137e3d8cd74cd5ff6b00557f5ac9dbb8d0))
* **ipoe:** a relayed request's record outlives its timeout, so a silent server is counted and a proxied dhcpv6 client is answered ([#596](https://github.com/veesix-networks/osvbng/issues/596)) ([f7a3523](https://github.com/veesix-networks/osvbng/commit/f7a35233a2a80b84edd7c7c072718db2a6985127))
* **nat:** a nat subscriber's dhcp is not handed between workers, where a full queue dropped releases ([#574](https://github.com/veesix-networks/osvbng/issues/574)) ([2c5d148](https://github.com/veesix-networks/osvbng/commit/2c5d14874968b5bde1ddf64e6be4a94cd139b2ee))
* **nat:** a wave of 50000 nat subscribers holds, and a session is never applied beside its own mapping ([#573](https://github.com/veesix-networks/osvbng/issues/573)) ([6bb8da7](https://github.com/veesix-networks/osvbng/commit/6bb8da76f0596ed335aab0d2945584c4cfeda890))
* **netconf:** carry an action's refusal without the grpc status text ([#539](https://github.com/veesix-networks/osvbng/issues/539)) ([3e6807b](https://github.com/veesix-networks/osvbng/commit/3e6807b76f71f6a37c9c592de71a3b642ba9cd6b))
* **radius:** a server is marked dead only when it answers nothing through a request's schedule ([#589](https://github.com/veesix-networks/osvbng/issues/589)) ([7dbe48f](https://github.com/veesix-networks/osvbng/commit/7dbe48fc86f2c8bf5a27a976bcbe8edaf7631095))
* **test:** a deploy wipes the control plane's data again ([#571](https://github.com/veesix-networks/osvbng/issues/571)) ([d0701e4](https://github.com/veesix-networks/osvbng/commit/d0701e4751adae78da050f40cbd69b6e95817bc8))
* **up:** a kernel interface port is promiscuous, so a real nic passes the group's mac and the subscribers' tags ([#557](https://github.com/veesix-networks/osvbng/issues/557)) ([0ba25f7](https://github.com/veesix-networks/osvbng/commit/0ba25f7720a2a7e8648acc5e0f7de867599a3ed0))
* **up:** a kernel listing interrupted by a change is read again ([#565](https://github.com/veesix-networks/osvbng/issues/565)) ([fb127e2](https://github.com/veesix-networks/osvbng/commit/fb127e24f66ce35337423b496d7c0bcff277dd13))
* **up:** the vpp pin returns to the punt classes, with a class's share of the burst in whole packets ([#566](https://github.com/veesix-networks/osvbng/issues/566)) ([8e3d300](https://github.com/veesix-networks/osvbng/commit/8e3d300dd749215cfba5de75d63baa82f92d20a5))
* **yang:** drop personal attributions from the shipped module descriptions ([#542](https://github.com/veesix-networks/osvbng/issues/542)) ([6bd808f](https://github.com/veesix-networks/osvbng/commit/6bd808f35d0a4052d45072ff1af2392b5ce80022))


### Performance

* **cp:** the journal's pebble sized for its write load, the pipeline's view read without its lock and the timers' walks a chunk at a time ([#545](https://github.com/veesix-networks/osvbng/issues/545)) ([b48f7b7](https://github.com/veesix-networks/osvbng/commit/b48f7b7ff4272c89d9c6214590c943d5b1fbeecd))
* **nat:** a statistics report reads its sessions' nat counters in one call a read, not a call a subscriber ([#586](https://github.com/veesix-networks/osvbng/issues/586)) ([7701057](https://github.com/veesix-networks/osvbng/commit/77010572393f75f0a5c2aa0f24240dbbaf72298e))
* **up:** a counter read names its sessions and costs one dataplane call, never a dump of every session ([#553](https://github.com/veesix-networks/osvbng/issues/553)) ([7a63b26](https://github.com/veesix-networks/osvbng/commit/7a63b26be70ba3beccd8439963f445c1f360db3b))

## [1.0.0](https://github.com/veesix-networks/osvbng/releases/tag/v1.0.0) (2026-12-08)

osvbng 1.0.0 is a new code base that follows TR-459: the control plane and the VPP user planes are separate programs, on one box, a pair of boxes, or a central control plane with user planes at the sites. It covers everything v0 did. v0 and its documentation stay on the `v0` branch and at [docs.osvbng.v6n.io/v0](https://docs.osvbng.v6n.io/v0/). What it holds is in the [release notes](https://docs.osvbng.v6n.io/changelog/); one box with a ConnectX-5 port held 100,000 dual-stack subscribers, 50,000 IPoE and 50,000 PPPoE together.

Changed since the code base was published:


### Added

* one box holds 100,000 subscribers: the scale suite, stats-size, punt-policers, the pppoe punt defaults, the dataplane backoff and its reason, and a resync that keeps the association ([#527](https://github.com/veesix-networks/osvbng/issues/527)) ([1b0d817](https://github.com/veesix-networks/osvbng/commit/1b0d817ac194d139abfc8bc6414bb843050c644c))
* **pipeline:** a cp that took a session over skips an interim it holds no report for, never one below the last sent ([#529](https://github.com/veesix-networks/osvbng/issues/529)) ([e824d1e](https://github.com/veesix-networks/osvbng/commit/e824d1eeb1882e23b0deb269a74953c7dc5b9fae))


### Fixed

* **l2gw:** circuits that are not l2gw share an s-vlan, only an l2gw circuit's s-vlans are its own ([#528](https://github.com/veesix-networks/osvbng/issues/528)) ([620cbab](https://github.com/veesix-networks/osvbng/commit/620cbabe2e820eaa30826ab7b392805880ea3f94))
* **routing:** a restart of the member's own bgpd under graceful restart is not isolation ([#530](https://github.com/veesix-networks/osvbng/issues/530)) ([57c172a](https://github.com/veesix-networks/osvbng/commit/57c172a94d96c62a6b0f9a31981a41fa957851e4))


### Performance

* **ipam:** a pool's cursor is circular, so a second pass over a pool is not a rescan per subscriber ([#531](https://github.com/veesix-networks/osvbng/issues/531)) ([83cf642](https://github.com/veesix-networks/osvbng/commit/83cf64210ece286a91169eef6312814db5d6ea70))
