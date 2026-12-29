# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
An mlx5 port on real hardware (ADR 0052 amendment of 2026-11-30,
research/mlx5-dataplane-port.md MLX-1 to MLX-10; issues #519 and
#509), on the ConnectX-5 of an osvbng-dut node (ADR 0107, context
design/test-hosts.md), run by hw.yml on a nic-cx5 runner. Port 0
(0000:12:00.0) is up1's access0 through DPDK's mlx5_pci with the
device left on mlx5_core; its cable, the trunk, goes to the peer
node, which patches it to the 10G link back to this node's 10G port 1,
a port of the access bridge beside blaster and up2, whose access0 is
af_packet (tests/lib/peer.sh). Both are members of srg-1 (the research
note's option 6).

up1 runs as the operator installs it, in the one shape the chart has
for such a port (deploy/helm/README.md, "Mellanox ConnectX ports"): a
pod of the osvbng-up chart on the k3s node, its access0 carrying a
resource and a device. The SR-IOV device plugin, with an isRdma
selector on mlx5_core, hands the pod the port's address and its verbs
device; the chart's host-device attachment moves the port's netdev in
under the role name; the pod is unprivileged with the chart's five
capabilities. up2 is a containerlab UP.

The circuits are tests/23's: a QinQ (100.7), a dot1ad (300.400 on
0x88a8), a single tag (200) and an inner-any (101.any), dual-stack
subscribers on the first three, and on two more circuits that match any
inner tag, a C-VLAN a home (103 for IPoE, 104 for PPPoE; ADR 0129). The
circuit on 101 holds no
subscriber, so its sub-interface counts the suite's own probe frames
and nothing else: the virtual MAC's filter entry is proven on it, sent
on the wire past the bridge, with promiscuous mode off. The group moves
to the af_packet member and back with the sessions and the traffic,
and a carrier loss on the trunk is the port's link down.

The k3s node is a container with a network namespace of its own, so
the suite puts port 0's netdev into it after the deploy; from there
everything is the chart's and the node prerequisites'. Of MLX-6 the
suite proves that the pod attaches with the six capabilities and no
privilege, not that NET_RAW is the one that matters: the chart adds
capabilities and drops none, and containerd's default set already
holds NET_RAW (the research note's measurement 5 is what shows the
probe failing without it). The CP configuration is tests/23's, the
core tests/03's.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../gnmi.robot
Resource            ../k3s.robot
Resource            ../hw.robot

Suite Setup         Deploy Hardware Lab
Suite Teardown      Destroy Hardware Lab

*** Variables ***
${lab-name}         vbng-hw-mlx5
${lab-file}         ${CURDIR}/44-hw-mlx5.clab.yml
${cp}               clab-${lab-name}-cp
${k3s}              clab-${lab-name}-k3s
${k3s-addr}         172.31.100.240
${up-ns}            osvbng-up
# up1 is a pod: the shared keywords run "docker exec <container> ...",
# and this reaches the pod's agent container through the node, so
# Execute VPP Command and Docker Exec take up1 as they take up2. Its
# logs are the pod's (k3s.robot), not docker's.
${up1}              ${k3s} kubectl exec -n ${up-ns} daemonset/osvbng-up -c osvbng-up --
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${hw}               ${CURDIR}/../lib/hw-mlx5.sh
${cp-config}        ${CURDIR}/../23-hw-x520/config/cp
${port-pci}         0000:12:00.0
${port-netdev}      ens1f0np0
# up1's chart sets no GOCOVERDIR, so only the CP and up2 are harvested.
${cover-nodes}      cp up2
# The capabilities the chart gives a pod with an mlx5 port, and their
# bits in CapEff: NET_ADMIN 12, SYS_ADMIN 21, IPC_LOCK 14, SYS_NICE 23,
# NET_RAW 13, SYS_RAWIO 17 (the card's rule tables, ADR 0130 point 5).
${capabilities}     ["NET_ADMIN","SYS_ADMIN","IPC_LOCK","SYS_NICE","NET_RAW","SYS_RAWIO"]
@{capability-bits}  12    21    14    23    13    17
${port-link-down}   "msg":"port link","port":"access0","up":false
${port-link-up}     "msg":"port link","port":"access0","up":true
${session-count}    7
# Of them, by protocol: VPP holds IPoE and PPPoE sessions apart.
${ipoe-count}       5
${ppp-count}        2
${flows}            6
@{families}         ipv4    ipv6    ipv6pd
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${probe-src}        02:00:00:00:44:01
# A unicast address nothing holds: what the port's filter must drop.
${stranger-mac}     02:00:00:00:44:99
# The circuits' sub-interfaces, outer << 12 | inner (handover.go
# subifSpec; an inner-any circuit takes the outer alone), on up1's
# access0 and on up2's af_packet port.
@{subs}             409607    819200    1229200    413696    421888    425984
${sub-inner-any}    access0.413696
# The probe's tags: a frame on 101.5 lands on the inner-any circuit.
${probe-tags}       8100:101,8100:5
# The switchover budget, tests/03's: the 4.5.47.2 sequence plus one BGP
# update per member, the core's best path moving on the second.
${move-budget}      2.0

*** Test Cases ***
# --- The pod shape: the node, the device plugin, the attachment ---

The Device Plugin Advertises The Port On mlx5_core And Hands The Pod One Device
    [Documentation]    MLX-1, MLX-2, MLX-4, MLX-5 (ADR 0052 amendment of
    ...    2026-11-30 points 2 and 3): nothing bound the device, it is
    ...    on mlx5_core with no driver override and the node has
    ...    mlx5_ib and ib_uverbs loaded. The SR-IOV device plugin as
    ...    shipped, with the README's isRdma selector, advertises it as
    ...    one veesix.net/access0; the pod requests one and finds the
    ...    port's address in PCIDEVICE_VEESIX_NET_ACCESS0.
    ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${port-pci}/driver)
    Should Be Equal    ${driver}    mlx5_core
    ${override} =    Host Should Succeed    cat /sys/bus/pci/devices/${port-pci}/driver_override
    Should Be Equal    ${override}    (null)
    Host Should Succeed    test -d /sys/module/mlx5_ib && test -d /sys/module/ib_uverbs
    ${alloc} =    Kubectl Should Succeed    get    node    k3s    -o    jsonpath={.status.allocatable.veesix\\.net/access0}
    Should Be Equal    ${alloc}    1
    ${pod} =    UP Pod
    ${limits} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.containers[0].resources.limits}
    Should Contain    ${limits}    "veesix.net/access0":"1"
    ${addr} =    Docker Exec Should Succeed    ${up1}    printenv PCIDEVICE_VEESIX_NET_ACCESS0
    Should Be Equal    ${addr}    ${port-pci}

The Pod Is Unprivileged With The Chart's Six Capabilities And Its Port's Verbs Device Alone
    [Documentation]    MLX-4, MLX-6 (ADR 0052 amendment of 2026-11-30
    ...    points 3 and 4, ADR 0050 point 10): the pod's security
    ...    context adds exactly NET_ADMIN, SYS_ADMIN, IPC_LOCK, SYS_NICE,
    ...    NET_RAW and SYS_RAWIO and sets no privilege; the container
    ...    holds those six and not SYS_MODULE or SYS_PTRACE, which a
    ...    privileged one would. Of /dev/infiniband it sees uverbs0,
    ...    which is 0000:12:00.0's on the host, and not uverbs1, port
    ...    1's, or a virtual function's, and of the rest only the port's
    ...    own umad device and rdma_cm; nothing but the device plugin
    ...    put them there.
    ${pod} =    UP Pod
    ${ctx} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.containers[0].securityContext}
    Should Not Contain    ${ctx}    privileged
    Should Not Contain    ${ctx}    allowPrivilegeEscalation
    ${added} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.containers[0].securityContext.capabilities.add}
    Should Be Equal    ${added}    ${capabilities}
    ${caps} =    Docker Exec Should Succeed    ${up1}    grep CapEff /proc/1/status
    ${eff} =    Evaluate    int($caps.split()[-1], 16)
    FOR    ${bit}    IN    @{capability-bits}
        Should Be True    ${eff} >> ${bit} & 1    the pod lacks capability bit ${bit}: ${caps}
    END
    FOR    ${bit}    IN    16    19
        Should Be True    not (${eff} >> ${bit} & 1)    the pod holds capability bit ${bit}, a privileged container's: ${caps}
    END
    ${ibdev} =    Host Should Succeed    cat /sys/class/infiniband_verbs/uverbs0/ibdev
    ${device} =    Host Should Succeed    basename $(readlink /sys/class/infiniband/${ibdev}/device)
    Should Be Equal    ${device}    ${port-pci}
    Host Should Succeed    test -c /dev/infiniband/uverbs1
    ${devices} =    Docker Exec Should Succeed    ${up1}    ls /dev/infiniband
    @{devices} =    Split String    ${devices}
    # Beside the verbs device the plugin hands over the port's own umad
    # device and the shared rdma_cm when the node has ib_umad and
    # rdma_ucm loaded, as Debian 13 does.
    ${verbs} =    Evaluate    [d for d in $devices if d.startswith('uverbs')]
    Should Be Equal    ${verbs}    ${{['uverbs0']}}    the pod holds verbs devices ${devices}
    FOR    ${dev}    IN    @{devices}
        IF    $dev.startswith('umad')
            ${of} =    Host Should Succeed    cat /sys/class/infiniband_mad/${dev}/ibdev
            Should Be Equal    ${of}    ${ibdev}    the pod holds ${dev}, ${of}'s
        ELSE IF    not $dev.startswith('uverbs')
            Should Be Equal    ${dev}    rdma_cm    the pod holds /dev/infiniband/${dev}
        END
    END
    ${volumes} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.volumes}
    Should Not Contain    ${volumes}    /dev/infiniband

The Host-Device Attachment Moves The Port's Netdev Into The Pod Under Its Role Name
    [Documentation]    MLX-3 (ADR 0052 amendment of 2026-11-30 point 3):
    ...    the chart rendered a host-device attachment for the port's
    ...    device, and the netdev of 0000:12:00.0 is in the pod as
    ...    access0, gone from the node's namespace and the host's.
    ${nad} =    Kubectl Should Succeed    get    net-attach-def    -n    ${up-ns}    osvbng-up-access0    -o    jsonpath={.spec.config}
    Should Contain    ${nad}    "type":"host-device"
    Should Contain    ${nad}    "device":"${port-netdev}"
    ${device} =    Docker Exec Should Succeed    ${up1}    basename $(readlink /sys/class/net/access0/device)
    Should Be Equal    ${device.strip()}    ${port-pci}
    ${rc}    ${out} =    Netns Exec    ${k3s}    ip -o link show ${port-netdev}
    Should Not Be Equal As Integers    ${rc}    0    ${port-netdev} is still in the node's namespace: ${out}
    Host Should Succeed    test ! -e /sys/class/net/${port-netdev}

Both UPs Attach To Their Dataplane
    ${pod} =    UP Pod
    Wait Until Keyword Succeeds    120s    2s    Pod Log Should Contain    ${up-ns}    ${pod}    vpp punt attached
    Wait For UP Attached    ${up2}    120s

VPP Takes The Port Without A Bind Pass, Named By Role
    [Documentation]    MLX-1, MLX-3, MLX-5, MLX-7 (ADR 0052 amendment of
    ...    2026-11-30 point 1): the driver renders the port as any PCI
    ...    port from the address in PCIDEVICE_VEESIX_NET_ACCESS0, with
    ...    uio-driver vfio-pci; VPP's bind pass leaves the Mellanox
    ...    device alone (still on mlx5_core, its netdev still in the
    ...    pod), the PMD probed it with its netdev renamed to the role,
    ...    and the ConnectX-5 is VPP's access0.
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    uio-driver vfio-pci
    Should Contain    ${conf}    dev ${port-pci} { name access0
    Should Not Contain    ${conf}    no-pci
    Should Not Contain    ${conf}    iova-mode
    VPP Hardware Should Show    ${up1}    access0    Mellanox ConnectX-4/5/6 Family
    ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${port-pci}/driver)
    Should Be Equal    ${driver}    mlx5_core
    Docker Exec Should Succeed    ${up1}    ip -o link show access0

The Buffer Pool Is On Locked Hugepages
    [Documentation]    DPP-14, MLX-6: with the mlx5 port up1's buffer
    ...    pool is pinned to 2 MiB pages, which the verbs memory
    ...    registration needs IPC_LOCK for; VPP's fallback to normal
    ...    pages never ran.
    ${physmem} =    Execute VPP Command    ${up1}    show physmem
    Should Match Regexp    ${physmem}    arena 'buffers-numa-\\d' pages \\d+ subpage-size 2M
    ${pod} =    UP Pod
    Pod Log Should Not Contain    ${up-ns}    ${pod}    falling back to non-hugepage

# --- Bootstrap: two members, one on mlx5 and one on af_packet ---

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${cp-config}/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    10.254.0.1

The Port's Link Is Up At 100G With Promiscuous Mode Off
    [Documentation]    MLX-7, MLX-8: once its DataplanePort applied the
    ...    port is up from the trunk's carrier at 100G, and unicast
    ...    promiscuous mode is off: what it receives is what its MAC
    ...    filter passes.
    ${shown} =    Wait Until Keyword Succeeds    30s    1s    VPP Hardware Should Show    ${up1}    access0    carrier up
    Should Match Regexp    ${shown}    Link speed: 100\\.0+ Gbps
    Promiscuous Mode Should Be Off

# --- The circuits ---

Every Circuit Shape Is Programmed On Both Members
    [Documentation]    MLX-9: the QinQ, dot1ad, single tag and
    ...    inner-any circuits are all sub-interfaces of the mlx5 port,
    ...    as they are of up2's af_packet port, and no sub-interface
    ...    was refused: the PF has no VF's VLAN filter to program. (A
    ...    circuit refused while its loopback is not yet applied is the
    ...    agent's ordinary retry, ADR 0052 second amendment.)
    FOR    ${up}    ${port}    IN    ${up1}    access0    ${up2}    host-eth1
        ${ifs} =    Execute VPP Command    ${up}    show interface
        FOR    ${sub}    IN    @{subs}
            Should Contain    ${ifs}    ${port}.${sub}    ${port}.${sub} missing on ${up}
        END
        ${log} =    Execute VPP Command    ${up}    show logging
        Should Not Contain    ${log}    unsupported VLAN setup
    END
    ${refused} =    Count Log Lines    ${cp}    "msg":"entity status"    create_subif
    Should Be Equal As Integers    ${refused}    0    a circuit's sub-interface was refused

Subscribers Come Online Through The mlx5 Port On QinQ, Dot1ad, A Single Tag And Any C-VLAN
    [Documentation]    MLX-9: one dual-stack session per encapsulation
    ...    and per home of the two any C-VLAN circuits
    ...    through up1's port, IPv4, IA_NA and IA_PD, six flows each
    ...    verified both ways: DHCP, ND and the traffic are received
    ...    and sent with their tag stacks, no VLAN offload configured.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${ipoe-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${ipoe-count}
    Wait For PPPoE Sessions In VPP    ${up1}    ${ppp-count}
    Wait For PPPoE Sessions In VPP    ${up2}    ${ppp-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}

The Port Transmits From The Virtual MAC With Each Circuit's Tags
    [Documentation]    MLX-9: on the wire, as the far port receives it,
    ...    up1 sends the downstream of each circuit from the group's
    ...    virtual MAC with the circuit's tags as built: 0x8100 100
    ...    over 0x8100 7, 0x8100 200, and 0x88a8 300 over 0x8100 400.
    ${frames} =    Capture From The Trunk    ether src ${virtual-mac}    200
    Should Match Regexp    ${frames}    ethertype 802\\.1Q \\(0x8100\\).*vlan 100,.*ethertype 802\\.1Q \\(0x8100\\), vlan 7,
    Should Match Regexp    ${frames}    ethertype 802\\.1Q \\(0x8100\\).*vlan 200,
    Should Match Regexp    ${frames}    ethertype 802\\.1Q-QinQ \\(0x88a8\\).*vlan 300,.*vlan 400,

A Circuit With Any C-VLAN Holds A Home On Each, And The Port Carries Their Tags
    [Documentation]    osvbng #867, ADR 0129 on this card: two circuits,
    ...    S-VLAN 103 for IPoE and 104 for PPPoE, each with any C-VLAN
    ...    and two homes on C-VLANs 11 and 12. Every home is a session
    ...    named by the C-VLAN it was learned on, and the card sends
    ...    each home's downstream with both of its tags. Their flows
    ...    are among those verified above and followed through every
    ...    move below.
    ${entries} =    Subscribers Over gNMI    ${cp}
    FOR    ${circuit}    IN    ac-homes    ac-ppp-homes
        ${lines} =    Evaluate    sorted(int(e['id'].split('@')[1].split('-')[0]) for e in $entries if e['id'].startswith('sess-${circuit}@'))
        ${want} =    Evaluate    [11, 12]
        Should Be Equal    ${lines}    ${want}    the C-VLANs learned on ${circuit}
    END
    ${frames} =    Capture From The Trunk    ether src ${virtual-mac}    400
    FOR    ${outer}    IN    103    104
        FOR    ${inner}    IN    11    12
            Should Match Regexp    ${frames}    ethertype 802\\.1Q \\(0x8100\\).*vlan ${outer},.*ethertype 802\\.1Q \\(0x8100\\), vlan ${inner},
        END
    END

An Inner-Any Circuit Receives Every Inner Tag Under Its Outer VID
    [Documentation]    MLX-9: frames to the virtual MAC on 101.5 and
    ...    101.9 reach up1's inner-any sub-interface.
    ${rx0} =    Interface RX    ${up1}    ${sub-inner-any}
    Send Frames    ${virtual-mac}    8100:101,8100:5    100
    Send Frames    ${virtual-mac}    8100:101,8100:9    100
    Wait Until Keyword Succeeds    5s    0.5s    Interface RX Should Reach    ${up1}    ${sub-inner-any}    ${rx0 + 200}

# --- The virtual MAC as the port's filter entry, and the switchover ---

The Active Member's Port Receives The Virtual MAC And Drops A Stranger's
    [Documentation]    MLX-8 (ADR 0034, ADR 0052 point 10): with the
    ...    group active on up1 the virtual MAC is a unicast filter
    ...    entry of the port. 500 frames to it, sent on the wire past
    ...    the bridge, all reach VPP; 500 to a unicast address nothing
    ...    holds are dropped by the port, none reaching VPP, so the
    ...    port is filtering and not promiscuous.
    Promiscuous Mode Should Be Off
    ${received} =    Probe Frames Received    ${virtual-mac}
    Should Be Equal As Integers    ${received}    500    the active member's port received ${received} of 500 frames to the virtual MAC
    ${received} =    Probe Frames Received    ${stranger-mac}
    Should Be Equal As Integers    ${received}    0    the port passed ${received} frames to an address it does not hold

The Receive Ring Holds A Burst That Arrives While VPP Is Away
    [Documentation]    MLX-15 (ADR 0052 point 7 as amended): 500 frames
    ...    sent while up1's VPP is stopped are all counted once it
    ...    runs again, so the ring held them. With VPP's default of
    ...    1024 descriptors the mlx5 PMD's eight a packet left a ring
    ...    of 128, the port dropped the rest in no counter, and the
    ...    probes of this suite passed only while VPP polled faster
    ...    than the sender sent.
    ${rx0} =    Interface RX    ${up1}    ${sub-inner-any}
    Host Should Succeed    ${hw} send-held ${virtual-mac} ${probe-src} ${probe-tags} 500
    Sleep    2s    the frames sent are counted at the interface
    ${rx1} =    Interface RX    ${up1}    ${sub-inner-any}
    ${received} =    Evaluate    ${rx1} - ${rx0}
    Should Be Equal As Integers    ${received}    500    the ring passed ${received} of 500 frames sent while VPP was stopped

Switchover To up2 Moves The Sessions Off The mlx5 Port
    [Documentation]    SRG-16, ADR 0037, ADR 0021: the CP makes up2
    ...    active; the announce moves the bridge's path for the virtual
    ...    MAC to the af_packet member, the core's best path moves, and
    ...    no subscriber lost more than a second of traffic in either
    ...    direction. Every flow of every session is then seen moving
    ...    through up2: a gap is counted only when a flow's next packet
    ...    arrives, so the loss alone cannot see a flow that stopped.
    Sleep    5s    traffic before the move, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Activate Member And Time The Move    ${up2}    ${cp-config}/active-up2.json    2
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}
    Every Session Flow Moves    ${subscribers}    ${session-count}

The Backup Member's Port No Longer Receives The Virtual MAC
    [Documentation]    MLX-8: bng_srg removed the filter entry when up1
    ...    turned backup. 500 frames to the virtual MAC on the wire
    ...    reach the port and none reaches VPP, where the software DMAC
    ...    check is skipped and they would otherwise be forwarded; 500
    ...    to the port's own address still all arrive, so the wire and
    ...    the counter are not what dropped them.
    Promiscuous Mode Should Be Off
    ${received} =    Probe Frames Received    ${virtual-mac}
    Should Be Equal As Integers    ${received}    0    the backup member's port received ${received} frames to the virtual MAC
    ${own} =    Port MAC In VPP
    ${received} =    Probe Frames Received    ${own}
    Should Be Equal As Integers    ${received}    500    the port received ${received} of 500 frames to its own address

Switchover Back To up1 Moves The Sessions Onto The mlx5 Port
    [Documentation]    SRG-16, MLX-8: the group returns to the mlx5
    ...    member within the same budgets, the upstream arriving on the
    ...    virtual MAC's filter entry within a second of the
    ...    activation, and every flow of every session moves through
    ...    the port again.
    Sleep    5s    traffic before the move, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Activate Member And Time The Move    ${up1}    ${cp-config}/active-up1.json    1
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}
    Every Session Flow Moves    ${subscribers}    ${session-count}

The Filter Entry Returns With The Group
    [Documentation]    MLX-8: active again, the port receives all 500
    ...    frames to the virtual MAC and still none to a stranger's.
    ${received} =    Probe Frames Received    ${virtual-mac}
    Should Be Equal As Integers    ${received}    500    the active member's port received ${received} of 500 frames to the virtual MAC
    ${received} =    Probe Frames Received    ${stranger-mac}
    Should Be Equal As Integers    ${received}    0    the port passed ${received} frames to an address it does not hold

# --- The link event ---

A Carrier Loss Is The Port's Link Down Within The Poll
    [Documentation]    MLX-10 (TR-459 R-117): the trunk loses its
    ...    carrier and up1 logs and reports access0 down within VPP's
    ...    100 ms poll; it comes back the same way and the subscribers'
    ...    traffic resumes through the port. The lever is the speed of
    ...    port 0's far end on the peer node (tests/lib/hw-mlx5.sh
    ...    carrier): its admin state does not move this card's carrier.
    ...    The clock starts at the port's own carrier loss, which the
    ...    pod's kernel sees on the port's netdev (an mlx5 port keeps
    ...    it under DPDK), not at the lever. The port loses its carrier
    ...    25 to 60 ms after the far end leaves 100G and the far end
    ...    drops its own a second later (measured 2026-12-12, 55
    ...    pulls, on a card looped to itself). One run in about sixty
    ...    the agent's line came 1.09 s after the lever, the far end's
    ...    second; timed from the lever that cannot be told from a user
    ...    plane that was slow. The lever also crosses ssh to the peer.
    [Teardown]    Run Keywords    Host Should Succeed    ${hw} carrier up
    ...    AND    Docker Exec    ${up1}    pkill -x ip
    ${pod} =    UP Pod
    ${downs} =    Pod Log Count    ${up-ns}    ${pod}    ${port-link-down}
    Docker Exec Should Succeed    ${up1}    nohup ip -ts monitor link dev access0 > /tmp/carrier.mon 2>&1 &
    Sleep    0.5s    the monitor is listening
    Host Should Succeed    ${hw} carrier down
    Wait Until Keyword Succeeds    10s    0.05s    Pod Log Count Exceeds    ${up-ns}    ${pod}    ${port-link-down}    ${downs}
    ${line} =    Pod Last Log Line    ${up-ns}    ${pod}    ${port-link-down}
    ${t1} =    Log Line Time    ${line}
    ${seen} =    Docker Exec Should Succeed    ${up1}    cat /tmp/carrier.mon
    ${lost} =    Get Regexp Matches    ${seen}    \\[([^\\]]+)\\][^\\n]*NO-CARRIER    1
    Should Not Be Empty    ${lost}    the pod's kernel saw no carrier loss on access0: ${seen}
    # The pod's clock is UTC, as the agent's log is.
    ${t0} =    Evaluate    datetime.datetime.fromisoformat($lost[0] + '+00:00').timestamp()    modules=datetime
    ${lag} =    Evaluate    ${t1} - ${t0}
    Log    up1's access0 down acted on ${lag} s after the port lost its carrier    console=yes
    Should Be True    ${lag} < 0.5    the carrier loss took ${lag} s to act on
    VPP Hardware Should Show    ${up1}    access0    carrier down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    ${ups} =    Pod Log Count    ${up-ns}    ${pod}    ${port-link-up}
    Host Should Succeed    ${hw} carrier up
    Wait Until Keyword Succeeds    15s    0.05s    Pod Log Count Exceeds    ${up-ns}    ${pod}    ${port-link-up}    ${ups}
    Wait For Port Link    ${cp}    up-lab-1    access0    up
    # The CP's promote-on-port-down moved the group to up2 while the
    # port was down (and committed its new active); the last cases
    # have it on up1.
    Configure CP Should Succeed    ${cp}    ${cp-config}/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s    Downstream Keeps Arriving
    Wait Until Keyword Succeeds    30s    1s    Upstream Keeps Arriving

No Session Flapped Across The Moves And The Link Event
    [Documentation]    ADR 0021: one bngblaster run spans the suite;
    ...    the sessions never renegotiated, and the port still
    ...    holds the virtual MAC's entry after its link came back.
    Verify No Session Flaps    ${subscribers}
    ${received} =    Probe Frames Received    ${virtual-mac}
    Should Be Equal As Integers    ${received}    500    the port received ${received} of 500 frames to the virtual MAC after the link event
    Stop BNG Blaster    ${subscribers}

# --- The pod gone: the netdev back on the node ---

The Netdev Is Back On The Node When The Pod Is Gone And The Next Pod Takes The Port
    [Documentation]    MLX-1, MLX-3 (cni-host-device.md): the release
    ...    uninstalled, the attachment's delete returns the port's
    ...    netdev to the node's namespace under its own name, the
    ...    device still on mlx5_core; a release installed again moves
    ...    it back in and VPP takes the port as before, so the lab is
    ...    left as the cases above found it.
    Save UP Pod Logs    first
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"    "logical_up":"up-lab-1"
    Helm Should Succeed    uninstall    osvbng-up    -n    ${up-ns}    --wait    --timeout    120s
    Wait Until Keyword Succeeds    120s    2s    UP Pods Should Be Gone
    Wait Until Keyword Succeeds    30s    1s    Netns Exec Should Succeed    ${k3s}    ip -o link show ${port-netdev}
    ${rc}    ${out} =    Netns Exec    ${k3s}    ip -o link show access0
    Should Not Be Equal As Integers    ${rc}    0    the netdev kept its role name on the node: ${out}
    ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${port-pci}/driver)
    Should Be Equal    ${driver}    mlx5_core
    Install UP Release    ${CURDIR}/config/k3s/up-values.yaml
    ${pod} =    UP Pod
    Wait Until Keyword Succeeds    120s    2s    Pod Log Should Contain    ${up-ns}    ${pod}    vpp punt attached
    VPP Hardware Should Show    ${up1}    access0    Mellanox ConnectX-4/5/6 Family
    Wait Until Keyword Succeeds    90s    1s    Audit Clean Lines Exceed    ${audits}
    # up1's uninstall moved the group to up2; back where the cases
    # above expect it on a standing lab.
    Configure CP Should Succeed    ${cp}    ${cp-config}/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    60s
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

*** Keywords ***
Audit Clean Lines Exceed
    [Arguments]    ${previous}
    ${n} =    Count Log Lines    ${cp}    "msg":"audit clean"    "logical_up":"up-lab-1"
    Should Be True    ${n} > ${previous}    no audit of up-lab-1 came back clean since the new pod


Send Frames
    [Documentation]    Raw frames out of the far port on the wire, past
    ...    the bridge, to port 0 (tests/lib/raw-frames.py).
    [Arguments]    ${dst}    ${tags}    ${count}
    Host Should Succeed    ${hw} send ${dst} ${probe-src} ${tags} ${count}

Probe Frames Received
    [Documentation]    Sends 500 frames to a destination MAC on the
    ...    inner-any circuit's tags and returns how many VPP counted on
    ...    up1's inner-any sub-interface two seconds later. The circuit
    ...    holds no subscriber, so the count is the probe's alone.
    [Arguments]    ${dst}
    ${rx0} =    Interface RX    ${up1}    ${sub-inner-any}
    Send Frames    ${dst}    ${probe-tags}    500
    Sleep    2s    the frames sent are counted at the interface
    ${rx1} =    Interface RX    ${up1}    ${sub-inner-any}
    ${received} =    Evaluate    ${rx1} - ${rx0}
    RETURN    ${received}

Promiscuous Mode Should Be Off
    [Documentation]    The port's unicast promiscuous mode as the dpdk
    ...    plugin holds it.
    ${shown} =    Execute VPP Command    ${up1}    show hardware-interfaces access0
    Should Match Regexp    ${shown}    promiscuous: unicast off    access0 is promiscuous: ${shown}

Port MAC In VPP
    [Documentation]    access0's own Ethernet address, the port's
    ...    burned-in one.
    ${shown} =    Execute VPP Command    ${up1}    show hardware-interfaces access0
    ${m} =    Get Regexp Matches    ${shown}    Ethernet address ([0-9a-f:]{17})    1
    Should Not Be Empty    ${m}    no Ethernet address for access0: ${shown}
    RETURN    ${m}[0]

Capture From The Trunk
    [Documentation]    Up to ${count} frames matching the filter that
    ...    the far port received from port 0, three seconds at most,
    ...    printed with their headers.
    [Arguments]    ${filter}    ${count}
    ${far} =    Host Should Succeed    ${hw} far-netdev
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo timeout 3 tcpdump -nn -e -Q in -c ${count} -i ${far} '${filter}' 2>/dev/null
    Log    ${out}
    RETURN    ${out}

Deploy Hardware Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}
        # The host's helm needs the node's kubeconfig in every run.
        Write Kubeconfig    ${k3s-addr}
        RETURN
    END
    # The card as osvbng-dut keeps it before anything, whatever a
    # cancelled run left behind, then the access segment.
    Host Should Succeed    ${hw} reset
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Host Should Succeed    ${hw} segment ${bridge}
    Deploy Topology    ${lab-file}
    # The node's namespace holds the port's netdev, as a real node's
    # does, before the kubelet and the device plugin look for it.
    Host Should Succeed    ${hw} port-in ${k3s}
    Wait For The Node
    Import Images Into Node    osvbng-up:local
    Write Kubeconfig    ${k3s-addr}
    Kubectl Should Succeed    create    namespace    ${up-ns}
    Kubectl Should Succeed    label    namespace    ${up-ns}    pod-security.kubernetes.io/enforce\=privileged
    Kubectl Should Succeed    label    node    k3s    osvbng.veesix.net/user-plane\=up-lab-1
    Apply Device Plugin    ${CURDIR}/config/k3s/sriovdp.yaml
    Install UP Release    ${CURDIR}/config/k3s/up-values.yaml

Destroy Hardware Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Keyword And Ignore Error    Save UP Pod Logs    end
    Destroy Topology    ${lab-file}    ${cp}    ${up2}
    Delete Host Bridge    ${bridge}
    ${keep} =    Lab Is Kept
    # Port 0's netdev returns to the host when the node is gone, under
    # the role name the pod knew it by; the reset gives its own back.
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
    Harvest Coverage    44-hw-mlx5    ${cover-nodes}
