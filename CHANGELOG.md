# Changelog

## [1.4.0](https://github.com/veesix-networks/osvbng/compare/v1.3.1...v1.4.0) (2027-01-02)


### Added

* **cli:** show of a list prints its first 1000 rows in a quarter of a second at any size, with -where and -all ([#1108](https://github.com/veesix-networks/osvbng/issues/1108)) ([792f7a7](https://github.com/veesix-networks/osvbng/commit/792f7a714317ae8bb238385185d56bd4fdbb7801))
* **routing:** an L3VRF keeps a name longer than 15 characters, with nothing more to configure ([#1103](https://github.com/veesix-networks/osvbng/issues/1103)) ([355539d](https://github.com/veesix-networks/osvbng/commit/355539d1b682551e797585bd9b6396e92e317fa7))


### Fixed

* **routing:** a deleted VRF no longer leaves the user plane asking FRR to remove it every two seconds ([#1102](https://github.com/veesix-networks/osvbng/issues/1102)) ([859c6c5](https://github.com/veesix-networks/osvbng/commit/859c6c58c2c49e2c97f0a1d08e789054e5a3a802))


### Performance

* **cli:** a show of every subscriber is sent as its table and read by four readers: 50,000 rows in 80 ms ([#1112](https://github.com/veesix-networks/osvbng/issues/1112)) ([1959321](https://github.com/veesix-networks/osvbng/commit/19593214fc2191206d7831d9e941c41d70df8d97))
* **cli:** every command starts a quarter of a second sooner, and so does the control plane ([#1107](https://github.com/veesix-networks/osvbng/issues/1107)) ([d15c0f2](https://github.com/veesix-networks/osvbng/commit/d15c0f2af79215e45a93a27c7ef0003af80927b4))
* **cp:** reading the subscriber list allocates a quarter less, and every punt 9 KB less ([#1105](https://github.com/veesix-networks/osvbng/issues/1105)) ([446b94d](https://github.com/veesix-networks/osvbng/commit/446b94df0d2a584f8e1ee1aac08a15b32aa4f163))

## [1.3.1](https://github.com/veesix-networks/osvbng/compare/v1.3.0...v1.3.1) (2027-01-01)


### Fixed

* **aaa:** a static address with no pool is routed in the instance radius names ([#1098](https://github.com/veesix-networks/osvbng/issues/1098)) ([3cf7451](https://github.com/veesix-networks/osvbng/commit/3cf7451d2d8edda9beb21a18d6d50abe0ed6abd3))
* **aaa:** the shipped cisco map reads the instance and the policies with the ip: prefix ios xe sends ([#1092](https://github.com/veesix-networks/osvbng/issues/1092)) ([18b13fc](https://github.com/veesix-networks/osvbng/commit/18b13fcd33051b926c6c2f5c722b0d6c448ac81f))
* **netinst:** an l3vrf whose name cannot be a kernel device's is refused at commit ([#1093](https://github.com/veesix-networks/osvbng/issues/1093)) ([63ae653](https://github.com/veesix-networks/osvbng/commit/63ae65381af3be2a9247feeecbbae19d6b9348b9))
* **up:** a deleted l3vrf leaves no table in vpp and no vrf in frr ([#1099](https://github.com/veesix-networks/osvbng/issues/1099)) ([5b7dd43](https://github.com/veesix-networks/osvbng/commit/5b7dd43ccc6d2acf9df879b916005b1ed80b1912))
* **up:** an untagged uplink leaving an instance returns its port to the default table ([#1094](https://github.com/veesix-networks/osvbng/issues/1094)) ([49192af](https://github.com/veesix-networks/osvbng/commit/49192afcfcfadad3df2d6ddca6293950f9492ae5))

## [1.3.0](https://github.com/veesix-networks/osvbng/compare/v1.2.3...v1.3.0) (2027-01-01)


### Added

* **access:** a circuit's port is in a resilience group, a group of one user plane included ([#1084](https://github.com/veesix-networks/osvbng/issues/1084)) ([d458633](https://github.com/veesix-networks/osvbng/commit/d458633403dc56a6aaec9ac94fa6e932409526d4))
* **up:** a port's receive and transmit ring sizes can be set ([#1066](https://github.com/veesix-networks/osvbng/issues/1066)) ([130c188](https://github.com/veesix-networks/osvbng/commit/130c188d5cc554845fb583071eb2e408fa208b56))
* **update:** the plan refuses a running configuration the release does not take, and a circuit in no group is answered nothing ([#1085](https://github.com/veesix-networks/osvbng/issues/1085)) ([b28997d](https://github.com/veesix-networks/osvbng/commit/b28997dd1bafb7ce7cea7ad4f1ed7c695e978afb))


### Fixed

* **up:** a port that is down when its group activates is asked for promiscuous mode at once ([#1087](https://github.com/veesix-networks/osvbng/issues/1087)) ([d881c00](https://github.com/veesix-networks/osvbng/commit/d881c005d6e9414085b6d3290388fd26ece496bf))

## [1.2.3](https://github.com/veesix-networks/osvbng/compare/v1.2.2...v1.2.3) (2026-12-31)


### Fixed

* **up:** a circuit retuned on a grouped port is put back in its group ([#1061](https://github.com/veesix-networks/osvbng/issues/1061)) ([b07269b](https://github.com/veesix-networks/osvbng/commit/b07269b502ce93c21df1a15dd1149edfe1a5a30a))
* **up:** a resynchronization with the kernel drops a path the kernel dropped ([#1070](https://github.com/veesix-networks/osvbng/issues/1070)) ([f1cee1e](https://github.com/veesix-networks/osvbng/commit/f1cee1e73f05e219be96fc9c659346eab25847b1))
* **up:** an x710 port carries a full-size packet behind two tags ([#1068](https://github.com/veesix-networks/osvbng/issues/1068)) ([91702e6](https://github.com/veesix-networks/osvbng/commit/91702e6704c0671a520868494270de145d63a880))

## [1.2.2](https://github.com/veesix-networks/osvbng/compare/v1.2.1...v1.2.2) (2026-12-30)


### Fixed

* **cp:** a dhcpdecline for an address that is not the client's withholds nothing ([#1051](https://github.com/veesix-networks/osvbng/issues/1051)) ([825d9c4](https://github.com/veesix-networks/osvbng/commit/825d9c4e1f4e7fed665060d8102a0895baa3ca61))
* **cp:** a dhcpv4 reply returns the client identifier and is never shorter than a bootp message ([#1050](https://github.com/veesix-networks/osvbng/issues/1050)) ([2b25a55](https://github.com/veesix-networks/osvbng/commit/2b25a55d29a53149ccdfae0a6f2047a17a314660))
* **cp:** a pppoe session of a linux client no longer waits a restart timer for our first configure-request ([#1052](https://github.com/veesix-networks/osvbng/issues/1052)) ([600a1bf](https://github.com/veesix-networks/osvbng/commit/600a1bfd4ae71a6f85afd6bbd5163eb13fec10ad))
* **cp:** a session its user plane will not take ends with lost service instead of staying online unforwarded ([#1053](https://github.com/veesix-networks/osvbng/issues/1053)) ([1a2008c](https://github.com/veesix-networks/osvbng/commit/1a2008c080af361229f303d39215d15f3cbb3b3b))
* **dhcpv6:** a release or renew a subscriber sends by unicast to its server is relayed, not discarded ([#1040](https://github.com/veesix-networks/osvbng/issues/1040)) ([fd443e4](https://github.com/veesix-networks/osvbng/commit/fd443e42b76fb226b90aa2a315f37487fd688f3b))
* **dhcpv6:** replies to an ipoe subscriber leave from the group's link-local, which a cpe's firewall accepts ([#1042](https://github.com/veesix-networks/osvbng/issues/1042)) ([b57f007](https://github.com/veesix-networks/osvbng/commit/b57f007a02de3aac6bd2facc1087af4c6756cdc3))
* **up:** a dataplane that has just died is not taken for a running one while the kernel reaps it ([#1056](https://github.com/veesix-networks/osvbng/issues/1056)) ([9790499](https://github.com/veesix-networks/osvbng/commit/97904991987783087bcfd9c24380bd2db1ff589d))
* **up:** a kernel resynchronization that does not complete no longer removes addresses, neighbours and routes ([#1035](https://github.com/veesix-networks/osvbng/issues/1035)) ([0bae3f0](https://github.com/veesix-networks/osvbng/commit/0bae3f0340a2203ce8bfb2dc4c389182d1fa9261))
* **up:** a subscriber's ping of its default router from its link-local is answered, on ipoe and inside pppoe ([#1045](https://github.com/veesix-networks/osvbng/issues/1045)) ([1090a85](https://github.com/veesix-networks/osvbng/commit/1090a858e1b6f0f49e6549072a41d24c61bcaa1b))
* **up:** an lns answers a subscriber's ping and neighbor solicitation of its link-local, and solicits for none on the core ([#1046](https://github.com/veesix-networks/osvbng/issues/1046)) ([9ee72c0](https://github.com/veesix-networks/osvbng/commit/9ee72c0d252f6e3e3b20868043af7e1d89e6d909))

## [1.2.1](https://github.com/veesix-networks/osvbng/compare/v1.2.0...v1.2.1) (2026-12-29)


### Fixed

* **pipeline:** a user plane at its session limit admits no further subscriber ([#1021](https://github.com/veesix-networks/osvbng/issues/1021)) ([74d4fb2](https://github.com/veesix-networks/osvbng/commit/74d4fb203011900aabf62acc8b4eeb09e6db0e7c))
* **routing:** a member whose zebra is away is not ready for its groups ([#1028](https://github.com/veesix-networks/osvbng/issues/1028)) ([eedebb6](https://github.com/veesix-networks/osvbng/commit/eedebb64d1f52690ce31b3925b337910de8c5df9))
* **routing:** a member's lost neighbour is read at once, not up to a second after the route left ([#1025](https://github.com/veesix-networks/osvbng/issues/1025)) ([4033486](https://github.com/veesix-networks/osvbng/commit/403348671c9be12b4f9e4d4d36d78e65d32facf8))
* **up:** a stopped dataplane's exit and a dropped kernel subscription are acted on at once ([#1024](https://github.com/veesix-networks/osvbng/issues/1024)) ([5ecb72f](https://github.com/veesix-networks/osvbng/commit/5ecb72fe1c848214cdf285862718edfed786316a))


### Performance

* **l2tp:** an lns acknowledges a full receive window at once, not 100 ms later ([#1026](https://github.com/veesix-networks/osvbng/issues/1026)) ([7fba0b2](https://github.com/veesix-networks/osvbng/commit/7fba0b20cee73330581279a142bf2c84e27d17c1))

## [1.2.0](https://github.com/veesix-networks/osvbng/compare/v1.1.0...v1.2.0) (2026-12-28)


### Added

* **access:** an outer tag may be 0x9100 or 0x9200 ([#922](https://github.com/veesix-networks/osvbng/issues/922)) ([48ef3ac](https://github.com/veesix-networks/osvbng/commit/48ef3acb19d5f6909044a7e7c29e211adbebcc2c))
* **cgnat:** a pool sizes itself, holds what fits, and takes a new prefix without ending a session ([#946](https://github.com/veesix-networks/osvbng/issues/946)) ([f73601d](https://github.com/veesix-networks/osvbng/commit/f73601dde21cf3b23d2896c227b1464a09e2ee2e))
* **cgnat:** a pool's memory is taken whole at its commit, or the pool is refused ([#940](https://github.com/veesix-networks/osvbng/issues/940)) ([36daa80](https://github.com/veesix-networks/osvbng/commit/36daa80126791c55a1e21047437875dec507e7e7))
* **cp:** deleting a circuit asks for the entity-disruptive acknowledgement ([#950](https://github.com/veesix-networks/osvbng/issues/950)) ([cd8864d](https://github.com/veesix-networks/osvbng/commit/cd8864d02e6a9d7b5b9ded504e59992a3093de6d))
* **cp:** what a user plane refuses is shown with its reason ([#953](https://github.com/veesix-networks/osvbng/issues/953)) ([bf4eb4e](https://github.com/veesix-networks/osvbng/commit/bf4eb4e34664a54041c54b17e788cd7711cf60bd))
* **deploy:** an installed host's user plane counts its own workers ([#936](https://github.com/veesix-networks/osvbng/issues/936)) ([4daed30](https://github.com/veesix-networks/osvbng/commit/4daed3038032e74b3bd55d294ccac0e35a80f6f1))
* **deploy:** one script installs the VM: it fetches the release, asks in dialog boxes, and ends with a running BNG ([#899](https://github.com/veesix-networks/osvbng/issues/899)) ([9516708](https://github.com/veesix-networks/osvbng/commit/95167081394597613e7f4a719e9c2137f2d03d5e))
* **l2tp:** one tunnel's calls reach every worker, on every card and in containers ([#905](https://github.com/veesix-networks/osvbng/issues/905)) ([00f93c6](https://github.com/veesix-networks/osvbng/commit/00f93c6da4847f5a0fa431ae5912cdf59e21e99d))
* **up:** every kind of traffic reaches every worker on an x520 and its virtual functions ([#918](https://github.com/veesix-networks/osvbng/issues/918)) ([a424c67](https://github.com/veesix-networks/osvbng/commit/a424c67a1b2fcbcce16f35d45b6f77e35fc99d66))
* **up:** mpls from the core reaches every worker on an x520 and in containers ([#914](https://github.com/veesix-networks/osvbng/issues/914)) ([e81b6be](https://github.com/veesix-networks/osvbng/commit/e81b6be840319a8f5332dc94002f3587ad025bbb))
* **up:** the workers are placed beside the cards and follow the machine at every start ([#935](https://github.com/veesix-networks/osvbng/issues/935)) ([9bf4d6e](https://github.com/veesix-networks/osvbng/commit/9bf4d6ecda97d51c1938f632a5964a732d824e46))
* **up:** workers on another CPU socket than the cards are said at startup and in the state ([#934](https://github.com/veesix-networks/osvbng/issues/934)) ([0ea3914](https://github.com/veesix-networks/osvbng/commit/0ea3914dbfe5618f478352254884b71d226927ce))
* **user-planes:** a user plane's workers, queues and losses are in its state, and one command writes a support capture ([#924](https://github.com/veesix-networks/osvbng/issues/924)) ([5ea315b](https://github.com/veesix-networks/osvbng/commit/5ea315ba6095857df70089584f9edf53645bcc01))
* **user-planes:** packets a card had no room for are counted in the state ([#931](https://github.com/veesix-networks/osvbng/issues/931)) ([01c9501](https://github.com/veesix-networks/osvbng/commit/01c95015a31a5525c0b7bd6917305713e2bd09b9))
* **user-planes:** the state says which traffic software shares out, and how full each worker is ([#930](https://github.com/veesix-networks/osvbng/issues/930)) ([b25d634](https://github.com/veesix-networks/osvbng/commit/b25d63460e5ccf3f64a34de3ca2c16ee291c7813))


### Fixed

* **cli:** a number is taken for the workers of a user plane ([#952](https://github.com/veesix-networks/osvbng/issues/952)) ([3adf16f](https://github.com/veesix-networks/osvbng/commit/3adf16f2741f6487fcf8bd90894c594ed44335ba))
* **cp:** a vote that arrives after its round no longer holds a voter of the pair ([#969](https://github.com/veesix-networks/osvbng/issues/969)) ([e820e2b](https://github.com/veesix-networks/osvbng/commit/e820e2b7c7c96db0f1a443ec3b43bda648a3e6c5))
* **cp:** adding a user plane whose dataplane runs asks for the restart its settings take ([#951](https://github.com/veesix-networks/osvbng/issues/951)) ([33d6021](https://github.com/veesix-networks/osvbng/commit/33d6021fa05588e285d7cc142180f9e269ee62cc))
* **deploy:** the host says at login how the install ended, the VM takes the host's authorised keys, and the next steps are numbered ([#903](https://github.com/veesix-networks/osvbng/issues/903)) ([9040f5e](https://github.com/veesix-networks/osvbng/commit/9040f5edb246b8a62ba54a0cef637aebcfd922e8))
* **deploy:** the host script binds no port, and lists the VM's devices for the operator to name ([#901](https://github.com/veesix-networks/osvbng/issues/901)) ([555034f](https://github.com/veesix-networks/osvbng/commit/555034f04659af3e1498cb50d74880ccdbb78515))
* **deploy:** the host script's defaults give the VM the whole port, the CPUs beside its NICs and the memory free on their node ([#902](https://github.com/veesix-networks/osvbng/issues/902)) ([94dd23d](https://github.com/veesix-networks/osvbng/commit/94dd23d9cb67b50241b375a30dd5b0366d014dc9))
* **ipoe:** a session a router solicitation started whose ending was refused is ended at the next commit ([#986](https://github.com/veesix-networks/osvbng/issues/986)) ([3285673](https://github.com/veesix-networks/osvbng/commit/32856736b7de0063b7adc2a3e0da724f41a871d9))
* **up:** a ConnectX port gives the user plane every UDP port, where its card kept 4791 for RDMA ([#941](https://github.com/veesix-networks/osvbng/issues/941)) ([24e634d](https://github.com/veesix-networks/osvbng/commit/24e634d91f19c77d65a7742ff92fc0aca445a90d))
* **up:** a ConnectX port hears every multicast group when a function of its card is in all-multicast ([#994](https://github.com/veesix-networks/osvbng/issues/994)) ([5fd2d67](https://github.com/veesix-networks/osvbng/commit/5fd2d679389253c0ded658e9f7a41bfce3503b63))
* **up:** a container port keeps sending after a frame its interface refuses ([#929](https://github.com/veesix-networks/osvbng/issues/929)) ([e69599b](https://github.com/veesix-networks/osvbng/commit/e69599b0160451dcd98c10d9411e3b7ed084358f))
* **up:** a dataplane restart that could not start again leaves the running one in place ([#949](https://github.com/veesix-networks/osvbng/issues/949)) ([3a5df25](https://github.com/veesix-networks/osvbng/commit/3a5df2598fbe3379e49f63d3e34f0fcce4d00e53))
* **up:** a dataplane too busy to answer is not taken for a dead one ([#913](https://github.com/veesix-networks/osvbng/issues/913)) ([3c608d2](https://github.com/veesix-networks/osvbng/commit/3c608d28b7d9f8e450d1f4db3c319fdf2f5beafe))
* **up:** a member is not ready on what it read of its neighbors before its routing daemons died ([#980](https://github.com/veesix-networks/osvbng/issues/980)) ([50db4a1](https://github.com/veesix-networks/osvbng/commit/50db4a1d66190abb465cf1a39889c990bee9f514))
* **up:** a port with fewer receive queues than workers uses all it has ([#916](https://github.com/veesix-networks/osvbng/issues/916)) ([a726d87](https://github.com/veesix-networks/osvbng/commit/a726d8761bc6b3fab4fcb120a382b2530e1270d0))
* **up:** a pppoe subscriber's packets over 2,020 octets are no longer dropped on the way up ([#919](https://github.com/veesix-networks/osvbng/issues/919)) ([8fceff9](https://github.com/veesix-networks/osvbng/commit/8fceff90cd5b1b0e0e6909e4079a02c24127dd1b))
* **up:** a routing daemon that dies is restarted at once ([#960](https://github.com/veesix-networks/osvbng/issues/960)) ([bc0b8ec](https://github.com/veesix-networks/osvbng/commit/bc0b8ec53fc081dec93287e93b97105cd57bb6ed))
* **up:** a stopped user plane closes its files and its cards, where a second signal cut it short ([#937](https://github.com/veesix-networks/osvbng/issues/937)) ([0ff1ae7](https://github.com/veesix-networks/osvbng/commit/0ff1ae7f5143f864732dbfb53537a9378fa864e1))
* **up:** a switchover does not wait for the user plane's disk ([#959](https://github.com/veesix-networks/osvbng/issues/959)) ([8f8f4b7](https://github.com/veesix-networks/osvbng/commit/8f8f4b7241b1a735527f976e447d815db74d2791))
* **up:** a user plane's mirror generation follows what it applied, deletions included ([#975](https://github.com/veesix-networks/osvbng/issues/975)) ([aec4c19](https://github.com/veesix-networks/osvbng/commit/aec4c19f702f9bf055f570ca42250074b500e940))
* **up:** dhcp and pppoe answers on an 0x88a8 circuit are behind 0x88a8, not 0x8100 ([#921](https://github.com/veesix-networks/osvbng/issues/921)) ([46fb02a](https://github.com/veesix-networks/osvbng/commit/46fb02a49e2a07636f8bf3bc70ce49f5d772cae6))
* **up:** reading a subscriber's counters, or anything else, never stops forwarding ([#925](https://github.com/veesix-networks/osvbng/issues/925)) ([c1b68f5](https://github.com/veesix-networks/osvbng/commit/c1b68f5c4a39f6171f021ca9ceaa9d4343e1a219))
* **up:** vpp's default memory holds the subscribers a box is sized for ([#926](https://github.com/veesix-networks/osvbng/issues/926)) ([611c6a8](https://github.com/veesix-networks/osvbng/commit/611c6a8d24740f8fc09a50dfa89c52370d5ee1d7))


### Performance

* **up:** eight workers carry up to three times the rate limited traffic ([#928](https://github.com/veesix-networks/osvbng/issues/928)) ([db44422](https://github.com/veesix-networks/osvbng/commit/db44422b677c617c08b0d59dfbdfed381a72d8d3))

## [1.1.0](https://github.com/veesix-networks/osvbng/compare/v1.0.0...v1.1.0) (2026-12-24)


### Added

* **aaa:** radius attribute maps translate vendor attributes to and from osvbng's own ([#840](https://github.com/veesix-networks/osvbng/issues/840)) ([f5988fd](https://github.com/veesix-networks/osvbng/commit/f5988fd427f125bfd370e1bf2af01accb7a1240d))
* **aaa:** radius names a session's network instance and qos policy ([#841](https://github.com/veesix-networks/osvbng/issues/841)) ([565d605](https://github.com/veesix-networks/osvbng/commit/565d605fd6a6cd794de7b5636395b768a671d98b))
* **access:** one circuit holds every c-vlan of an s-vlan, each home's learned at login ([#872](https://github.com/veesix-networks/osvbng/issues/872)) ([06756ce](https://github.com/veesix-networks/osvbng/commit/06756ce3525ca8013f699b9cf36bed4af2e9f6da))
* **box:** an intel port on vfio-pci under compose, proven with lacp on two x520 ports ([#683](https://github.com/veesix-networks/osvbng/issues/683)) ([8f47005](https://github.com/veesix-networks/osvbng/commit/8f470056bcb56f51f3a984c8363c2fd47ba517b7))
* **cli:** one value of a leaf-list is set and deleted alone, a key may hold a slash, and a commit of nothing makes no generation ([#755](https://github.com/veesix-networks/osvbng/issues/755)) ([b71c098](https://github.com/veesix-networks/osvbng/commit/b71c098f3392d776343c78da56eb7c62deca8c3f))
* **cli:** packs of aliases, shorter words of an operator's own for the model's, installed, kept and shared as files ([#771](https://github.com/veesix-networks/osvbng/issues/771)) ([a8232bf](https://github.com/veesix-networks/osvbng/commit/a8232bf3556042c3bfcced71eb188a2de7acaa8a))
* **cli:** request runs any action of the model on the node its words name ([#768](https://github.com/veesix-networks/osvbng/issues/768)) ([6b08cb6](https://github.com/veesix-networks/osvbng/commit/6b08cb62e854c34da0d8921b1693d0b2ff24059f))
* **cli:** set, delete and show take the words down the model in place of a path, and ? says what may follow ([#763](https://github.com/veesix-networks/osvbng/issues/763)) ([87d87ed](https://github.com/veesix-networks/osvbng/commit/87d87edf3eb8cca95dfc560294b7faf2dddc2a17))
* **cli:** show timestamps as UTC times and say that set merges ([#538](https://github.com/veesix-networks/osvbng/issues/538)) ([78872e9](https://github.com/veesix-networks/osvbng/commit/78872e9fb3f2092fcbfa69f0c5e508b4cc375673))
* **cp:** a session keeps the request it was admitted on ([#859](https://github.com/veesix-networks/osvbng/issues/859)) ([d938b54](https://github.com/veesix-networks/osvbng/commit/d938b549057a0f4c256c75dc24b781e9a6642881))
* **cp:** frames toward a user plane wait in a queue of 4096 and the ones shed are counted, with a vxlan wave in the scale suite ([#578](https://github.com/veesix-networks/osvbng/issues/578)) ([91438a5](https://github.com/veesix-networks/osvbng/commit/91438a500f17bc9f1f54b14b5fcd08010cbcad24))
* **cp:** tell systemd when the control plane is ready, so osvbng update works on a pair ([#645](https://github.com/veesix-networks/osvbng/issues/645)) ([64da495](https://github.com/veesix-networks/osvbng/commit/64da495b91048805f54283d97cb66ab42b438926))
* debian 13 packages, a signed release bundle and osvbng update with a dry run, a health check and its own rollback ([#552](https://github.com/veesix-networks/osvbng/issues/552)) ([47b1b78](https://github.com/veesix-networks/osvbng/commit/47b1b788d46ec31bc6adc4191d948f8b9ab9d91d))
* **deploy:** a kvm host and its osvbng vm are set up by one script that asks or takes flags ([#894](https://github.com/veesix-networks/osvbng/issues/894)) ([203aa26](https://github.com/veesix-networks/osvbng/commit/203aa267aafb72b4aef36bdd88210b202c9a77b5))
* **deploy:** a release bundle carries its dependencies, and installs and updates need no network ([#856](https://github.com/veesix-networks/osvbng/issues/856)) ([ff30911](https://github.com/veesix-networks/osvbng/commit/ff3091131d6b3b0d7a3404dcae075c6a83b883bf))
* **deploy:** osvbng vm check and create make a running osvbng VM on a KVM host, with a guide from a bare host ([#862](https://github.com/veesix-networks/osvbng/issues/862)) ([d5b2101](https://github.com/veesix-networks/osvbng/commit/d5b2101a99e644c43c23b204ac7fb2245a3ecfd5))
* **deploy:** updates refuse a release that cannot load the running configuration, proven over every kind of release change ([#861](https://github.com/veesix-networks/osvbng/issues/861)) ([98eb5fb](https://github.com/veesix-networks/osvbng/commit/98eb5fbb144b719453ac847d232e6fa1a2a02a87))
* **gnmi:** an ldp-neighbors show on the osvbng-show origin ([#583](https://github.com/veesix-networks/osvbng/issues/583)) ([f98df68](https://github.com/veesix-networks/osvbng/commit/f98df6892e553d7336d2c4a4872ae83b8149165c))
* **gnmi:** subscribe once and sample on the osvbng-show origin ([#584](https://github.com/veesix-networks/osvbng/issues/584)) ([2e213d5](https://github.com/veesix-networks/osvbng/commit/2e213d5ba757ceb87e388af924624fb13ee09902))
* **helm:** a port of the user plane chart carried by several devices, its members ([#686](https://github.com/veesix-networks/osvbng/issues/686)) ([8e687f7](https://github.com/veesix-networks/osvbng/commit/8e687f78a51b16a8d3496308bb68035a815eec66))
* **host:** device interrupts start on the host's CPUs ([#701](https://github.com/veesix-networks/osvbng/issues/701)) ([16042db](https://github.com/veesix-networks/osvbng/commit/16042dbf01836de88b79928bc187be258d417128))
* **host:** prepare any host for a user plane with osvbng host prepare, and check one ([#698](https://github.com/veesix-networks/osvbng/issues/698)) ([667e9ee](https://github.com/veesix-networks/osvbng/commit/667e9eef5d6fff64d00c596e28d7b78131e8ec98))
* **image:** the vm image logs in as osvbng on the console, with a password that must be changed ([#563](https://github.com/veesix-networks/osvbng/issues/563)) ([ebfcef3](https://github.com/veesix-networks/osvbng/commit/ebfcef3dab510b3ebe533d51819a9c201950e484))
* **install:** a packages-only run and the release's vm image built with it ([#559](https://github.com/veesix-networks/osvbng/issues/559)) ([a48f019](https://github.com/veesix-networks/osvbng/commit/a48f0191e34e73b9c02ccfe5095eb6e935824373))
* **install:** an intel port runs under dpdk on a host install, bound to vfio-pci by the user plane's unit ([#560](https://github.com/veesix-networks/osvbng/issues/560)) ([39ae5c0](https://github.com/veesix-networks/osvbng/commit/39ae5c03dcd412ad61af5cd14d53dcea026773ad))
* **install:** keep the kernel's periodic work off the user plane's CPUs ([#694](https://github.com/veesix-networks/osvbng/issues/694)) ([4bacd88](https://github.com/veesix-networks/osvbng/commit/4bacd88aef8b417e849a3b176a88c33a4c74e456))
* **ipoe:** a bfd session per subscriber, off by default, run by the user plane ([#650](https://github.com/veesix-networks/osvbng/issues/650)) ([495455b](https://github.com/veesix-networks/osvbng/commit/495455bcad63f1bd8ec98e1e15ea02857090d78e))
* **ipoe:** a dhcpv6 client that unicasts to an upstream server is dropped per rfc9915 and rebinds through the relay ([#662](https://github.com/veesix-networks/osvbng/issues/662)) ([8b9fafe](https://github.com/veesix-networks/osvbng/commit/8b9fafe9813c3f1d6efb5eb656027285ef6505cc))
* **ipoe:** a relayed subscriber's renewals and release reach the relay, and a server's replies are spread over the punt workers ([#580](https://github.com/veesix-networks/osvbng/issues/580)) ([5cc1a23](https://github.com/veesix-networks/osvbng/commit/5cc1a23057560550a6546e54352525114519bafc))
* **ipoe:** a router solicitation starts a session and a neighbour probe ends it ([#591](https://github.com/veesix-networks/osvbng/issues/591)) ([e35bd82](https://github.com/veesix-networks/osvbng/commit/e35bd82edb2ee7a8d1301eb171cd3c6bc44aac8f))
* **ipoe:** slaac, a /64 of the subscriber's own advertised to it alone ([#590](https://github.com/veesix-networks/osvbng/issues/590)) ([d45fc11](https://github.com/veesix-networks/osvbng/commit/d45fc111010b86d09dfb37d1a620354d35e915d2))
* **l2tp:** a burst of tunnelled calls no longer stalls every tunnel, and the data format is 2 with a way back ([#576](https://github.com/veesix-networks/osvbng/issues/576)) ([0bc660b](https://github.com/veesix-networks/osvbng/commit/0bc660bb779c04f7e132e182ff9ff1bb1e428c83))
* **l2tp:** the receive window a tunnel profile advertises defaults to 16 ([#582](https://github.com/veesix-networks/osvbng/issues/582)) ([b35bf37](https://github.com/veesix-networks/osvbng/commit/b35bf377d5a9291c7d2c77bee9e91cf106470aea))
* **nat:** a static prefix translates every address of an inside prefix ([#682](https://github.com/veesix-networks/osvbng/issues/682)) ([2818bd1](https://github.com/veesix-networks/osvbng/commit/2818bd14e1f191e7128857fdb581579b10f6ea16))
* osvbng install, a release installed on a debian host in five bounded, logged and resumable steps ([#554](https://github.com/veesix-networks/osvbng/issues/554)) ([b6ae567](https://github.com/veesix-networks/osvbng/commit/b6ae567e86746f0165cf2f088b70e334950c8fbb))
* **pppoe:** dhcpv6 inside a pppoe or l2tp lns session can be relayed or proxied to external servers ([#595](https://github.com/veesix-networks/osvbng/issues/595)) ([f74f2e5](https://github.com/veesix-networks/osvbng/commit/f74f2e5d418aa60f31f356343ff2695aec546ca5))
* **routing:** a resilience group can hand its sessions' routes to frr, tagged by radius, for the operator to advertise ([#729](https://github.com/veesix-networks/osvbng/issues/729)) ([c3e2824](https://github.com/veesix-networks/osvbng/commit/c3e2824072be34a2b7a8e81ebc7fdc6ecdbb50a2))
* under overload the punt path drops what starts a session before what continues or ends one, and counts each ([#561](https://github.com/veesix-networks/osvbng/issues/561)) ([d942641](https://github.com/veesix-networks/osvbng/commit/d9426414a84ade3c6e2d3ac6761be134fb1d024f))
* **up:** a batch's sessions are applied together, and the dhcp and pppoe discovery policers default to 20000 ([#570](https://github.com/veesix-networks/osvbng/issues/570)) ([f780b2a](https://github.com/veesix-networks/osvbng/commit/f780b2abfc1571850207355b5fc586fee5bae2d1))
* **up:** a card spreads qinq, pppoe and l2 line traffic over every worker itself ([#884](https://github.com/veesix-networks/osvbng/issues/884)) ([c745d55](https://github.com/veesix-networks/osvbng/commit/c745d55f0c0f958b31cbb53d3fd7f83a9aabaff1))
* **up:** a port carried by several links, with lacp ([#676](https://github.com/veesix-networks/osvbng/issues/676)) ([556dda5](https://github.com/veesix-networks/osvbng/commit/556dda5215253af1b74bfd429e32591b9a1e96fc))
* **up:** a user plane receives single-segment unless it carries jumbo frames ([#707](https://github.com/veesix-networks/osvbng/issues/707)) ([db6f1d5](https://github.com/veesix-networks/osvbng/commit/db6f1d53203346c02e0b1ac432057a1a1495e377))
* **up:** a user plane says what its host lacks for its workers, in its log and its state ([#700](https://github.com/veesix-networks/osvbng/issues/700)) ([f0f5292](https://github.com/veesix-networks/osvbng/commit/f0f5292717ccacea22cc29cd03d9ea9556459b29))
* **up:** a user plane with connectx ports starts with no buffer setting, its default pool beside their receive rings ([#691](https://github.com/veesix-networks/osvbng/issues/691)) ([b4293f8](https://github.com/veesix-networks/osvbng/commit/b4293f8ebcd47cee9a6b92399deabc3cf642e3ee))
* **up:** a user plane's ports are bound to its devices in its configuration ([#858](https://github.com/veesix-networks/osvbng/issues/858)) ([5ccc46e](https://github.com/veesix-networks/osvbng/commit/5ccc46e4211e9a84dfcb625473554366dd60ed8c))
* **up:** a user plane's ports send and obey no pause frames unless asked ([#709](https://github.com/veesix-networks/osvbng/issues/709)) ([525eac1](https://github.com/veesix-networks/osvbng/commit/525eac1cda5696f243616717fecbcf6b5e4675b6))
* **up:** routing sessions survive a dataplane restart ([2cd7e68](https://github.com/veesix-networks/osvbng/commit/2cd7e68e0c7cbac123bebc988d8bec5ac02cb618))
* **up:** the agent runs on the cpus its dataplane leaves spare ([#575](https://github.com/veesix-networks/osvbng/issues/575)) ([92a140d](https://github.com/veesix-networks/osvbng/commit/92a140d668158cd0fb49ce8b831fa2da76649e9c))


### Fixed

* **accounting:** a release of many accounted subscribers no longer sheds releases, a final report finds its stop by session ([#587](https://github.com/veesix-networks/osvbng/issues/587)) ([f328bfb](https://github.com/veesix-networks/osvbng/commit/f328bfbdd9c102637077ec6511d54680180b3db7))
* **accounting:** a session ended with lost service while its user plane still holds it draws one stop, with its last counters ([#669](https://github.com/veesix-networks/osvbng/issues/669)) ([cc935b6](https://github.com/veesix-networks/osvbng/commit/cc935b64ed00e889c38e1593978d974b8e67645e))
* **agent:** leave a control plane whose host died for the next address ([#639](https://github.com/veesix-networks/osvbng/issues/639)) ([62b045b](https://github.com/veesix-networks/osvbng/commit/62b045b0a078aaeb6fd8d5f82dfb094c7473c9d9))
* **bfd:** a session put back after a dataplane restart is down with diag 4 ([#656](https://github.com/veesix-networks/osvbng/issues/656)) ([565634b](https://github.com/veesix-networks/osvbng/commit/565634b3940076c986aabc7e328d2681fb69183b))
* **cli:** show a list larger than 4 MiB, some 4,800 subscribers ([#696](https://github.com/veesix-networks/osvbng/issues/696)) ([4e0b7d6](https://github.com/veesix-networks/osvbng/commit/4e0b7d61e08085a0e38c683766e9f5ca0b71279b))
* **cli:** show of a container with nothing under it prints nothing, where it failed with NotFound ([#757](https://github.com/veesix-networks/osvbng/issues/757)) ([22769a4](https://github.com/veesix-networks/osvbng/commit/22769a435ca1a6978afb8f28168f5356a58138ff))
* **cp:** a commit that removes a circuit ends its sessions, and a member drops their ra links with it ([#660](https://github.com/veesix-networks/osvbng/issues/660)) ([9a2e9e4](https://github.com/veesix-networks/osvbng/commit/9a2e9e43a577bf8c5eebd3cfd102118c452f2839))
* **cp:** a control plane stopped as it starts no longer exits 1 from a grpc server that never served ([#556](https://github.com/veesix-networks/osvbng/issues/556)) ([a6bf1cf](https://github.com/veesix-networks/osvbng/commit/a6bf1cff0958cfe07344980b70ae55bb1d12dbe6))
* **cp:** a network instance removed with an interface in it no longer leaves its vrf on the user plane ([#751](https://github.com/veesix-networks/osvbng/issues/751)) ([ba93242](https://github.com/veesix-networks/osvbng/commit/ba93242b005c13b3e42041dd72901f3e6733a79a))
* **cp:** a refused set leaves the candidate as it was, where it left behind the entry its path named ([#765](https://github.com/veesix-networks/osvbng/issues/765)) ([1bdc510](https://github.com/veesix-networks/osvbng/commit/1bdc51024930e8500a657ca20bfac944da8a3647))
* **cp:** an ipv6 address or prefix is checked for its structure when it is set, where its characters alone were ([#766](https://github.com/veesix-networks/osvbng/issues/766)) ([0a1da1a](https://github.com/veesix-networks/osvbng/commit/0a1da1ab357a50f9c847303c02df697cf504a270))
* **cp:** declare a member lost that never associates after the control plane starts ([#640](https://github.com/veesix-networks/osvbng/issues/640)) ([266178d](https://github.com/veesix-networks/osvbng/commit/266178d6caf6b7d09d81c1f4bc99a60629d113d8))
* **cp:** state change notices are never dropped and a user plane's port down is acted on at once, at any number of subscribers ([#869](https://github.com/veesix-networks/osvbng/issues/869)) ([b286d63](https://github.com/veesix-networks/osvbng/commit/b286d633e26c2a2f20e4836b445368d009b4cdc9))
* **dataplane:** size an af_packet port's kernel interface for its circuits' tags ([#625](https://github.com/veesix-networks/osvbng/issues/625)) ([4a10cfe](https://github.com/veesix-networks/osvbng/commit/4a10cfedf6f0957e42bd00b58fdc0695396ab8d9))
* **deploy:** removing the dataplane package stops the user plane and takes its kernel devices, where both were left on the host ([#826](https://github.com/veesix-networks/osvbng/issues/826)) ([259ceca](https://github.com/veesix-networks/osvbng/commit/259ceca9d37cd8f63365b762e7f8ee9549d60f8f))
* **gnmi:** report each module's own organization in capabilities ([#536](https://github.com/veesix-networks/osvbng/issues/536)) ([b118f9f](https://github.com/veesix-networks/osvbng/commit/b118f9f49ac6282792a28ebaf58cc977183ea5e2))
* **image:** boot debian's generic kernel so passed-through intel functions have a driver ([#622](https://github.com/veesix-networks/osvbng/issues/622)) ([9722de7](https://github.com/veesix-networks/osvbng/commit/9722de7d30ed562892f228596ee9b406de22fc8e))
* **install:** an install waiting at a question ends on ctrl-c ([#555](https://github.com/veesix-networks/osvbng/issues/555)) ([7fc1ee1](https://github.com/veesix-networks/osvbng/commit/7fc1ee137e3d8cd74cd5ff6b00557f5ac9dbb8d0))
* **ipoe:** a relayed request's record outlives its timeout, so a silent server is counted and a proxied dhcpv6 client is answered ([#596](https://github.com/veesix-networks/osvbng/issues/596)) ([f7a3523](https://github.com/veesix-networks/osvbng/commit/f7a35233a2a80b84edd7c7c072718db2a6985127))
* **ipoe:** a subscriber back from a power cut gets ipv6 again when only its dhcpv4 names the line ([#868](https://github.com/veesix-networks/osvbng/issues/868)) ([393913c](https://github.com/veesix-networks/osvbng/commit/393913c71ba46daf06b2c3e90dc1cb15a015a66a))
* **l2tp:** a lac session's accounting counts the ip it carried, not its ppp control frames ([#672](https://github.com/veesix-networks/osvbng/issues/672)) ([075596a](https://github.com/veesix-networks/osvbng/commit/075596a3b2631d8b15badbbd6b46d6a56d58d330))
* **l2tp:** a peer's acknowledgement padded by the card is no longer dropped ([#716](https://github.com/veesix-networks/osvbng/issues/716)) ([2a13e44](https://github.com/veesix-networks/osvbng/commit/2a13e4481953969b413f4223c6aa0c11763103d3))
* **l2tp:** an lns call's link opens when its session is applied, not on ppp's restart timer three seconds later ([#670](https://github.com/veesix-networks/osvbng/issues/670)) ([eec1178](https://github.com/veesix-networks/osvbng/commit/eec1178ba516c0fd350eea10d895b8cb85572aa8))
* **nat:** a nat subscriber's dhcp is not handed between workers, where a full queue dropped releases ([#574](https://github.com/veesix-networks/osvbng/issues/574)) ([2c5d148](https://github.com/veesix-networks/osvbng/commit/2c5d14874968b5bde1ddf64e6be4a94cd139b2ee))
* **nat:** a static mapping in its pool's outside instance is refused at commit ([#680](https://github.com/veesix-networks/osvbng/issues/680)) ([118dd9c](https://github.com/veesix-networks/osvbng/commit/118dd9c227d43530d697a5b00fee680b20f4ec0f))
* **nat:** a wave of 50000 nat subscribers holds, and a session is never applied beside its own mapping ([#573](https://github.com/veesix-networks/osvbng/issues/573)) ([6bb8da7](https://github.com/veesix-networks/osvbng/commit/6bb8da76f0596ed335aab0d2945584c4cfeda890))
* **netconf:** carry an action's refusal without the grpc status text ([#539](https://github.com/veesix-networks/osvbng/issues/539)) ([3e6807b](https://github.com/veesix-networks/osvbng/commit/3e6807b76f71f6a37c9c592de71a3b642ba9cd6b))
* **radius:** a server is marked dead only when it answers nothing through a request's schedule ([#589](https://github.com/veesix-networks/osvbng/issues/589)) ([7dbe48f](https://github.com/veesix-networks/osvbng/commit/7dbe48fc86f2c8bf5a27a976bcbe8edaf7631095))
* **routing:** a dual-stack ldp no longer loses its session fifteen seconds after it starts ([#741](https://github.com/veesix-networks/osvbng/issues/741)) ([b8f6f52](https://github.com/veesix-networks/osvbng/commit/b8f6f521b8a453c3b87e230d3cdccfd0bb4288b8))
* **routing:** a member is not ready on a bgp session it has not heard from since its dataplane came back ([#744](https://github.com/veesix-networks/osvbng/issues/744)) ([4c2721c](https://github.com/veesix-networks/osvbng/commit/4c2721c83fafe40f068e4988e0ab9759364f9822))
* **routing:** a vrf fed by the default instance is not ready until the default instance is, where a route kept through a dataplane's death said it was ([#775](https://github.com/veesix-networks/osvbng/issues/775)) ([380ae21](https://github.com/veesix-networks/osvbng/commit/380ae21616d926ea234c03f781a104f2a8f5d321))
* **routing:** hold convergence reads apart from the end of the last read ([#623](https://github.com/veesix-networks/osvbng/issues/623)) ([0825c37](https://github.com/veesix-networks/osvbng/commit/0825c37f12e882cfbf0af102d828d341d86c530c))
* **test:** a deploy wipes the control plane's data again ([#571](https://github.com/veesix-networks/osvbng/issues/571)) ([d0701e4](https://github.com/veesix-networks/osvbng/commit/d0701e4751adae78da050f40cbd69b6e95817bc8))
* **up:** a connectx port carries the port's mtu behind two tags ([#718](https://github.com/veesix-networks/osvbng/issues/718)) ([aab6bff](https://github.com/veesix-networks/osvbng/commit/aab6bff7eb3c113ecd6b2fb8a39a0af4a2b85fe7))
* **up:** a connectx port taken with flow control off keeps its whole receive buffer ([#843](https://github.com/veesix-networks/osvbng/issues/843)) ([0900605](https://github.com/veesix-networks/osvbng/commit/0900605180ac895dca0c722190d29f81587329f5))
* **up:** a dead vpp is relaunched when it exits, with no probe to fail and no backoff before the first attempt ([#743](https://github.com/veesix-networks/osvbng/issues/743)) ([03dbdfe](https://github.com/veesix-networks/osvbng/commit/03dbdfeb5a5a7727b9b2aa41e04c53bbe53e2a7e))
* **up:** a full /dev/shm never ends vpp, and a launch there is no room for is refused with what it needs ([#870](https://github.com/veesix-networks/osvbng/issues/870)) ([de01778](https://github.com/veesix-networks/osvbng/commit/de01778e2b7719734e6472bb227e0d87cd88f055))
* **up:** a kernel device that outlived the dataplane holds only the addresses its interface is configured with ([#750](https://github.com/veesix-networks/osvbng/issues/750)) ([0fcf139](https://github.com/veesix-networks/osvbng/commit/0fcf139296e69a80e5c83a4bee222092b423b368))
* **up:** a kernel interface port has receive offload turned off, so coalesced frames are not dropped at the mtu ([#678](https://github.com/veesix-networks/osvbng/issues/678)) ([5b45430](https://github.com/veesix-networks/osvbng/commit/5b454300f3042250ef2485b6eb8bf09afdc090e9))
* **up:** a kernel interface port is promiscuous, so a real nic passes the group's mac and the subscribers' tags ([#557](https://github.com/veesix-networks/osvbng/issues/557)) ([0ba25f7](https://github.com/veesix-networks/osvbng/commit/0ba25f7720a2a7e8648acc5e0f7de867599a3ed0))
* **up:** a kernel listing interrupted by a change is read again ([#565](https://github.com/veesix-networks/osvbng/issues/565)) ([fb127e2](https://github.com/veesix-networks/osvbng/commit/fb127e24f66ce35337423b496d7c0bcff277dd13))
* **up:** a pair added during a linux-cp synchronization no longer leaves vpp's main thread spinning, and a failed dpdk port configure is reported ([#737](https://github.com/veesix-networks/osvbng/issues/737)) ([36b71c8](https://github.com/veesix-networks/osvbng/commit/36b71c8778c3a4b3db93506b9383dd69370d7ff3))
* **up:** a restarted user plane launches vpp once, not again beside one still bringing its ports up ([#692](https://github.com/veesix-networks/osvbng/issues/692)) ([a4da5b8](https://github.com/veesix-networks/osvbng/commit/a4da5b8249fce31ba0eb1b67d9b678f7b7e73c5e))
* **up:** a restarted vpp holds the l3vpn labels again, the kernel's routes read once it is reprogrammed ([#736](https://github.com/veesix-networks/osvbng/issues/736)) ([b3588d0](https://github.com/veesix-networks/osvbng/commit/b3588d05036605883f6be43de11aeb6447ac01b0))
* **up:** a user plane no longer launches a second vpp beside its first when its connect lands before vpp listens ([#825](https://github.com/veesix-networks/osvbng/issues/825)) ([7e52922](https://github.com/veesix-networks/osvbng/commit/7e52922d25379268bf1c627577cb44c72307537e))
* **up:** a user plane with two connectx ports starts, its buffer pool checked against the rings at the launch ([#690](https://github.com/veesix-networks/osvbng/issues/690)) ([477db8a](https://github.com/veesix-networks/osvbng/commit/477db8a1b91e9167afa00d3bc8d900d16dfb1369))
* **up:** a user plane's shared memory holds its punt region, and a launch that would not fit is refused ([#733](https://github.com/veesix-networks/osvbng/issues/733)) ([c4c6979](https://github.com/veesix-networks/osvbng/commit/c4c6979b47c9727ffdc0d55a81599735b045291a))
* **up:** a virtio port under a host mtu initialises ([#739](https://github.com/veesix-networks/osvbng/issues/739)) ([77d9a23](https://github.com/veesix-networks/osvbng/commit/77d9a23bd4b1116fe360c2bcfc2583190e18a965))
* **up:** an agent told to stop stops at once, so its group stays where it is ([#873](https://github.com/veesix-networks/osvbng/issues/873)) ([a483e3b](https://github.com/veesix-networks/osvbng/commit/a483e3b4db421af4b68556167c3afd11c8d2122b))
* **up:** frr-restart run by hand starts the daemon in the dataplane namespace ([#730](https://github.com/veesix-networks/osvbng/issues/730)) ([2e2c3a6](https://github.com/veesix-networks/osvbng/commit/2e2c3a672d139a0b0a3e25d942410d1443024258))
* **up:** routing removed from an instance and configured again is a member starting, where it read as a lost core and the group moved ([#759](https://github.com/veesix-networks/osvbng/issues/759)) ([fdf0805](https://github.com/veesix-networks/osvbng/commit/fdf080531e09f5ea6c6f34e205a04f751c9459f6))
* **up:** the default buffer pool holds the rings of every dpdk port ([#720](https://github.com/veesix-networks/osvbng/issues/720)) ([e9f0817](https://github.com/veesix-networks/osvbng/commit/e9f0817d4569fde17e8c2f3221737d06618861fe))
* **up:** the default buffer pool holds the transmit rings of connectx ports ([#714](https://github.com/veesix-networks/osvbng/issues/714)) ([fa34e6e](https://github.com/veesix-networks/osvbng/commit/fa34e6e605ce269d33a9882b2f6e0686035f2077))
* **up:** the routes the kernel kept are read the moment a restarted dataplane is restored, not two seconds later ([#745](https://github.com/veesix-networks/osvbng/issues/745)) ([10a2b88](https://github.com/veesix-networks/osvbng/commit/10a2b88bea3d8c949ab53ada5ba114317d35f687))
* **up:** the vpp pin returns to the punt classes, with a class's share of the burst in whole packets ([#566](https://github.com/veesix-networks/osvbng/issues/566)) ([8e3d300](https://github.com/veesix-networks/osvbng/commit/8e3d300dd749215cfba5de75d63baa82f92d20a5))
* **yang:** drop personal attributions from the shipped module descriptions ([#542](https://github.com/veesix-networks/osvbng/issues/542)) ([6bd808f](https://github.com/veesix-networks/osvbng/commit/6bd808f35d0a4052d45072ff1af2392b5ce80022))


### Performance

* **cp:** the journal's pebble sized for its write load, the pipeline's view read without its lock and the timers' walks a chunk at a time ([#545](https://github.com/veesix-networks/osvbng/issues/545)) ([b48f7b7](https://github.com/veesix-networks/osvbng/commit/b48f7b7ff4272c89d9c6214590c943d5b1fbeecd))
* **nat:** a statistics report reads its sessions' nat counters in one call a read, not a call a subscriber ([#586](https://github.com/veesix-networks/osvbng/issues/586)) ([7701057](https://github.com/veesix-networks/osvbng/commit/77010572393f75f0a5c2aa0f24240dbbaf72298e))
* **up:** a counter read names its sessions and costs one dataplane call, never a dump of every session ([#553](https://github.com/veesix-networks/osvbng/issues/553)) ([7a63b26](https://github.com/veesix-networks/osvbng/commit/7a63b26be70ba3beccd8439963f445c1f360db3b))
* **up:** a pppoe port's upstream is shared by the workers, by the card's rule or spread at receive ([#734](https://github.com/veesix-networks/osvbng/issues/734)) ([f8d3c9d](https://github.com/veesix-networks/osvbng/commit/f8d3c9d688ae506c2db541f882b03c6ff4d33114))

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
