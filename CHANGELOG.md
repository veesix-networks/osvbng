# Changelog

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


