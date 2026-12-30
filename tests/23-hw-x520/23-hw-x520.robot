# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The DPDK ports on real hardware (ADR 0052 and its amendment of
2026-11-10, research/dataplane-port.md DPP-7, DPP-8, DPP-10, DPP-11,
DPP-14, DPP-18, DPP-20 to DPP-22; issue #344), on the X520 of an
osvbng-dut node (ixgbe PFs, ixgbevf VFs; ADR 0107, context
design/test-hosts.md), run by hw.yml on a nic-x520 runner. ens2f0 is
the UPs', cabled to the peer node's 10G port 0; the peer patches that
port to its 10G port 1, cabled back to ens2f1, which sits in blaster's
namespace (tests/lib/peer.sh). The far end of ens2f0's carrier is the
peer's port.

The VF phase: the node unit makes ens2f0's 63 VFs trusted with spoof
checking off and binds them to vfio-pci; the SR-IOV device plugin hands
VF 0 to up1, a pod of the osvbng-up chart on the k3s node, and up2, a
containerlab UP, holds VF 1 by address. Both are members of srg-1. The
circuits are a QinQ (100.7), a dot1ad (300.400 on 0x88a8), a single
tag (200) and an inner-any (101.any), which the VF carries only behind
osvbng-vpp's patch 0003: the 82599 VF filters a frame by its outer
802.1Q VID, so the patch programs that VID for every tagged
sub-interface and none for a dot1ad one. Two more match any inner tag
and hold homes, a C-VLAN each: 103 for IPoE and 104 for PPPoE (ADR
0129); 101 holds none, since cases count its frames. Dual-stack
subscribers on all but 101, a switchover to up2 and back on the VFs' MAC filters, the
filter pool exhausted and the loss measured while groups leave. The PF
phase: the node rebinds the whole of ens2f0, up1 forwards on it, and a
carrier loss on the wire is the port's link down.

The PPPoE clients keep a two minute keepalive (blaster's interval 5,
retry 24) and never reconnect. The reset cases take the wire's carrier
away on purpose, for as long as the rig takes to read both ports down,
change the PF's MTU and bring the far port back: 9.5 s on a quiet node
and 16.2 s on a busy one (osvbng #1058, where a 15 s keepalive ended
both sessions and a later case's check reported them). What the suite
asserts of its sessions is that a reset costs none, so its clients
outlast any cut a case can make and still pass: its two waits for the
ports are bounded at twenty seconds each. The user plane's own echo offload
stays at the profile's 5 s by 3: it counts nothing while its group is
held backup for want of the port.

The core role is af_packet on veths to tests/03's FRR core (the
amendment's point 3). The lab images are the coverage builds of
tests/build-images.sh; up1's chart sets no GOCOVERDIR, so only the CP
and up2 are harvested.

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

Suite Setup        Deploy Hardware Lab
Suite Teardown      Destroy Hardware Lab

*** Variables ***
${lab-name}         vbng-hw-x520
${lab-file}         ${CURDIR}/23-hw-x520.clab.yml
${cp}               clab-${lab-name}-cp
${k3s}              clab-${lab-name}-k3s
${k3s-addr}         172.31.100.240
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${up-ns}            osvbng-up
# up1 is a pod: the shared keywords run "docker exec <container> ...",
# and this reaches the pod's agent container through the node, so
# Execute VPP Command and Docker Exec take up1 as they take up2. Its
# logs are the pod's (k3s.robot), not docker's.
${up1}              ${k3s} kubectl exec -n ${up-ns} daemonset/osvbng-up -c osvbng-up --
${hw}               ${CURDIR}/../lib/hw-x520.sh
${pf0}              0000:37:00.0
${vf0}              0000:37:10.0
${vf1}              0000:37:10.2
${cover-nodes}      cp up2
${session-count}    7
# Of them, by protocol: VPP holds IPoE and PPPoE sessions apart.
${ipoe-count}       5
${ppp-count}        2
${flows}            6
@{families}         ipv4    ipv6    ipv6pd
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${probe-src}        02:00:00:00:23:01
# The circuits' sub-interfaces, outer << 12 | inner (handover.go
# subifSpec; an inner-any circuit takes the outer alone).
${sub-qinq}         access0.409607
${sub-dot1q}        access0.819200
${sub-dot1ad}       access0.1229200
${sub-inner-any}    access0.413696
${sub-homes}        access0.421888
${sub-ppp-homes}    access0.425984
# The PF's MAC filter pool for its VFs with 63 of them, as measured on
# the X520 with nothing else holding an entry: 48 fit, the 49th is
# refused. ixgbe_sriov.c ixgbe_alloc_vf_macvlans sizes its list at 49
# (128 RAR entries less 15 for the PF, one for its own address, one
# per VF); the one between is not accounted for. srg-1's virtual MAC
# holds one entry.
${mac-pool}         48
# The switchover budget, tests/03's: the 4.5.47.2 sequence plus one BGP
# update per member, the core's best path moving on the second.
${move-budget}      2.0

*** Test Cases ***
# --- The VF phase: the node, the device plugin, the vfio path ---

The Node Unit Makes Trusted VFs Without Spoof Checking On vfio-pci
    [Documentation]    DPP-8, DPP-11, DPP-21 (ADR 0052 point 3): the node
    ...    unit as shipped made the 63 VFs ens2f0 offers, each trusted
    ...    with spoof checking off and no port VLAN, and bound them to
    ...    vfio-pci by driver_override, with the IOMMU on, vfio's unsafe
    ...    no-IOMMU mode off and each VF alone in its IOMMU group. The
    ...    PF stays on ixgbe, admin up, at its maximum MTU (the 82599's
    ...    PF refuses a VF frame over 1518 bytes while its own MTU is
    ...    1500) and all-multicast (a VF's all-multicast takes effect only
    ...    then).
    ${links} =    Host Should Succeed    ip -d link show ens2f0
    Should Contain    ${links}    state UP
    Should Contain    ${links}    ALLMULTI
    ${mtu} =    Get Regexp Matches    ${links}    \\bmtu (\\d+)    1
    ${max} =    Get Regexp Matches    ${links}    maxmtu (\\d+)    1
    Should Be Equal    ${mtu}[0]    ${max}[0]
    ${vfs} =    Get Regexp Matches    ${links}    (?m)^\\s+vf \\d+ .*spoof checking off.*trust on
    Length Should Be    ${vfs}    63    ${links}
    Should Not Match Regexp    ${links}    vf \\d+ .*vlan [1-9]
    ${pf-driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf0}/driver)
    Should Be Equal    ${pf-driver}    ixgbe
    FOR    ${vf}    IN    ${vf0}    ${vf1}
        ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${vf}/driver)
        Should Be Equal    ${driver}    vfio-pci
        ${override} =    Host Should Succeed    cat /sys/bus/pci/devices/${vf}/driver_override
        Should Be Equal    ${override}    vfio-pci
        ${group} =    Host Should Succeed    ls /sys/bus/pci/devices/${vf}/iommu_group/devices
        Should Be Equal    ${group}    ${vf}    ${vf} shares its IOMMU group: ${group}
    END
    # A kernel built without CONFIG_VFIO_NOIOMMU, as Debian 13's is, has
    # no such mode and no parameter for it.
    ${noiommu} =    Host Should Succeed    cat /sys/module/vfio/parameters/enable_unsafe_noiommu_mode 2>/dev/null || echo absent
    Should Be True    '${noiommu}' in ('N', 'absent')    vfio's unsafe no-IOMMU mode is ${noiommu}

The Device Plugin Hands The Unprivileged Pod One VF
    [Documentation]    DPP-7, DPP-10 (ADR 0052 point 2): the SR-IOV
    ...    device plugin as shipped, with the lab's selector, advertises
    ...    VF 0 as veesix.net/access0; the pod requests one, holds no
    ...    privilege, finds the VF's address in PCIDEVICE_VEESIX_NET_ACCESS0
    ...    and the VF's vfio group in its /dev/vfio, which nothing but
    ...    the device plugin put there.
    ${alloc} =    Kubectl Should Succeed    get    node    k3s    -o    jsonpath={.status.allocatable.veesix\\.net/access0}
    Should Be Equal    ${alloc}    1
    ${pod} =    UP Pod
    ${limits} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.containers[0].resources.limits}
    Should Contain    ${limits}    "veesix.net/access0":"1"
    ${ctx} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.containers[0].securityContext}
    Should Not Contain    ${ctx}    privileged
    ${rc}    ${addr} =    Docker Exec    ${up1}    printenv PCIDEVICE_VEESIX_NET_ACCESS0
    Should Be Equal    ${addr}    ${vf0}
    ${group} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${vf0}/iommu_group)
    ${rc}    ${dev} =    Docker Exec    ${up1}    ls /dev/vfio
    Should Contain    ${dev}    ${group}    the pod has no /dev/vfio/${group}: ${dev}
    ${volumes} =    Kubectl Should Succeed    get    pod    -n    ${up-ns}    ${pod}    -o    jsonpath={.spec.volumes}
    Should Not Contain    ${volumes}    /dev/vfio

VPP Takes Each Bound VF Without A Bind Pass, Named By Role
    [Documentation]    DPP-5, DPP-8 (ADR 0052 point 7): each UP renders
    ...    its VF with uio-driver vfio-pci, so VPP's bind pass leaves
    ...    the node's binding alone (the VF is still on vfio-pci with
    ...    its override), and the 82599 VF is VPP's access0, its link
    ...    up from the PF's carrier.
    FOR    ${up}    ${vf}    IN    ${up1}    ${vf0}    ${up2}    ${vf1}
        ${rc}    ${conf} =    Docker Exec    ${up}    cat /run/vpp/startup.conf
        Should Contain    ${conf}    uio-driver vfio-pci
        Should Contain    ${conf}    dev ${vf} { name access0
        Should Not Contain    ${conf}    no-pci
        ${hw} =    Execute VPP Command    ${up}    show hardware-interfaces access0
        Should Contain    ${hw}    Intel 82599 VF
        Should Contain    ${hw}    carrier up
        ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${vf}/driver)
        Should Be Equal    ${driver}    vfio-pci
    END

The Buffer Pools Are On Locked Hugepages
    [Documentation]    DPP-14 (ADR 0052 point 8): with a DPDK port each
    ...    UP's buffer pool is pinned to 2 MiB pages, which vfio maps for
    ...    DMA under IPC_LOCK; VPP's fallback to normal pages never ran.
    FOR    ${up}    IN    ${up1}    ${up2}
        ${physmem} =    Execute VPP Command    ${up}    show physmem
        Should Match Regexp    ${physmem}    arena 'buffers-numa-\\d' pages \\d+ subpage-size 2M
        ${rc}    ${caps} =    Docker Exec    ${up}    grep CapEff /proc/1/status
        ${eff} =    Evaluate    int($caps.split()[-1], 16) >> 14 & 1
        Should Be Equal As Integers    ${eff}    1    ${up} lacks IPC_LOCK: ${caps}
    END
    ${pod} =    UP Pod
    Pod Log Should Not Contain    ${up-ns}    ${pod}    falling back to non-hugepage
    ${rc}    ${out} =    Run And Return Rc And Output    docker logs ${up2} 2>&1 | grep -c 'falling back to non-hugepage' || true
    Should Be Equal As Integers    ${out}    0

# --- Bootstrap: two members on VFs ---

Both UPs Attach To Their Dataplane
    ${pod} =    UP Pod
    Wait Until Keyword Succeeds    120s    2s    Pod Log Should Contain    ${up-ns}    ${pod}    vpp punt attached
    Wait For UP Attached    ${up2}    120s

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    10.254.0.1

# --- The circuits on the VFs (patch 0003) ---

Every Circuit Shape Is Programmed On Both VFs
    [Documentation]    DPP-22, ADR 0052 amendment of 2026-11-10 points 1
    ...    and 2: on net_ixgbe_vf the QinQ, dot1ad, single tag and
    ...    inner-any circuits are all sub-interfaces of access0 on both
    ...    members, where unpatched VPP refused all but the single tag
    ...    with "unsupported VLAN setup"; no sub-interface was refused.
    ...    (A circuit refused while its loopback is not yet applied is
    ...    the agent's ordinary retry, ADR 0052 second amendment.)
    FOR    ${up}    IN    ${up1}    ${up2}
        ${ifs} =    Execute VPP Command    ${up}    show interface
        FOR    ${sub}    IN    ${sub-qinq}    ${sub-dot1q}    ${sub-dot1ad}    ${sub-inner-any}    ${sub-homes}    ${sub-ppp-homes}
            Should Contain    ${ifs}    ${sub}    ${sub} missing on ${up}
        END
        ${log} =    Execute VPP Command    ${up}    show logging
        Should Not Contain    ${log}    unsupported VLAN setup
    END
    ${refused} =    Count Log Lines    ${cp}    "msg":"entity status"    create_subif
    Should Be Equal As Integers    ${refused}    0    a circuit's sub-interface was refused

Subscribers Come Online Through up1 On QinQ, Dot1ad, A Single Tag And Any C-VLAN
    [Documentation]    DPP-21, DPP-22: one dual-stack session per
    ...    encapsulation and per home of the two any C-VLAN circuits
    ...    through up1's VF, IPv4, IA_NA and IA_PD, six
    ...    flows each verified both ways: DHCP, ND and the traffic all
    ...    pass the VF's MAC and VLAN filters.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${ipoe-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${ipoe-count}
    Wait For PPPoE Sessions In VPP    ${up1}    ${ppp-count}
    Wait For PPPoE Sessions In VPP    ${up2}    ${ppp-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}

The VF Transmits From The Virtual MAC With Each Circuit's Tags
    [Documentation]    DPP-21: on the wire, up1's VF sends the
    ...    downstream of each circuit from the group's virtual MAC, not
    ...    its own, with the circuit's tags as built: 0x8100 100 over
    ...    0x8100 7, 0x8100 200, and 0x88a8 300 over 0x8100 400. The
    ...    PF's anti-spoofing would drop every one of them (spoof
    ...    checking off is the node unit's).
    ${frames} =    Capture On The Far Port    ether src ${virtual-mac}    200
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
    ${frames} =    Capture On The Far Port    ether src ${virtual-mac}    400
    FOR    ${outer}    IN    103    104
        FOR    ${inner}    IN    11    12
            Should Match Regexp    ${frames}    ethertype 802\\.1Q \\(0x8100\\).*vlan ${outer},.*ethertype 802\\.1Q \\(0x8100\\), vlan ${inner},
        END
    END

An Inner-Any Circuit Receives Every Inner Tag Under Its Outer VID
    [Documentation]    DPP-22: frames to the virtual MAC on 101.5 and
    ...    101.9 reach up1's inner-any sub-interface, the VF's filter
    ...    passing them by the outer VID 101 the patch programmed.
    ${rx0} =    Interface RX    ${up1}    ${sub-inner-any}
    Send Frames    ${virtual-mac}    8100:101,8100:5    100
    Send Frames    ${virtual-mac}    8100:101,8100:9    100
    Wait Until Keyword Succeeds    5s    0.5s    Interface RX Should Reach    ${up1}    ${sub-inner-any}    ${rx0 + 200}

The VF's Filter Passes A Programmed Outer VID And Drops Any Other
    [Documentation]    ADR 0052 amendment of 2026-11-10 point 1: the
    ...    filter is on, by outer VID, never accept-all. Frames on
    ...    100.99 (no circuit, but 100 is programmed for the QinQ)
    ...    reach VPP and are counted as an unknown VLAN; frames on
    ...    102.5 (nothing programmed) never reach VPP at all.
    ${unknown0} =    Unknown VLAN Frames    ${up1}
    Send Frames    ${virtual-mac}    8100:100,8100:99    100
    Wait Until Keyword Succeeds    5s    0.5s    Unknown VLAN Frames Should Reach    ${up1}    ${unknown0 + 100}
    ${unknown1} =    Unknown VLAN Frames    ${up1}
    Send Frames    ${virtual-mac}    8100:102,8100:5    100
    Sleep    2s    two seconds in which none of the hundred frames may reach VPP
    ${unknown2} =    Unknown VLAN Frames    ${up1}
    Should Be Equal As Integers    ${unknown2}    ${unknown1}    frames on outer VID 102 reached VPP: the filter is not on

An 802.1ad Outer Tag Passes The VF As Untagged
    [Documentation]    ADR 0052 amendment of 2026-11-10 point 1, why a
    ...    dot1ad circuit programs nothing: the 82599 filter does not
    ...    read 0x88a8 as a tag, so a dot1ad frame with no circuit
    ...    (333.5) still reaches VPP, counted as an unknown VLAN.
    ${unknown0} =    Unknown VLAN Frames    ${up1}
    Send Frames    ${virtual-mac}    88a8:333,8100:5    100
    Wait Until Keyword Succeeds    5s    0.5s    Unknown VLAN Frames Should Reach    ${up1}    ${unknown0 + 100}

A Circuit Leaving Keeps Its Sibling's Outer VID And The Last Releases It
    [Documentation]    ADR 0052 amendment of 2026-11-10 points 1 and 5:
    ...    the VF's VIDs are counted per sub-interface and released on
    ...    the delete. A second QinQ circuit on outer 100 comes and
    ...    goes and 100.99 still reaches VPP (the QinQ keeps the VID);
    ...    the inner-any circuit, outer 101's only user, goes and frames
    ...    on 101 stop reaching VPP; it comes back and they arrive
    ...    again. The sessions never notice.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/qinq-sibling.json
    Wait Until Keyword Succeeds    30s    1s    Interface Should Exist    ${up1}    access0.409608
    Delete CP Config Acknowledging Should Succeed    ${cp}    /access/circuits/circuit[id=ac-qinq-8]    entity-disruptive
    Wait Until Keyword Succeeds    30s    1s    Interface Should Not Exist    ${up1}    access0.409608
    ${unknown0} =    Unknown VLAN Frames    ${up1}
    Send Frames    ${virtual-mac}    8100:100,8100:99    100
    Wait Until Keyword Succeeds    5s    0.5s    Unknown VLAN Frames Should Reach    ${up1}    ${unknown0 + 100}
    Delete CP Config Acknowledging Should Succeed    ${cp}    /access/circuits/circuit[id=ac-inner-any]    entity-disruptive
    Wait Until Keyword Succeeds    30s    1s    Interface Should Not Exist    ${up1}    ${sub-inner-any}
    ${unknown1} =    Unknown VLAN Frames    ${up1}
    Send Frames    ${virtual-mac}    8100:101,8100:5    100
    Sleep    2s    two seconds in which none of the hundred frames may reach VPP
    ${unknown2} =    Unknown VLAN Frames    ${up1}
    Should Be Equal As Integers    ${unknown2}    ${unknown1}    outer VID 101 outlived its last sub-interface
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait Until Keyword Succeeds    30s    1s    Interface Should Exist    ${up1}    ${sub-inner-any}
    ${rx0} =    Interface RX    ${up1}    ${sub-inner-any}
    Send Frames    ${virtual-mac}    8100:101,8100:5    100
    Wait Until Keyword Succeeds    5s    0.5s    Interface RX Should Reach    ${up1}    ${sub-inner-any}    ${rx0 + 100}
    Verify No Session Flaps    ${subscribers}

# --- The virtual MAC as a hardware filter, and the switchover ---

The Backup's VF Never Receives The Virtual MAC's Frames
    [Documentation]    DPP-20 (ADR 0052 point 10): the virtual MAC is a
    ...    MAC filter entry on the active member's VF alone; frames to
    ...    it from the wire are delivered to up1's VF, never to up2's,
    ...    where VPP skips the software DMAC check and would otherwise
    ...    forward nothing it should. Frames to the virtual MAC on 200
    ...    move up1's sub-interface counter and not up2's.
    ${a0} =    Interface RX    ${up1}    ${sub-dot1q}
    ${b0} =    Interface RX    ${up2}    ${sub-dot1q}
    Send Frames    ${virtual-mac}    8100:200    500
    Wait Until Keyword Succeeds    5s    0.5s    Interface RX Should Reach    ${up1}    ${sub-dot1q}    ${a0 + 500}
    ${b1} =    Interface RX    ${up2}    ${sub-dot1q}
    ${seen} =    Evaluate    ${b1} - ${b0}
    Should Be True    ${seen} < 50    up2 received ${seen} frames while backup

Switchover To up2 Moves The Sessions Onto Its VF
    [Documentation]    SRG-16, ADR 0037, ADR 0021: the CP makes up2
    ...    active; bng_srg adds the virtual MAC on up2's VF and up1's
    ...    leaves, the announce moves the far side's path, the core's
    ...    best path moves, and no subscriber lost more than a second
    ...    of traffic in either direction.
    Sleep    10s    traffic before the move, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Activate Member And Time The Move    ${up2}    ${CURDIR}/config/cp/active-up2.json    2
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Sleep    10s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}

The Virtual MAC Follows The Group To up2's VF
    [Documentation]    DPP-20: the filter entry moved with the group;
    ...    frames to the virtual MAC now reach up2 and not up1.
    ${a0} =    Interface RX    ${up1}    ${sub-dot1q}
    ${b0} =    Interface RX    ${up2}    ${sub-dot1q}
    Send Frames    ${virtual-mac}    8100:200    500
    Wait Until Keyword Succeeds    5s    0.5s    Interface RX Should Reach    ${up2}    ${sub-dot1q}    ${b0 + 500}
    ${a1} =    Interface RX    ${up1}    ${sub-dot1q}
    ${seen} =    Evaluate    ${a1} - ${a0}
    Should Be True    ${seen} < 50    up1 received ${seen} frames while backup

Switchover Back To up1 Moves The Sessions Back
    Sleep    10s    traffic before the move, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Activate Member And Time The Move    ${up1}    ${CURDIR}/config/cp/active-up1.json    1
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Sleep    10s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${up}    ${down}
    Verify No Session Flaps    ${subscribers}

A Carrier Loss Is Each VF's Link Down Within The Poll
    [Documentation]    DPP-18 (TR-459 R-117): the far port goes down,
    ...    the wire's carrier with it, and up2 logs and reports its VF's
    ...    access0 down within VPP's 100 ms poll (the VF reads the PF's
    ...    link); it comes back the same way.
    [Teardown]    Host Should Succeed    ${hw} far-up
    ${downs} =    Count Log Lines    ${up2}    "msg":"port link"    "up":false
    ${t0} =    Set Far Link And Time    down
    Wait Until Keyword Succeeds    10s    0.05s    Port Link Lines Exceed    false    ${downs}
    ${line} =    Last Log Line    ${up2}    "msg":"port link"    "up":false
    ${t1} =    Log Line Time    ${line}
    ${lag} =    Evaluate    ${t1} - ${t0}
    Log    up2's access0 down acted on ${lag} s after the far port went down    console=yes
    Should Be True    ${lag} < 0.5    the carrier loss took ${lag} s to act on
    Wait For Port Link    ${cp}    up-lab-2    access0    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    ${ups} =    Count Log Lines    ${up2}    "msg":"port link"    "up":true
    ${t0} =    Set Far Link And Time    up
    Wait Until Keyword Succeeds    15s    0.05s    Port Link Lines Exceed    true    ${ups}
    ${line} =    Last Log Line    ${up2}    "msg":"port link"    "up":true
    ${t1} =    Log Line Time    ${line}
    ${lag} =    Evaluate    ${t1} - ${t0}
    Log    up2's access0 up acted on ${lag} s after the far port came up    console=yes
    Wait For Port Link    ${cp}    up-lab-2    access0    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up

A PF Reset Under The VFs Restarts Both Ports And The Traffic Resumes
    [Documentation]    DPP-18, osvbng-vpp patch 0004 (ADR 0052 amendment of
    ...    2026-11-10 point 10): an ixgbe PF resets on its own MTU change
    ...    (and on a carrier loss with transmit pending), each VF then
    ...    loses its mailbox clear-to-send and DPDK's ixgbevf raises
    ...    RTE_ETH_EVENT_INTR_RESET; VPP restarts the port, so both
    ...    members' access0 come back up and the subscribers' traffic
    ...    resumes, where unpatched VPP left the VFs down until it
    ...    restarted. The PF stays at 9000 for the next case, whose own
    ...    reset puts it back.
    [Teardown]    Run Keyword If Test Failed    PF Back To Its Maximum MTU
    PF Starts The Case At MTU    max
    ${a0} =    Port Restarts In VPP    ${up1}
    ${b0} =    Port Restarts In VPP    ${up2}
    Host Should Succeed    ip link set ens2f0 mtu 9000
    Wait Until Keyword Succeeds    30s    0.5s    Port Restarts In VPP Should Exceed    ${up1}    ${a0}
    Wait Until Keyword Succeeds    30s    0.5s    Port Restarts In VPP Should Exceed    ${up2}    ${b0}
    Wait For Port Link    ${cp}    up-lab-2    access0    up    30s
    Wait For Port Link    ${cp}    up-lab-1    access0    up    30s
    Wait Until Keyword Succeeds    30s    1s    Downstream Keeps Arriving
    # The upstream is addressed to the virtual MAC, a filter entry the
    # restart must have put back on the active member's VF.
    Wait Until Keyword Succeeds    30s    1s    Upstream Keeps Arriving
    # The restart asks for all-multicast again: the PF's reset cleared
    # it, and without it no RS, NS or DHCPv6 Solicit reaches a VF.
    FOR    ${up}    IN    ${up1}    ${up2}
        ${m0} =    Multicast RX    ${up}
        Send Frames    33:33:00:01:00:02    8100:200    100
        Wait Until Keyword Succeeds    5s    0.5s    Multicast RX Should Reach    ${up}    ${m0 + 100}
    END
    Verify No Session Flaps    ${subscribers}

A PF Reset Without Carrier Is Recovered Once The Carrier Returns
    [Documentation]    DPP-18, osvbng-vpp patch 0004 (ADR 0052 amendment of
    ...    2026-11-10 point 10): the case a carrier loss with transmit
    ...    pending makes, forced: the PF resets (its MTU back to the
    ...    maximum) while the wire has no carrier, so the restart VPP makes
    ...    at the event can fail (the VF's reset handshake times out
    ...    against a PF still resetting) and is tried again every second
    ...    until it succeeds. Both members' access0 come back once the
    ...    carrier does, multicast passes and the traffic resumes.
    [Teardown]    Run Keywords
    ...    Host Should Succeed    ${hw} far-up    AND
    ...    PF Back To Its Maximum MTU
    PF Starts The Case At MTU    9000
    ${a0} =    Port Restarts In VPP    ${up1}
    ${b0} =    Port Restarts In VPP    ${up2}
    Set Far Link And Time    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    Wait For Port Link    ${cp}    up-lab-2    access0    down
    PF Back To Its Maximum MTU
    Sleep    5s
    Set Far Link And Time    up
    Wait Until Keyword Succeeds    60s    0.5s    Port Restarts In VPP Should Exceed    ${up1}    ${a0}
    Wait Until Keyword Succeeds    60s    0.5s    Port Restarts In VPP Should Exceed    ${up2}    ${b0}
    Wait For Port Link    ${cp}    up-lab-1    access0    up    60s
    Wait For Port Link    ${cp}    up-lab-2    access0    up    60s
    FOR    ${up}    IN    ${up1}    ${up2}
        ${m0} =    Multicast RX    ${up}
        Send Frames    33:33:00:01:00:02    8100:200    100
        Wait Until Keyword Succeeds    5s    0.5s    Multicast RX Should Reach    ${up}    ${m0 + 100}
    END
    Wait Until Keyword Succeeds    60s    1s    Downstream Keeps Arriving
    Wait Until Keyword Succeeds    60s    1s    Upstream Keeps Arriving

A Carrier Lost Just After A PF Reset's Restart Is Reported Down
    [Documentation]    DPP-18 (TR-459 R-117), osvbng-vpp patch 0004: the
    ...    restart stops the port, which makes the dpdk plugin forget the
    ...    device's link, and the plugin's poll reports changes only. A
    ...    far port that goes down within a second of the restart, before
    ...    the link was ever read up again, was therefore never reported:
    ...    both members showed access0 up with no carrier until the next
    ...    link event (seen for twenty seconds and more). The restart now
    ...    sets the interface's link down itself, so both members report
    ...    the loss, and the return.
    [Teardown]    Run Keywords
    ...    Host Should Succeed    ${hw} far-up    AND
    ...    PF Back To Its Maximum MTU
    PF Starts The Case At MTU    max
    ${a0} =    Port Restarts In VPP    ${up1}
    ${b0} =    Port Restarts In VPP    ${up2}
    Host Should Succeed    ip link set ens2f0 mtu 9000
    Wait Until Keyword Succeeds    30s    0.2s    Port Restarts In VPP Should Exceed    ${up1}    ${a0}
    Wait Until Keyword Succeeds    30s    0.2s    Port Restarts In VPP Should Exceed    ${up2}    ${b0}
    Set Far Link And Time    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    Wait For Port Link    ${cp}    up-lab-2    access0    down
    Set Far Link And Time    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up    60s
    Wait For Port Link    ${cp}    up-lab-2    access0    up    60s
    PF Starts The Case At MTU    max

A PF Notice Lost To A Busy VF Is Made Up At The VF's Next Request
    [Documentation]    DPP-18, osvbng-vpp patch 0008 (ADR 0052 amendment of
    ...    2026-11-30, the lost reset notice): the PF tells a VF to
    ...    restart with one mailbox message it never sends again, and the
    ...    message is lost when it meets a request of the VF's own, which
    ...    is what a group moving on the same link event makes. Forced
    ...    here: up2's VF is kept busy asking for promiscuous mode, which
    ...    an 82599 PF never grants, while the PF pings it alone (a VF
    ...    link state change clears its clear-to-send and pings once,
    ...    ixgbe_set_vf_link_state). Unpatched, the third ping of the
    ...    first run was lost and the port never restarted; patched, the PF's
    ...    refusal of the next request is the notice, so every ping ends
    ...    in a restart.
    [Teardown]    Stop The Mailbox Load    ${up2}
    # What this case does to up2's VF is done to a backup: twenty
    # restarts in six seconds on the member that carries the subscribers
    # is past a PPPoE client's keepalive when a reset case's cut came
    # just before (osvbng #989).
    The Group Starts The Case On up1
    Start The Mailbox Load    ${up2}
    FOR    ${round}    IN RANGE    20
        ${b0} =    Port Restarts In VPP    ${up2}
        # VF 1 of ens2f0 is ${vf1}, up2's.
        Host Should Succeed    ip link set ens2f0 vf 1 state auto
        Wait Until Keyword Succeeds    10s    0.2s    Port Restarts In VPP Should Exceed    ${up2}    ${b0}
    END
    Stop The Mailbox Load    ${up2}
    Wait For Port Link    ${cp}    up-lab-2    access0    up    30s
    ${m0} =    Multicast RX    ${up2}
    Send Frames    33:33:00:01:00:02    8100:200    100
    Wait Until Keyword Succeeds    5s    0.5s    Multicast RX Should Reach    ${up2}    ${m0 + 100}
    Wait Until Keyword Succeeds    60s    1s    Downstream Keeps Arriving
    Wait Until Keyword Succeeds    60s    1s    Upstream Keeps Arriving

# --- The PF's MAC filter pool ---

A Full Filter Pool Refuses The Activation On up2 By Name
    [Documentation]    DPP-20, ADR 0052 amendment of 2026-11-10 point 4:
    ...    on ixgbe the VFs' extra MACs share one pool of the PF's, 48
    ...    with 63 VFs as measured, not iavf's 16 per VF. srg-1's virtual
    ...    MAC on up1's VF holds one entry; VF 62 on the kernel's ixgbevf
    ...    takes the other 47, and one more is refused by the PF, so the
    ...    pool is full. The switchover to up2 then cannot add the virtual MAC to
    ...    up2's VF: the activation is refused naming up2's port and the
    ...    group stays active on up1, its subscribers forwarding.
    [Teardown]    Run Keyword If Test Failed    Host Should Succeed    ${hw} unfill 62
    The Group Starts The Case On up1
    ${spare} =    Evaluate    ${mac-pool} - 1
    Host Should Succeed    dmesg -C
    Host Should Succeed    ${hw} fill 62 ${spare}
    ${kernel} =    Host Should Succeed    dmesg
    Should Not Contain    ${kernel}    no space for it    the pool was full before ${spare} MACs: ${kernel}
    Host Should Succeed    ${hw} fill 62 ${mac-pool}
    ${kernel} =    Host Should Succeed    dmesg
    Should Contain    ${kernel}    requested a MACVLAN filter but there is no space for it
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Set Suite Variable    ${audits-before-pool}    ${audits}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For Log Line    ${cp}    "msg":"entity status"    30s    srg srg-1 on ports access0: bng_srg_set_state: a port refuses the group
    SRG State In VPP Should Be    ${up1}    active
    ${groups} =    Execute VPP Command    ${up2}    show bng srg
    Should Not Contain    ${groups}    active    a refused activation went active: ${groups}
    ${before} =    Session Traffic Field    ${subscribers}    1    downstream-ipv4-rx-packets
    Wait Until Keyword Succeeds    3s    200ms
    ...    Session Traffic Field Exceeds    ${subscribers}    1    downstream-ipv4-rx-packets    ${before}

The Activation Goes Through Once The Pool Has Room
    [Documentation]    DPP-20: VF 62's MACs gone, the agent's retry adds
    ...    the virtual MAC on up2's VF and the switchover the CP asked for
    ...    completes; the group then moves back to up1 for the PF phase.
    ...    The UP converges and no session flapped.
    Host Should Succeed    ${hw} unfill 62
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    60s
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For New Audit Clean    ${cp}    ${audits-before-pool}
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}

# --- The PF phase: the whole of ens2f0 ---

The Node Rebinds The Whole PF And The Device Plugin Hands It Over
    [Documentation]    DPP-7, DPP-8, DPP-10, DPP-11: with the UPs gone
    ...    the node unit binds the whole of ens2f0 to vfio-pci (its
    ...    netdev holds no address, so the unit allows it), the device
    ...    plugin advertises it as veesix.net/access0, and the new pod
    ...    holds the PF's address and its group.
    Enter The PF Phase
    ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf0}/driver)
    Should Be Equal    ${driver}    vfio-pci
    ${rc}    ${addr} =    Docker Exec    ${up1}    printenv PCIDEVICE_VEESIX_NET_ACCESS0
    Should Be Equal    ${addr}    ${pf0}
    ${group} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${pf0}/iommu_group)
    ${rc}    ${dev} =    Docker Exec    ${up1}    ls /dev/vfio
    Should Contain    ${dev}    ${group}

VPP Drives The PF As access0
    [Documentation]    DPP-5, DPP-8: the 82599 PF is VPP's access0 on
    ...    net_ixgbe, rendered with uio-driver vfio-pci and left on the
    ...    node's binding, its link up from the carrier.
    ${pod} =    UP Pod
    Wait Until Keyword Succeeds    120s    2s    Pod Log Should Contain    ${up-ns}    ${pod}    vpp punt attached
    ${rc}    ${conf} =    Docker Exec    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    dev ${pf0} { name access0
    ${hw} =    Wait Until Keyword Succeeds    30s    1s    VPP Hardware Should Show    ${up1}    access0    carrier up
    Should Contain    ${hw}    Intel 82599
    Should Not Contain    ${hw}    82599 VF
    Wait For Audit Clean    ${cp}    up-lab-1

Subscribers Come Online Through The PF
    [Documentation]    DPP-22's other half: a PF has no VF filter, so the
    ...    same encapsulations forward through it unpatched, the homes of
    ...    the any C-VLAN circuits among them.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-1
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${ipoe-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}

A Carrier Loss Is The PF's Link Down
    [Documentation]    DPP-18: the far port goes down and up1 reports
    ...    the PF's access0 down, then up when it returns.
    [Teardown]    Host Should Succeed    ${hw} far-up
    Set Far Link And Time    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    Set Far Link And Time    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up    30s

*** Keywords ***
Send Frames
    [Documentation]    Raw frames out of ens2f1 in blaster's namespace,
    ...    through the peer node to ens2f0 (tests/lib/raw-frames.py).
    [Arguments]    ${dst}    ${tags}    ${count}
    Host Should Succeed    ${hw} send ${subscribers} ${dst} ${probe-src} ${tags} ${count}

Capture On The Far Port
    [Documentation]    Up to ${count} frames matching the filter on
    ...    ens2f1, three seconds at most, printed with their headers.
    [Arguments]    ${filter}    ${count}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    sudo ${hw} far ${subscribers} timeout 3 tcpdump -nn -e -c ${count} -i ens2f1 '${filter}' 2>/dev/null
    Log    ${out}
    RETURN    ${out}

The Group Starts The Case On up1
    [Documentation]    The reset cases leave the group where the CP's
    ...    promote-on-port-down put it, since each PF reset takes both
    ...    members' ports down at once and either may report first. A
    ...    case that acts on up2 as the backup starts from up1 active
    ...    with both ports up, whatever ran before it.
    Wait For Port Link    ${cp}    up-lab-1    access0    up    60s
    Wait For Port Link    ${cp}    up-lab-2    access0    up    60s
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

PF Starts The Case At MTU
    [Documentation]    ens2f0 at the MTU a reset case changes it from
    ...    (`max` for its maxmtu), so the case's own change resets the
    ...    PF whatever ran before it. Nothing when it already is; a
    ...    change here is a PF reset of its own, waited out: both VFs
    ...    restarted and their ports up.
    [Arguments]    ${mtu}
    ${now} =    Host Should Succeed    cat /sys/class/net/ens2f0/mtu
    ${max} =    Host Should Succeed    ip -d link show ens2f0 | grep -o "maxmtu [0-9]*" | cut -d" " -f2
    ${want} =    Set Variable If    '${mtu}' == 'max'    ${max}    ${mtu}
    IF    '${now}' == '${want}'    RETURN
    ${a0} =    Port Restarts In VPP    ${up1}
    ${b0} =    Port Restarts In VPP    ${up2}
    Host Should Succeed    ip link set ens2f0 mtu ${want}
    Wait Until Keyword Succeeds    30s    0.5s    Port Restarts In VPP Should Exceed    ${up1}    ${a0}
    Wait Until Keyword Succeeds    30s    0.5s    Port Restarts In VPP Should Exceed    ${up2}    ${b0}
    Wait For Port Link    ${cp}    up-lab-1    access0    up    30s
    Wait For Port Link    ${cp}    up-lab-2    access0    up    30s

PF Back To Its Maximum MTU
    [Documentation]    ens2f0 at its maxmtu as the node unit leaves it; a
    ...    change resets the PF, none when it already is.
    Host Should Succeed    m=$(ip -d link show ens2f0 | grep -o "maxmtu [0-9]*" | cut -d" " -f2); [ "$(cat /sys/class/net/ens2f0/mtu)" = "$m" ] || ip link set ens2f0 mtu $m

Port Restarts In VPP
    [Documentation]    The restarts VPP made of its port because the PMD
    ...    asked (osvbng-vpp patch 0004): the count its last log line of
    ...    one carries, not the number of lines, since the log is a ring
    ...    that drops its oldest.
    [Arguments]    ${up}
    ${log} =    Execute VPP Command    ${up}    show logging
    ${m} =    Get Regexp Matches    ${log}    the PMD asked for a reset; port restarted \\((\\d+)\\)    1
    IF    not $m    RETURN    ${0}
    ${n} =    Convert To Integer    ${m}[-1]
    RETURN    ${n}

Start The Mailbox Load
    [Documentation]    A loop in the UP's container that asks its VF's PF
    ...    for promiscuous mode and gives it back, one mailbox request
    ...    each, until Stop The Mailbox Load.
    [Arguments]    ${up}
    Run And Return Rc And Output    docker exec ${up} rm -f /tmp/mailbox-load-stop
    Start Process    docker    exec    ${up}    sh    -c
    ...    while [ ! -e /tmp/mailbox-load-stop ]; do vppctl -s ${VPPCTL_SOCK} set interface promiscuous on access0; vppctl -s ${VPPCTL_SOCK} set interface promiscuous off access0; done
    ...    alias=mailbox-load

Stop The Mailbox Load
    [Documentation]    Ends the loop, promiscuous mode off as it began;
    ...    nothing to do when it already ended.
    [Arguments]    ${up}
    Run And Return Rc And Output    docker exec ${up} touch /tmp/mailbox-load-stop
    Run Keyword And Ignore Error    Wait For Process    mailbox-load    timeout=20s    on_timeout=kill
    Run And Return Rc And Output    docker exec ${up} vppctl -s ${VPPCTL_SOCK} set interface promiscuous off access0

Port Restarts In VPP Should Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    Port Restarts In VPP    ${up}
    Should Be True    ${n} > ${previous}    ${up} restarted no port (${n})

Multicast RX
    [Documentation]    Multicast frames the port's device received, from
    ...    its extended statistics.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show hardware-interfaces access0
    ${m} =    Get Regexp Matches    ${out}    rx_multicast_packets\\s+(\\d+)    1
    IF    not $m    RETURN    ${0}
    ${n} =    Convert To Integer    ${m}[0]
    RETURN    ${n}

Multicast RX Should Reach
    [Arguments]    ${up}    ${expected}
    ${n} =    Multicast RX    ${up}
    Should Be True    ${n} >= ${expected}    ${up} received ${n} multicast frames, wanted ${expected}

Port Link Lines Exceed
    [Arguments]    ${state}    ${previous}
    ${n} =    Count Log Lines    ${up2}    "msg":"port link"    "up":${state}
    Should Be True    ${n} > ${previous}

Set Far Link And Time
    [Documentation]    The admin state of ens2f0's far port, on the
    ...    peer node, which drops or raises the wire's carrier; returns
    ...    the time it was set, on the peer's clock (both nodes keep
    ...    time by NTP; the ssh to the peer would add its own latency to
    ...    a time taken here). A raise returns once the far port's
    ...    carrier has held for a second (tests/lib/peer.sh link).
    [Arguments]    ${state}
    ${t0} =    Host Should Succeed    ${hw} far-${state}
    ${t0} =    Convert To Number    ${t0}
    RETURN    ${t0}

Interface Should Exist
    [Arguments]    ${up}    ${interface}
    ${ifs} =    Execute VPP Command    ${up}    show interface
    Should Contain    ${ifs}    ${interface}

Interface Should Not Exist
    [Arguments]    ${up}    ${interface}
    ${ifs} =    Execute VPP Command    ${up}    show interface
    Should Not Contain    ${ifs}    ${interface}

Unknown VLAN Frames
    [Documentation]    Frames ethernet-input received on a VLAN no
    ...    sub-interface matches: what passed the VF's filter with no
    ...    circuit for it.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show errors
    ${m} =    Get Regexp Matches    ${out}    (?m)^\\s*(\\d+)\\s+ethernet-input\\s+unknown vlan    1
    ${n} =    Evaluate    sum(int(x) for x in $m)
    RETURN    ${n}

Unknown VLAN Frames Should Reach
    [Arguments]    ${up}    ${expected}
    ${n} =    Unknown VLAN Frames    ${up}
    Should Be True    ${n} >= ${expected}    ${n} unknown VLAN frames on ${up}, wanted ${expected}

Enter The PF Phase
    [Documentation]    Every holder of a VF gone (up1's release, up2's
    ...    container), the X520 back on ixgbe with no VFs, then the node
    ...    unit with the PF's config, the device plugin's selector for
    ...    the PF, and up1 again.
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Save UP Pod Logs    vf
    Helm Should Succeed    uninstall    osvbng-up    -n    ${up-ns}    --wait    --timeout    120s
    Wait Until Keyword Succeeds    120s    2s    UP Pods Should Be Gone
    Run And Return Rc And Output    docker stop -t 15 ${up2}
    Host Should Succeed    ${hw} reset
    Host Should Succeed    ${hw} node ${CURDIR}/config/node/dpdk-ports-pf.conf
    # The reset gave the peer back; ens2f1 is still in blaster's namespace.
    Host Should Succeed    ${hw} patch
    Apply Device Plugin    ${CURDIR}/config/k3s/sriovdp-pf.yaml
    Install UP Release    ${CURDIR}/config/k3s/up-values.yaml
    # up1's uninstall can move the group to up2 just before up2 stops;
    # the PF phase has up1 alone. up2 is decommissioned from the access
    # side: out of the group, since the IPoE gate admits a subscriber
    # only while every member of its group has advertised IPoE (ADR
    # 0036 point 6, rule 10), and its access0 gone, since a circuit is
    # placed on every UP holding its port and up2's fault window would
    # otherwise end the sessions placed there.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Delete CP Config Should Succeed    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=up-lab-2]
    Delete CP Config Should Succeed    ${cp}    /user-planes/user-plane[name=up-lab-2]/ports/port[name=access0]

Deploy Hardware Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    # The X520 as osvbng-dut keeps it before anything, whatever a
    # cancelled run left behind, then the VF phase's node unit.
    Host Should Succeed    ${hw} reset
    Host Should Succeed    ${hw} node ${CURDIR}/config/node/dpdk-ports-vf.conf
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}
    Host Should Succeed    ${hw} access-in ${subscribers}
    Wait For The Node
    Import Images Into Node    osvbng-up:local
    Write Kubeconfig    ${k3s-addr}
    Kubectl Should Succeed    create    namespace    ${up-ns}
    Kubectl Should Succeed    label    namespace    ${up-ns}    pod-security.kubernetes.io/enforce\=privileged
    Kubectl Should Succeed    label    node    k3s    osvbng.veesix.net/user-plane\=up-lab-1
    Apply Device Plugin    ${CURDIR}/config/k3s/sriovdp-vf.yaml
    Install UP Release    ${CURDIR}/config/k3s/up-values.yaml

Destroy Hardware Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Save UP Pod Logs    end
    ${keep} =    Lab Is Kept
    # The pod's VPP holds the PF, in its double VLAN mode for the
    # circuits with two tags. Destroying the node kills it there, and
    # the 82599 keeps the mode through every reset: the next suite's
    # virtual functions would receive no frame with two tags. A pod
    # that is deleted ends its VPP through its main loop, which takes
    # the port out of the mode (ADR 0130 point 6).
    IF    not ${keep}    Run Keyword And Ignore Error    Kubectl Should Succeed    delete    namespace    ${up-ns}    --wait\=true    --timeout\=90s
    Destroy Topology    ${lab-file}    ${cp}    ${up2}
    # A kept lab keeps its VFs: the reset removes them under the UPs
    # that hold them and waits for VPP to let go.
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
    Harvest Coverage    23-hw-x520    ${cover-nodes}
