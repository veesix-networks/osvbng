# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""The user plane's dataplane by itself on a card, and TRex at the other
end of its cable: what qualify.py's rates and order are measured with.

It is the VPP of the user plane's image, set up by its command line with
3,840 subscribers of each kind, so a figure is the dataplane's and the
card's and has no control plane in it. A frame is lost when the box did not
send on what the generator sent it, by the box's own count: the generator's
port does not count every kind back in.
"""

import json
import os
import re
import struct
import subprocess
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
NAME = "osvbng-qualify"
LOAD = os.path.join(REPO, "tests/lib/load")
TREX = "v3.08"
KINDS = {
    "ip": "plain IP, routed",
    "ipoe": "IPoE, one tag",
    "ipoe-qinq": "IPoE, QinQ 0x8100",
    "ipoe-qinq-88a8": "IPoE, QinQ 0x88a8",
    "pppoe": "PPPoE, one tag",
    "l2tp": "L2TP, one tunnel to the box as LNS",
    "ipoe6": "IPv6: IPoE, one tag",
    "pppoe6": "IPv6: PPPoE, one tag",
    "l2tp6": "IPv6: L2TP, one tunnel to the box as LNS",
    "mpls": "MPLS from the core, one label",
    "line": "L2 gateway line",
    "ipoe-down": "to subscribers: IPoE, one tag",
    "ipoe-qinq-down": "to subscribers: IPoE, QinQ 0x8100",
    "ipoe-qinq-88a8-down": "to subscribers: IPoE, QinQ 0x88a8",
    "pppoe-down": "to subscribers: PPPoE, one tag",
    "l2tp-down": "to subscribers: L2TP, one tunnel from the box as LNS",
    "ipoe6-down": "to subscribers, IPv6: IPoE, one tag",
    "pppoe6-down": "to subscribers, IPv6: PPPoE, one tag",
    "l2tp6-down": "to subscribers, IPv6: L2TP, one tunnel from the box as LNS",
}
# What a kind puts between the port's MTU and the subscriber's IP packet: the
# PPPoE and PPP headers (rfc2516 7), and IP, UDP, L2TP and PPP's (rfc2661 3.1).
ROOM = {"pppoe": 8, "l2tp": 38, "pppoe6": 8, "l2tp6": 38}
# The numbers of the 3,840 subscribers (send.py). The top octet takes all of
# its 240 values, since that is what an L2TP call's worker is chosen by (ADR
# 0131): with sixteen apart every call was one worker's, and eight workers
# read as slower than one.
WHO = [o << 8 | n for o in range(16, 256) for n in range(16)]


# CGNAT's many: 61,440 subscribers, each with a block of 256 ports.
MANY = range(0x1000, 0x10000)


def slots_in_use(ports, key=0x5EED5EED5EED5EED, size=256):
    """The places in a block that so many inside ports from 1025 take: the
    plugin's keyed choice (cgnat_keyed_slot, over VPP's clib_xxhash) and the
    next free one. The same in every block, whatever order they came in."""
    word, taken = (1 << 64) - 1, set()
    turn = lambda x, n: ((x << n) | (x >> (64 - n))) & word
    one, two, three, four, five = 11400714785074694791, 14029467366897019727, 1609587929392839161, 9650029242287828579, 2870177450012600261
    for port in range(1025, 1025 + ports):
        # the plugin's UDP is 0, and the port is as it is on the wire
        k = key ^ struct.unpack("<H", struct.pack(">H", port))[0]
        k = turn(k * two & word, 31) * one & word
        h = (turn((0x9E3779B97F4A7C13 + five + 8 & word) ^ k, 27) * one + four) & word
        h = (h ^ h >> 33) * two & word
        h = (h ^ h >> 29) * three & word
        slot = (h ^ h >> 32) % size
        while slot in taken:
            slot = (slot + 1) % size
        taken.add(slot)
    return sorted(taken)


def sh(command, check=True):
    p = subprocess.run(command, shell=True, capture_output=True, text=True, stdin=subprocess.DEVNULL)
    if check and p.returncode:
        raise SystemExit("%s: %s" % (command.split("\n")[0][:80], (p.stderr or p.stdout).strip()[-300:]))
    return p.stdout



class Box:
    """VPP on a card's ports: frames in by the first, out by the second, or
    out again by the first when only that one is wired."""

    TAGS_88A8 = "outer-vlan 101 inner-vlan 5 outer-tpid %s"
    # What a kind has on the wire towards its subscribers.
    WIRE = {"ipoe-down": "8100 0066 0800", "ipoe-qinq-down": "8100 00c9 8100 0005 0800", "ipoe-qinq-88a8-down": "%s 0065 8100 0005 0800",
            "pppoe-down": "8100 0064 8864", "l2tp-down": "0800",
            "ipoe6-down": "8100 0066 86dd", "pppoe6-down": "8100 0064 8864", "l2tp6-down": "0800"}

    def __init__(self, card, inside, outside, mlx5, cpus, image, s_tag="0x88a8", functions=0):
        """On the ports themselves, or on the first virtual function of each
        when each has some."""
        self.functions = functions
        self.card, self.inside, self.outside, self.mlx5, self.image = card, inside, outside, mlx5, image
        self.cpus, self.s_tag = cpus, s_tag
        self.run = tempfile.mkdtemp(prefix="osvbng-qualify-")
        # frames that arrived with a wrong checksum, over every start
        self.damaged, self.damaged_before = 0, 0
        # how long the card stopped receiving for its L2TP rules (l2tp_rules)
        self.pause_ms = None

    def port_damaged(self):
        """The frames both ports counted as damaged when the user plane has a
        function of each: the ports stay the kernel's, and a function is told
        nothing of a frame its port threw away."""
        counted = 0
        for port in (0, 1) if self.functions else ():
            net = os.listdir("/sys/bus/pci/devices/%s.%d/net" % (self.card, port))[0]
            counted += sum(map(int, re.findall(r"^\s+(?:port\.)?rx_crc_errors: (\d+)", sh("sudo ethtool -S " + net), re.M)))
        return counted

    def take(self):
        # A ConnectX's port is the kernel's as well, and VPP sets its MTU.
        self.mtus = {n: sh("cat /sys/class/net/%s/mtu" % n).strip() for p in (self.inside, self.outside) if p and self.mlx5
                     for n in os.listdir("/sys/bus/pci/devices/%s/net" % p)}
        if self.functions:
            made = sh("sudo %s/../vf.sh take %s %d" % (LOAD, self.card, self.functions)).split()[-2:]
            self.inside, self.outside = made[0], self.outside and made[1]
            self.damaged_before = self.port_damaged()
        else:
            sh("sudo LOAD_CARD=%s %s/node.sh take-card" % (self.card, LOAD))
        sh("sudo %s/node.sh isolate %s" % (LOAD, "%d-%d" % (self.cpus[0], self.cpus[-1])))
        if self.mlx5:
            sh("sudo LOAD_CARD=%s %s/node.sh flow-control-off" % (self.card, LOAD))
            # The card reads L2TP once the kernel has given it the port, by
            # such a device (ADR 0131).
            sh("ip link show osvbng-l2tp >/dev/null 2>&1 || { sudo ip link add osvbng-l2tp type vxlan id 1 dstport 1701 && sudo ip link set osvbng-l2tp up; }")

    def give(self):
        self.stop()
        if self.mlx5:
            sh("sudo ip link del osvbng-l2tp", check=False)
            for net, mtu in getattr(self, "mtus", {}).items():
                sh("sudo ip link set %s mtu %s" % (net, mtu), check=False)
        sh("sudo %s/node.sh restore" % LOAD, check=False)
        if self.functions:
            self.damaged += self.port_damaged() - self.damaged_before
            sh("sudo %s/../vf.sh give %s" % (LOAD, self.card))
        else:
            sh("sudo LOAD_CARD=%s %s/node.sh give-card" % (self.card, LOAD))

    def cli(self, *command):
        return sh("sudo docker exec %s vppctl -s /run/q/cli.sock '%s'" % (NAME, " ".join(command))).replace("\r", "")

    def tell(self, *command):
        """A command that says nothing when it is taken: VPP refuses one in
        words and with success, and what is measured after is another box."""
        said = self.cli(*command).strip()
        if said:
            raise SystemExit("the box refused '%s': %s" % (" ".join(command), said[:200]))

    def stop(self):
        shown = sh("sudo docker exec %s vppctl -s /run/q/cli.sock show hardware-interfaces" % NAME, check=False)
        self.damaged += sum(map(int, re.findall(r"^\s+rx_(?:phy_)?crc_errors\s+(\d+)", shown, re.M)))
        # By its main loop, so that an 82599 is out of its double VLAN mode.
        sh("sudo docker stop -t 15 %s; sudo docker rm %s" % (NAME, NAME), check=False)

    def way_out(self, kind):
        """The interface a kind leaves by: its subscribers' own, going down."""
        return "in0" if kind.endswith("-down") else self.out

    # A subscriber's limit both ways, far over what a trial sends each one: it
    # is the counting that is measured. And CGNAT for IPoE behind one tag,
    # deterministic, 512 ports each, 37 flows each of them used: a count with no
    # factor of the subscribers' numbers, so that going through both in turn
    # meets every pair.
    LIMITS = "up-policer 1000000 1000000 12500000 12500000 down-policer 1000000 1000000 12500000 12500000"
    NAT_PORTS, NAT_FLOWS = 512, 37
    # A shaper each on what goes down, four classes, as far over: every
    # packet is queued and sent by the worker that has the subscriber.
    SHAPED = "down-scheduler 1000000 12500000 12500000"

    def start(self, workers, next_hop, mtu=1500, service=None):
        """service is None, "limits", "shaped", "nat", or "many": CGNAT for
        61,440 subscribers and as many sessions as they make."""
        self.stop()
        self.service, self.outside_flows = service, None
        self.workers, self.warm = workers, False
        limits = {"limits": self.LIMITS, "shaped": self.SHAPED}.get(service, "")
        devices = "dev %s { name in0 }" % self.inside
        if self.outside:
            devices += " dev %s { name out0 }" % self.outside
        with open(self.run + "/startup.conf", "w") as f:
            f.write("""unix { nodaemon log /run/q/vpp.log cli-listen /run/q/cli.sock gid 0 }
cpu { main-core %d corelist-workers %d-%d }
memory { main-heap-size %s }
statseg { size 256M }
buffers { buffers-per-numa 300000 }
dpdk { %s %s dev default { num-rx-queues %d num-rx-desc %d } %s }
plugins { plugin default { disable } %s }
%s
""" % (self.cpus[0], self.cpus[1], self.cpus[workers], "8G" if service == "nat" else "4G" if service == "many" else "1G", "" if mtu > 2000 else "no-multi-seg", "" if self.mlx5 else "uio-driver vfio-pci", workers, 8192 if self.mlx5 else 2048, devices,
                " ".join("plugin %s_plugin.so { enable }" % p for p in
                         ("dpdk", "policer", "bng_qos", "bng_punt", "bng_srg", "bng_ipoe", "bng_pppoe", "bng_l2tp", "bng_l2gw", "mss_clamp") + (("cgnat",) if service in ("nat", "many") else ())),
       "cgnat { max-mappings 65536 command-ring 8192 }" if service == "nat" else "cgnat { command-ring 65536 }" if service == "many" else ""))
        sh("sudo docker run -d --name %s --privileged --network host -v /dev:/dev -v /sys:/sys -v %s:/run/q --entrypoint vpp %s -c /run/q/startup.conf" % (NAME, self.run, self.image))
        for _ in range(60):
            time.sleep(0.5)
            if os.path.exists(self.run + "/cli.sock") and "vpp" in sh("sudo docker exec %s vppctl -s /run/q/cli.sock show version" % NAME, check=False):
                break
        else:
            raise SystemExit("VPP did not start: " + sh("sudo docker logs %s 2>&1 | tail -3" % NAME, check=False))
        self.out = "out0" if self.outside else "in0"
        for port in ("in0",) + (("out0",) if self.outside else ()):
            # the port's own frame has two tags on top (docs/config/user-planes.md)
            self.tell("set interface mtu %d %s" % (mtu + 8, port))
            self.tell("set interface mtu packet %d %s" % (mtu, port))
        self.tell("set interface state in0 up")
        self.mac = re.search(r"Ethernet address (\S+)", self.cli("show hardware-interfaces in0"))[1]
        config = ["set interface ip address in0 198.51.100.1/24", "set ip neighbor in0 198.51.100.254 02:cc:00:00:00:01 static",
                  "ip route add 192.0.2.0/24 via 198.51.100.254",
                  # what an IPv6 packet too large is answered from (rfc8200 5)
                  "enable ip6 interface in0", "set interface ip address in0 2001:db8:fe::1/64"]
        if self.outside:
            config += ["set interface state out0 up", "set interface ip address out0 203.0.113.1/24", "set ip neighbor out0 203.0.113.254 %s static" % next_hop,
                       "ip route add 100.64.0.0/10 via 203.0.113.254 out0",
                       "set interface ip address out0 2001:db8:ff::1/64", "set ip neighbor out0 2001:db8:ff::fe %s static" % next_hop,
                       "ip route add 2001:db8:f::/48 via 2001:db8:ff::fe out0"]
        else:
            config += ["set ip neighbor in0 198.51.100.253 %s static" % next_hop, "ip route add 100.64.0.0/10 via 198.51.100.253 in0",
                       "set interface ip address in0 2001:db8:ff::1/64", "set ip neighbor in0 2001:db8:ff::fe %s static" % next_hop,
                       "ip route add 2001:db8:f::/48 via 2001:db8:ff::fe in0"]
        if self.s_tag != "0x88a8":
            self.tell("set interface s-tag-type in0 %s" % self.s_tag)
        # an X710's virtual function takes no circuit behind two tags
        said = self.cli("create sub-interfaces in0 999 dot1q 999 inner-dot1q 5 exact-match")
        two = "in0.999" in said
        if two:
            self.tell("delete sub-interface in0.999")
        for sub, tags in ((100, "dot1q 100"), (102, "dot1q 102")) + (((205, "dot1q 201 inner-dot1q 5"), (105, "dot1ad 101 inner-dot1q 5")) if two else ()):
            config += ["create sub-interfaces in0 %d %s exact-match" % (sub, tags), "set interface state in0.%d up" % sub,
                       "set interface unnumbered in0.%d use in0" % sub]
        # what a circuit of IPoE has: a frame of no session's is dropped
        tagged = (205, 105) if two else ()
        config += ["bng_ipoe interface in0.%d enable" % sub for sub in (102,) + tagged]
        config += ["enable ip6 interface in0.%d" % sub for sub in (100, 102) + tagged]
        config += ["mpls table add 0", "set interface mpls in0 enable", "mpls local-label add eos 80 via ip4-lookup-in-table 0",
                   "bng_l2gw line in0 outer 300 last 300 transparent handoff %s" % self.out,
                   "bng_l2tp tunnel local 198.51.100.1 peer 192.0.2.1 id 564 peer-id 200 peer-port 1701 no-checksum"]
        # A session is told its tags as a control plane tells it. An image
        # from before the option has no way to be told an outer type here.
        tpid = "outer-tpid" in self.cli("bng_ipoe session ?")
        self.unable = set() if tpid else {"ipoe-qinq-88a8-down"}
        if not two:
            self.unable |= {k for k in KINDS if "qinq" in k}
        for x in MANY if service == "many" else WHO:
            mac, low = "02:aa:00:00:%02x:%02x" % (x >> 8, x & 255), "%d.%d" % (x >> 8, x & 255)
            six = lambda net: "delegated-prefix 2001:db8:%d:%x::/64" % (net, x)
            for sub, net, tags in ((102, 2, "outer-vlan 102"), (205, 3, "outer-vlan 201 inner-vlan 5"), (105, 4, self.TAGS_88A8 % self.s_tag if tpid else ""))[:1 if service == "many" or not two else 3]:
                config.append("bng_ipoe session interface in0.%d %s client-ip 10.%d.%s %s client-mac %s local-mac %s %s" % (sub, tags, net, low, six(net), mac, self.mac, limits))
            if service == "many":
                continue
            config.append("bng_pppoe session id %d client-mac %s local-mac %s interface in0.100 outer-vlan 100 client-ip 10.5.%s %s mtu %d %s" % (x, mac, self.mac, low, six(5), mtu - 8, limits))
            config.append("bng_l2tp session tunnel 0 id %d peer-id %d client-ip 10.6.%s %s mtu %d %s" % (x, x, low, six(6), mtu - ROOM["l2tp"], limits))
        if service == "nat":
            each = 64512 // self.NAT_PORTS
            config.append("cgnat pool id 1 outside-table 0 inside-table 0 outside 198.18.0.0/24 block-size %d max-blocks 1 max-sessions-per-subscriber 1000 max-sessions 1000000 udp-timeout 7200" % self.NAT_PORTS)
            config.append("cgnat interface in0.102 enable")
            for n, x in enumerate(WHO):
                first = 1024 + n % each * self.NAT_PORTS
                config.append("cgnat mapping pool 1 table 0 inside 10.2.%d.%d port in0 block 198.18.0.%d %d-%d" % (x >> 8, x & 255, 1 + n // each, first, first + self.NAT_PORTS - 1))
        if service == "many":
            config += [self.pool(12000000), "cgnat interface in0.102 enable"]
            config += ["cgnat mapping pool 1 table 0 inside 10.2.%d.%d port in0 block 198.18.0.%d %d-%d" %
                       (x >> 8, x & 255, n // 252, 1024 + n % 252 * 256, 1279 + n % 252 * 256) for n, x in enumerate(MANY)]
        with open(self.run + "/config.cli", "w") as f:
            f.write("\n".join(config) + "\n")
        said = self.cli("exec /run/q/config.cli")
        bad = [line for line in said.splitlines() if re.search(r"unknown|error|failed|invalid|must|: -\d", line)]
        if bad:
            raise SystemExit("the box refused its configuration: " + " ".join(said[said.index(bad[0]):].split())[:300])
        for _ in range(60):
            if "carrier up" in self.cli("show hardware-interfaces in0") and "carrier up" in self.cli("show hardware-interfaces " + self.out):
                break
            time.sleep(0.5)
        else:
            raise SystemExit("the box's port has no link")
        # a ConnectX's and an X710's rules are made beside the traffic
        time.sleep(8 if workers > 1 else 2)

    def rules(self):
        """How many rules an 82599 was given so far, None for another card."""
        m = re.search(r"flow_director_added_filters\s+(\d+)", self.cli("show hardware-interfaces in0"))
        return int(m[1]) if m else None

    def l2tp_rules(self, gen):
        """An 82599 stops receiving for a moment as it is given its first
        rules for L2TP calls (osvbng-vpp's patch 0029): whatever is on its way
        to the port then is lost, once after a start. It is measured here by
        itself, by numbered frames, and done with before anything else of L2TP
        is measured: in a trial it read as the box's limit, and as a loss of
        whatever kind and size happened to be sent then."""
        if self.warm:
            return
        self.warm = True
        for _ in range(8):
            before = self.rules()
            # with nothing sent the counter is not there yet
            o = order(self, gen, "l2tp", 0.5, known=True)
            now = self.rules()
            if not now:
                return
            if o["came"] < o["sent"]:
                self.pause_ms = round((o["sent"] - o["came"]) / 500, 1)
            if now == before:
                return
            time.sleep(1)
        raise SystemExit("the card is still being given rules for L2TP calls after eight seconds of them")

    def is_subscribers(self, kind, gen):
        """Whether a kind's frames go by the node that has its sessions: a
        rate of anything less is another path's, and reads as a better one."""
        if kind in self.unable:
            raise SystemExit("%s: this image cannot be told such a session by hand" % KINDS[kind])
        if kind in ("l2tp", "l2tp6") and self.workers > 1:
            self.l2tp_rules(gen)
        if kind in self.WIRE:
            self.tell("pcap trace tx max 1000 intfc in0 max-bytes-per-pkt 128 file q.pcap")
            gen.send(kind=kind, mac=self.mac, frame=128, mpps=0.01, seconds=1, numbered=True, burst=240)
            self.cli("pcap trace off")
            want = self.WIRE[kind]
            want = bytes.fromhex(want % self.s_tag[2:] if "%" in want else want)
            seen = [f[12:12 + len(want)] for f, _ in recorded(self) if packet_of(f)]
            if not seen or any(s != want for s in seen):
                raise SystemExit("%s: %s on the wire and not %s, so nothing measured with them is a subscriber's" %
                                 (KINDS[kind], sorted({s.hex() for s in seen}) or "nothing", want.hex()))
        node = {"ipoe": "bng-ipoe-", "pppoe": "bng-pppoe-", "l2tp": "bng-l2tp-", "line": "bng-l2gw-input"}.get(kind.split("-")[0].rstrip("6"))
        if not node:
            return
        self.cli("clear trace")
        self.tell("trace add dpdk-input 5")
        gen.send(kind=kind, mac=self.mac, frame=128, mpps=0.01, seconds=1, numbered=True, burst=240)
        shown = self.cli("show trace max 5")
        self.cli("clear trace")
        # a line's node is on every frame's way, and says when it is a line's
        if not re.search(r"^\S+: %s" % re.escape(node), shown, re.M) or kind == "line" and not re.search(r"line \d+", shown):
            raise SystemExit("%s: its frames do not go by %s, so nothing measured with them is the subscribers'" % (KINDS[kind], node))

    @staticmethod
    def pool(sessions):
        return ("cgnat pool id 1 outside-table 0 inside-table 0 outside 198.18.0.0/24 block-size 256 max-blocks 1 "
                "max-sessions-per-subscriber 1000 max-sessions %d udp-timeout 7200 port-reuse 0" % sessions)

    def sessions(self):
        """CGNAT's sessions, the new ones refused for want of room, and the
        packets lost on the way to the worker that has the subscriber."""
        shown = self.cli("show cgnat pools")
        return [int(re.search(what + r" (\d+)", shown)[1]) for what in ("mappings \\d+ sessions", "drops:.* capacity", "congestion drops")]

    def flows(self, gen):
        """CGNAT's flows made by the subscribers, as a flow is: every one of
        them once, and where each is outside, for what comes back."""
        ask = dict(kind="ipoe", mac=self.mac, frame=128, ports=self.NAT_FLOWS, every=True)
        for _ in range(6):
            gen.send(mpps=1.0, seconds=3, **ask)
            shown = self.cli("show cgnat sessions")
            outside = re.findall(r" as 198\.18\.0\.(\d+):(\d+) ", shown)
            if len(outside) == len(WHO) * self.NAT_FLOWS:
                break
        else:
            raise SystemExit("CGNAT has %d flows of the %d sent" % (len(outside), len(WHO) * self.NAT_FLOWS))
        # one of each subscriber's is enough to send back to
        some = {}
        for host, port in outside:
            some.setdefault((int(host), int(port) // self.NAT_PORTS), int(host) << 16 | int(port))
        self.outside_flows = sorted(some.values())

    def limited(self):
        """How many packets the subscribers' limits or shapers have counted,
        and how many of them they dropped."""
        if self.service == "shaped":
            shown = self.cli("show bng_qos schedulers")
            count = lambda what: sum(map(int, re.findall(r" %s (\d+)/" % what, shown)))
            return count("dequeued"), count("overflow") + count("codel")
        shown = self.cli("show bng_qos policers")
        count = lambda what: sum(map(int, re.findall(r"%s: \w+, (\d+) packets" % what, shown)))
        return count("conform") + count("exceed"), count("violate")

    def sent_on(self, kind):
        m = re.search(r"tx packets\s+(\d+)", self.cli("show interface " + self.way_out(kind)))
        return int(m[1]) if m else 0


class Generator:
    """TRex on the other machine, on the far ends of the box's ports."""

    def __init__(self, peer, card, first, second, mlx5, s_tag="0x88a8"):
        self.peer, self.card, self.first, self.second, self.mlx5, self.s_tag = peer, card, first, second, mlx5, s_tag
        self.beside = {}  # what every trial asks for as well

    def ssh(self, command, check=True, given=None):
        p = subprocess.run(["ssh", "-o", "BatchMode=yes", self.peer, command], capture_output=True, text=True, input=given or "")
        if check and p.returncode:
            raise SystemExit("%s: %s" % (self.peer, (p.stderr or p.stdout).strip()[-300:]))
        return p.stdout

    def up(self, mtu=2000):
        """run.sh's generator, on one port when only one is wired, or for
        frames over its usual 2000 octets."""
        sh("LOAD_CARD=%s %s/run.sh generator-up" % (self.card, LOAD), check=bool(self.second))
        macs = self.ssh("sudo LOAD_CARD=%s bash /srv/trex/load/node.sh card-macs" % self.card).split()
        self.macs = {"0": macs[0], "1": macs[1]}
        if not self.second or self.first[-1] != "0" or mtu != 2000:
            ports = [self.first[5:], self.second[5:] if self.second else "dummy"]
            self.ssh("""set -e
sudo sed -i -e 's/interfaces: .*/interfaces: ["%s", "%s"]/' -e '0,/src_mac: .*/s//src_mac: "%s"/' -e 's/port_mtu: .*/port_mtu: %d/' /srv/trex/trex_cfg.yaml
sudo docker rm -f trex >/dev/null 2>&1 || true
sudo docker run -d --name trex --privileged --network host -v /srv/trex/%s:/opt/trex -v /srv/trex/trex_cfg.yaml:/etc/trex_cfg.yaml:ro -v /srv/trex/load:/opt/load:ro -v /dev/hugepages:/dev/hugepages -v /sys:/sys -v /lib/modules:/lib/modules:ro -v /dev/infiniband:/dev/infiniband osvbng-trex:%s ./t-rex-64 -i -c 10 --no-ofed-check --no-scapy-server >/dev/null
for i in $(seq 60); do sudo docker logs trex 2>&1 | grep -q 'Link Up - speed\\|Link Down\\|Killing\\|ERROR' && break; sleep 1; done
sudo docker logs trex 2>&1 | grep -q 'ERROR\\|Killing' && { sudo docker logs trex 2>&1 | grep -m2 'ERROR\\|Killing' >&2; exit 1; }; true""" %
                     (ports[0], ports[1], self.macs[self.first[-1]], mtu, TREX, TREX))
        self.ssh("sudo tee /srv/trex/load/send.py >/dev/null", given=open(os.path.join(HERE, "send.py")).read())
        if self.mlx5:
            self.ssh("sudo LOAD_CARD=%s bash /srv/trex/load/node.sh flow-control-off" % self.card)

    def far_mac(self):
        return self.macs[(self.second or self.first)[-1]]

    def send_all(self, **ask):
        ask["s_tag"] = self.s_tag
        ask.update(self.beside)
        out = self.ssh("sudo docker exec trex python3 -W ignore /opt/load/send.py '%s'" % json.dumps(ask))
        return [json.loads(line) for line in out.splitlines() if line.startswith("{")]

    def send(self, **ask):
        return self.send_all(**ask)[-1]

    def down(self):
        sh("LOAD_CARD=%s %s/run.sh generator-down" % (self.card, LOAD), check=False)


def discarded(box):
    """What a ConnectX port had no room to keep until a queue took it: the
    kernel's count alone, the dataplane has none."""
    if not box.mlx5 or box.functions:
        return 0
    net = os.listdir("/sys/bus/pci/devices/%s/net" % box.inside)[0]
    m = re.search(r"rx_discards_phy: (\d+)", sh("sudo ethtool -S " + net))
    return int(m[1]) if m else 0


def trial(box, gen, kind, frame, mpps, seconds, halves=False):
    """Frames sent and lost at a rate; of packets in two halves, 2000 octets
    each, when they are asked for."""
    before = box.sent_on(kind)
    if halves:
        sent = gen.send(kind=kind, mac=box.mac, fragments="in order", mpps=mpps, seconds=seconds)["sent"]
        # a tunnel's are put together at the box, and leave as one
        out = (box.sent_on(kind) - before) * (2 if kind == "l2tp" else 1)
        return sent, max(0, sent - out), 1046
    got = gen.send(kind=kind, mac=box.mac, frame=frame, mpps=mpps, seconds=seconds)
    return got["sent"], max(0, got["sent"] - (box.sent_on(kind) - before)), got["frame"]


def highest(box, gen, kind, frame, line, first, seconds=3, check=True, halves=False):
    """The highest rate at which none is lost, within 3 percent, and what
    stopped it: the box, or the port or the generator with no more to give.
    From a first guess up by halves again until one loses, or down until one
    does not, then between the two. Three frames either way are the machines'
    own LLDP."""
    if check:
        box.is_subscribers(kind, gen)
    good, bad, rate, tried, why = 0.0, None, min(first, line), [], "the box"
    while len(tried) < 12:
        full = discarded(box)
        sent, lost, size = trial(box, gen, kind, frame, rate, seconds, halves)
        real = sent / seconds / 1e6
        tried.append({"mpps": round(real, 2), "lost": lost})
        if lost <= 3:
            good = max(good, real)
            if rate >= line or real < 0.97 * rate:
                why = "the port" if real >= 0.97 * line else "the generator"
                break
        else:
            # the loss nearest the answer says what stopped it
            if bad is None or real < bad:
                why = "the card's buffer" if discarded(box) - full >= 0.9 * lost else "the box"
            bad = min(bad or real, real)
        if bad and good and bad - good <= 0.03 * good:
            break
        rate = min(line, good * 1.5) if not bad else (good + bad) / 2 if good else bad / 2
        if rate < 0.05:
            break
    return {"mpps": round(good, 2), "frame": size, "stopped_by": why, "tried": tried}


def order(box, gen, kind, mpps, burst=48000, known=False):
    """Numbered frames of some subscribers taken in turn, written down as the
    box sends them: how many came, and how many behind a later one of the
    same subscriber. The box's own record and not the generator's, whose
    card cannot number every kind."""
    if not known:
        box.is_subscribers(kind, gen)
    box.tell("pcap trace tx max %d intfc %s max-bytes-per-pkt 128 file q.pcap" % (2 * burst, box.way_out(kind)))
    sent = gen.send(kind=kind, mac=box.mac, frame=128, mpps=mpps, seconds=1, numbered=True, burst=burst)["sent"]
    box.cli("pcap trace off")
    seen, behind = numbers(recorded(box), kind == "line")
    return {"sent": min(sent, burst), "came": seen, "behind": behind}


def recorded(box):
    """The frames of the box's last record, as far as each was kept, and how
    long it was."""
    path = box.run + "/q.pcap"
    # no file is no frame at all
    sh("rm -f %s; sudo docker exec %s test -e /tmp/q.pcap || exit 0; sudo docker cp %s:/tmp/q.pcap %s && sudo chmod 644 %s && sudo docker exec %s rm /tmp/q.pcap" %
       (path, NAME, NAME, path, path, NAME))
    if not os.path.exists(path):
        return
    with open(path, "rb") as f:
        d = f.read()
    at = 24
    while at + 16 <= len(d):
        kept, size = struct.unpack("<II", d[at + 8:at + 16])
        yield d[at + 16:at + 16 + kept], size
        at += 16 + kept


def packet_of(f):
    """The subscriber's IP packet in a frame the box sent, wherever it is:
    behind tags, in PPPoE, in L2TP. None for a frame that has none."""
    at = 12
    while f[at:at + 2] in (b"\x81\0", b"\x88\xa8", b"\x91\0", b"\x92\0"):
        at += 4
    kind, at = f[at:at + 2], at + 2
    if kind == b"\x88\x64":
        at += 8
    elif kind not in (b"\x08\0", b"\x86\xdd"):
        return None
    if f[at:at + 1] == b"\x45" and f[at + 9:at + 10] == b"\x11" and f[at + 20:at + 24] == b"\x06\xa5\x06\xa5":
        # rfc2661 3.1: the L bit is a length more; then PPP's two or four octets
        at += 28
        at += 8 if f[at] & 0x40 else 6
        at += 4 if f[at:at + 2] == b"\xff\x03" else 2
    return f[at:] if f[at:at + 1] == b"\x45" or f[at:at + 1] and f[at] >> 4 == 6 else None


def said(p):
    """What a packet of the generator's says: whose it is, its length, and
    where its number is. None for another's, a neighbour's or an error."""
    # 198: a subscriber behind CGNAT, by the outside address
    if p[0] == 0x45 and p[12] in (10, 100, 192, 198):
        return p[14:16] + p[18:20], struct.unpack("!H", p[2:4])[0], 28
    if p[0] >> 4 == 6 and p[8:12] == b"\x20\x01\x0d\xb8" and p[6] == 17:
        return p[14:16] + p[30:32], 40 + struct.unpack("!H", p[4:6])[0], 48
    return None


def numbers(frames, is_line):
    last, seen, behind = {}, 0, 0
    for f, _ in frames:
        if is_line:
            if f[12:14] != b"\x81\0" or f[6:10] != b"\x02\xaa\0\0":
                continue
            who, n = f[10:12], f[28:32]
        else:
            p = packet_of(f)
            says = p and said(p)
            if not says:
                continue
            who, n = says[0], p[says[2]:says[2] + 4]
        n = struct.unpack("!I", n)[0]
        seen += 1
        behind += who in last and n <= last[who]
        last[who] = max(n, last.get(who, 0))
    return seen, behind


def whole(box, gen, kind, packets, count=256):
    """IP packets of some sizes, and of each how many left the box with every
    octet as it was: the header's length, and padding that says where each
    octet is."""
    box.is_subscribers(kind, gen)
    box.tell("pcap trace tx max %d intfc %s max-bytes-per-pkt 9000 file q.pcap" % (2 * count * len(packets), box.way_out(kind)))
    sent = gen.send_all(kind=kind, mac=box.mac, packets=packets, mpps=0.02, numbered=True, burst=count)
    box.cli("pcap trace off")
    # what its port counts above that is its own LLDP
    got = {s["packet"]: {"sent": min(s["sent"], count), "whole": 0} for s in sent}
    changed = pieces = 0
    for f, long in recorded(box):
        if kind == "line":
            if f[6:10] != b"\x02\xaa\0\0":
                continue
            p, size, at = f[18:], long - 18, 28
        else:
            p = packet_of(f)
            says = p and said(p)
            if not says:
                continue
            if p[0] == 0x45 and struct.unpack("!H", p[6:8])[0] & 0x3FFF:
                pieces += 1
                continue
            size, at = says[1:]
        # past the numbers, and 9000 octets of a frame are what is recorded
        body = p[at + 4:size]
        if size in got and len(p) >= min(size, 8900) and body == bytes((n * 7 + (n >> 8)) & 255 for n in range(4, 4 + len(body))):
            got[size]["whole"] += 1
        else:
            changed += 1
    return got, changed, pieces


def in_two(box, gen, kind, how, count=1024):
    """Packets that come in two fragments: how many of the first and of the
    second halves left the box, how many packets it had put together left it
    whole, what it left changed, and of how many the halves left from two
    addresses, which nobody could put together (rfc791 3.2)."""
    box.tell("pcap trace tx max %d intfc %s max-bytes-per-pkt 9000 file q.pcap" % (4 * count, box.way_out(kind)))
    gen.send_all(kind=kind, mac=box.mac, fragments=how, mpps=0.05, numbered=True, burst=count)
    # what it could not put together it holds a while and drops
    box.cli("pcap trace off")
    got = {"packets": count, "first": 0, "second": 0, "whole": 0, "changed": 0, "apart": 0}
    source = {}
    for f, _ in recorded(box):
        p = packet_of(f)
        if p and p[0] >> 4 == 6 and p[8:12] == b"\x20\x01\x0d\xb8" and p[6] == 44:
            # rfc8200 4.5, the offset and the bit after it as IPv4 has them
            size = 40 + struct.unpack("!H", p[4:6])[0]
            at = struct.unpack("!H", p[42:44])[0]
            at, start, who = at >> 3 | (at & 1) << 13, 48, (p[8:24], p[44:48])
        elif p and p[0] == 0x45 and p[12] in (10, 100, 192, 198):
            size, at, start = struct.unpack("!H", p[2:4])[0], struct.unpack("!H", p[6:8])[0], 20
            who = (p[12:16], p[4:6])
        else:
            continue
        if at & 0x3FFF:
            got["apart"] += source.setdefault(who[1], who[0]) != who[0]
        body = p[start + (8 if at & 0x1FFF == 0 else 0):size]
        first = 0 if at & 0x1FFF == 0 else (at & 0x1FFF) * 8 - 8
        if body != bytes((n * 7 + (n >> 8)) & 255 for n in range(first, first + len(body))):
            got["changed"] += 1
        elif at & 0x3FFF == 0:
            got["whole"] += size == 2000
        else:
            got["second" if at & 0x1FFF else "first"] += 1
    return got
