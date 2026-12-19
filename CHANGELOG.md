# Changelog

## [1.1.0](https://github.com/veesix-networks/osvbng/compare/v1.0.0...v1.1.0) (2026-12-19)


### Added

* **box:** an intel port on vfio-pci under compose, proven with lacp on two x520 ports ([#683](https://github.com/veesix-networks/osvbng/issues/683)) ([8f47005](https://github.com/veesix-networks/osvbng/commit/8f470056bcb56f51f3a984c8363c2fd47ba517b7))
* **cli:** one value of a leaf-list is set and deleted alone, a key may hold a slash, and a commit of nothing makes no generation ([#755](https://github.com/veesix-networks/osvbng/issues/755)) ([b71c098](https://github.com/veesix-networks/osvbng/commit/b71c098f3392d776343c78da56eb7c62deca8c3f))
* **cli:** set, delete and show take the words down the model in place of a path, and ? says what may follow ([#763](https://github.com/veesix-networks/osvbng/issues/763)) ([87d87ed](https://github.com/veesix-networks/osvbng/commit/87d87edf3eb8cca95dfc560294b7faf2dddc2a17))
* **cli:** show timestamps as UTC times and say that set merges ([#538](https://github.com/veesix-networks/osvbng/issues/538)) ([78872e9](https://github.com/veesix-networks/osvbng/commit/78872e9fb3f2092fcbfa69f0c5e508b4cc375673))
* **cp:** frames toward a user plane wait in a queue of 4096 and the ones shed are counted, with a vxlan wave in the scale suite ([#578](https://github.com/veesix-networks/osvbng/issues/578)) ([91438a5](https://github.com/veesix-networks/osvbng/commit/91438a500f17bc9f1f54b14b5fcd08010cbcad24))
* **cp:** tell systemd when the control plane is ready, so osvbng update works on a pair ([#645](https://github.com/veesix-networks/osvbng/issues/645)) ([64da495](https://github.com/veesix-networks/osvbng/commit/64da495b91048805f54283d97cb66ab42b438926))
* debian 13 packages, a signed release bundle and osvbng update with a dry run, a health check and its own rollback ([#552](https://github.com/veesix-networks/osvbng/issues/552)) ([47b1b78](https://github.com/veesix-networks/osvbng/commit/47b1b788d46ec31bc6adc4191d948f8b9ab9d91d))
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
* **up:** a port carried by several links, with lacp ([#676](https://github.com/veesix-networks/osvbng/issues/676)) ([556dda5](https://github.com/veesix-networks/osvbng/commit/556dda5215253af1b74bfd429e32591b9a1e96fc))
* **up:** a user plane receives single-segment unless it carries jumbo frames ([#707](https://github.com/veesix-networks/osvbng/issues/707)) ([db6f1d5](https://github.com/veesix-networks/osvbng/commit/db6f1d53203346c02e0b1ac432057a1a1495e377))
* **up:** a user plane says what its host lacks for its workers, in its log and its state ([#700](https://github.com/veesix-networks/osvbng/issues/700)) ([f0f5292](https://github.com/veesix-networks/osvbng/commit/f0f5292717ccacea22cc29cd03d9ea9556459b29))
* **up:** a user plane with connectx ports starts with no buffer setting, its default pool beside their receive rings ([#691](https://github.com/veesix-networks/osvbng/issues/691)) ([b4293f8](https://github.com/veesix-networks/osvbng/commit/b4293f8ebcd47cee9a6b92399deabc3cf642e3ee))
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
* **cp:** declare a member lost that never associates after the control plane starts ([#640](https://github.com/veesix-networks/osvbng/issues/640)) ([266178d](https://github.com/veesix-networks/osvbng/commit/266178d6caf6b7d09d81c1f4bc99a60629d113d8))
* **dataplane:** size an af_packet port's kernel interface for its circuits' tags ([#625](https://github.com/veesix-networks/osvbng/issues/625)) ([4a10cfe](https://github.com/veesix-networks/osvbng/commit/4a10cfedf6f0957e42bd00b58fdc0695396ab8d9))
* **gnmi:** report each module's own organization in capabilities ([#536](https://github.com/veesix-networks/osvbng/issues/536)) ([b118f9f](https://github.com/veesix-networks/osvbng/commit/b118f9f49ac6282792a28ebaf58cc977183ea5e2))
* **image:** boot debian's generic kernel so passed-through intel functions have a driver ([#622](https://github.com/veesix-networks/osvbng/issues/622)) ([9722de7](https://github.com/veesix-networks/osvbng/commit/9722de7d30ed562892f228596ee9b406de22fc8e))
* **install:** an install waiting at a question ends on ctrl-c ([#555](https://github.com/veesix-networks/osvbng/issues/555)) ([7fc1ee1](https://github.com/veesix-networks/osvbng/commit/7fc1ee137e3d8cd74cd5ff6b00557f5ac9dbb8d0))
* **ipoe:** a relayed request's record outlives its timeout, so a silent server is counted and a proxied dhcpv6 client is answered ([#596](https://github.com/veesix-networks/osvbng/issues/596)) ([f7a3523](https://github.com/veesix-networks/osvbng/commit/f7a35233a2a80b84edd7c7c072718db2a6985127))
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
* **routing:** hold convergence reads apart from the end of the last read ([#623](https://github.com/veesix-networks/osvbng/issues/623)) ([0825c37](https://github.com/veesix-networks/osvbng/commit/0825c37f12e882cfbf0af102d828d341d86c530c))
* **test:** a deploy wipes the control plane's data again ([#571](https://github.com/veesix-networks/osvbng/issues/571)) ([d0701e4](https://github.com/veesix-networks/osvbng/commit/d0701e4751adae78da050f40cbd69b6e95817bc8))
* **up:** a connectx port carries the port's mtu behind two tags ([#718](https://github.com/veesix-networks/osvbng/issues/718)) ([aab6bff](https://github.com/veesix-networks/osvbng/commit/aab6bff7eb3c113ecd6b2fb8a39a0af4a2b85fe7))
* **up:** a dead vpp is relaunched when it exits, with no probe to fail and no backoff before the first attempt ([#743](https://github.com/veesix-networks/osvbng/issues/743)) ([03dbdfe](https://github.com/veesix-networks/osvbng/commit/03dbdfeb5a5a7727b9b2aa41e04c53bbe53e2a7e))
* **up:** a kernel device that outlived the dataplane holds only the addresses its interface is configured with ([#750](https://github.com/veesix-networks/osvbng/issues/750)) ([0fcf139](https://github.com/veesix-networks/osvbng/commit/0fcf139296e69a80e5c83a4bee222092b423b368))
* **up:** a kernel interface port has receive offload turned off, so coalesced frames are not dropped at the mtu ([#678](https://github.com/veesix-networks/osvbng/issues/678)) ([5b45430](https://github.com/veesix-networks/osvbng/commit/5b454300f3042250ef2485b6eb8bf09afdc090e9))
* **up:** a kernel interface port is promiscuous, so a real nic passes the group's mac and the subscribers' tags ([#557](https://github.com/veesix-networks/osvbng/issues/557)) ([0ba25f7](https://github.com/veesix-networks/osvbng/commit/0ba25f7720a2a7e8648acc5e0f7de867599a3ed0))
* **up:** a kernel listing interrupted by a change is read again ([#565](https://github.com/veesix-networks/osvbng/issues/565)) ([fb127e2](https://github.com/veesix-networks/osvbng/commit/fb127e24f66ce35337423b496d7c0bcff277dd13))
* **up:** a pair added during a linux-cp synchronization no longer leaves vpp's main thread spinning, and a failed dpdk port configure is reported ([#737](https://github.com/veesix-networks/osvbng/issues/737)) ([36b71c8](https://github.com/veesix-networks/osvbng/commit/36b71c8778c3a4b3db93506b9383dd69370d7ff3))
* **up:** a restarted user plane launches vpp once, not again beside one still bringing its ports up ([#692](https://github.com/veesix-networks/osvbng/issues/692)) ([a4da5b8](https://github.com/veesix-networks/osvbng/commit/a4da5b8249fce31ba0eb1b67d9b678f7b7e73c5e))
* **up:** a restarted vpp holds the l3vpn labels again, the kernel's routes read once it is reprogrammed ([#736](https://github.com/veesix-networks/osvbng/issues/736)) ([b3588d0](https://github.com/veesix-networks/osvbng/commit/b3588d05036605883f6be43de11aeb6447ac01b0))
* **up:** a user plane with two connectx ports starts, its buffer pool checked against the rings at the launch ([#690](https://github.com/veesix-networks/osvbng/issues/690)) ([477db8a](https://github.com/veesix-networks/osvbng/commit/477db8a1b91e9167afa00d3bc8d900d16dfb1369))
* **up:** a user plane's shared memory holds its punt region, and a launch that would not fit is refused ([#733](https://github.com/veesix-networks/osvbng/issues/733)) ([c4c6979](https://github.com/veesix-networks/osvbng/commit/c4c6979b47c9727ffdc0d55a81599735b045291a))
* **up:** a virtio port under a host mtu initialises ([#739](https://github.com/veesix-networks/osvbng/issues/739)) ([77d9a23](https://github.com/veesix-networks/osvbng/commit/77d9a23bd4b1116fe360c2bcfc2583190e18a965))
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
