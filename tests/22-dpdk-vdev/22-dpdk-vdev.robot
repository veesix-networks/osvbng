# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The UP's DPDK path on DPDK's net_af_packet virtual device (ADR 0052
point 11, issue #342): both ports of the UP are DPDK ports over the
lab's veths, so every run exercises the dpdk plugin the image ships,
the block the driver renders, the hugepage pool at the dpdk stride,
the ports named by role and held down until named, a receive queue
per worker, the port's link from VPP's events, the device MTU from the
CP and a PPPoE subscriber forwarding 1500 byte packets through them. A
group on a port whose device refuses its virtual MAC is refused naming
the port (DPP-20): the PMD keeps one address. The vfio path and an
Intel VF's filters are the hardware suite's (#344).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy DPDK Lab
Suite Teardown      Destroy DPDK Lab

*** Variables ***
${lab-name}         osvbng-dpdk-vdev
${lab-file}         ${CURDIR}/22-dpdk-vdev.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Driver Renders The DPDK Block For The Vdevs
    [Documentation]    ADR 0052 point 7 (DPP-12, DPP-19, DPP-23 to
    ...    DPP-25): the dpdk plugin loads because DPDK ports are bound;
    ...    no PCI device is probed when none is named, so the host's
    ...    NICs stay the host's; the EAL has a prefix of its own, the
    ...    link is polled every 100 ms, the buffer pool is pinned to
    ...    the 2 MiB pages and nothing turns VLAN strip on.
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    FOR    ${want}    IN
    ...    plugin dpdk_plugin.so { enable }
    ...    no-pci
    ...    file-prefix osvbng-up1
    ...    link-state-poll-interval 0.1
    ...    dev default { num-rx-queues 1 }
    ...    vdev net_af_packet0,iface=eth1,qpairs=1
    ...    vdev net_af_packet1,iface=eth2,qpairs=1
    ...    buffers { buffers-per-numa 16384 page-size 2M }
        Should Contain    ${conf}    ${want}
    END
    Should Not Contain    ${conf}    strip
    Should Not Contain    ${conf}    uio-driver

The Ports Are Named By Role And Down Until Named
    [Documentation]    DPP-5, DPP-26, ADR 0052 point 5: VPP's hardware
    ...    interfaces are access0 and core0, renamed from the vdevs by
    ...    the kernel interfaces' MACs; no af_packet<n> or host-<if>
    ...    name remains, and both are held admin down until the CP
    ...    names them.
    ${hw} =    Execute VPP Command    ${up1}    show hardware-interfaces
    FOR    ${role}    IN    access0    core0
        Should Match Regexp    ${hw}    (?m)^${role}\\s    no hardware interface ${role}: ${hw}
        ${port} =    VPP Interface    ${up1}    ${role}
        Should Be Equal    ${port}[state]    down    ${role} forwards before the CP named it
    END
    Should Contain    ${hw}    AF_PACKET PMD
    Should Not Match Regexp    ${hw}    (?m)^(af_packet\\d|Ethernet\\d|host-eth)
    Log Line Present    ${up1}    dpdk vdev named by role    "port":"access0"

The Buffer Pool And The EAL Are On Hugepages
    [Documentation]    DPP-12, DPP-13, DPP-14: 16384 buffers at the 2496
    ...    byte stride are 20 pages of 2 MiB (the driver's arithmetic,
    ...    one more than without dpdk), and VPP never fell back to
    ...    normal pages; the dpdk plugin's mempool sits on that pool.
    ${physmem} =    Execute VPP Command    ${up1}    show physmem
    Should Contain    ${physmem}    arena 'buffers-numa-0' pages 20 subpage-size 2M
    ${fallbacks} =    Count Log Lines    ${up1}    falling back to non-hugepage
    Should Be Equal As Integers    ${fallbacks}    0
    ${pools} =    Execute VPP Command    ${up1}    show dpdk buffer
    Should Contain    ${pools}    vpp pool 0

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

The Named Ports Are Up At The CP's MTU
    [Documentation]    DPP-16, ADR 0052 point 4: access0 at 1600 from
    ...    the CP and core0 at the unset 1500, each on VPP's interface
    ...    and on the device, both ports up once named. VPP sizes the
    ...    device's frame as the MTU plus Ethernet and two tags (22)
    ...    and hands DPDK that less the PMD's own 18 byte overhead, so
    ...    the vdev's kernel interface (the PMD's mtu_set) reads the
    ...    MTU plus 4; before the entity it read the PMD's maximum.
    ${access} =    VPP Interface    ${up1}    access0
    Should Be Equal    ${access}[state]    up
    Should Be Equal    ${access}[mtu]    1600
    ${core} =    VPP Interface    ${up1}    core0
    Should Be Equal    ${core}[state]    up
    Should Be Equal    ${core}[mtu]    1500
    Max Frame Should Be    access0    1622
    Max Frame Should Be    core0    1522
    Kernel MTU Should Be    eth1    1604
    Kernel MTU Should Be    eth2    1504

The Port Links Come From VPP
    [Documentation]    DPP-18, ADR 0038 point 9: the member reports each
    ...    DPDK port's link as VPP's hardware link reads it.
    Wait For Port Link    ${cp}    up-lab-1    access0    up
    Wait For Port Link    ${cp}    up-lab-1    core0    up

Subscriber Comes Online And 1500 Byte Packets Forward Both Ways
    [Documentation]    A PPPoE session on the QinQ circuit over the DPDK
    ...    access port, its 1530 byte frames inside the 1600 MTU, both
    ...    directions of the 1500 byte stream verified by blaster.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Stream Flows Verified    ${subscribers}    2
    Wait For Traffic Flowing    ${subscribers}    1
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1
    Should Be Equal As Integers    ${flapped}    0
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A Link Loss Is Acted On Within The Poll
    [Documentation]    DPP-18, DPP-19 (TR-459 R-117): the access link's
    ...    far end goes down and the member logs and reports access0
    ...    down within VPP's 100 ms poll (plus the event's way to the
    ...    agent); it comes back up the same way.
    [Teardown]    Docker Exec    ${subscribers}    ip link set eth1 up
    ${downs} =    Count Log Lines    ${up1}    "msg":"port link"    "up":false
    ${t0} =    Set Link And Time    eth1    down
    Wait For New Port Link Line    false    ${downs}
    ${line} =    Last Log Line    ${up1}    "msg":"port link"    "up":false
    ${t1} =    Log Line Time    ${line}
    ${lag} =    Evaluate    ${t1} - ${t0}
    Log    access0 down acted on ${lag} s after the far end went down    console=yes
    Should Be True    ${lag} < 0.15    access0's loss took ${lag} s to act on
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    ${ups} =    Count Log Lines    ${up1}    "msg":"port link"    "up":true
    ${t0} =    Set Link And Time    eth1    up
    Wait For New Port Link Line    true    ${ups}
    ${line} =    Last Log Line    ${up1}    "msg":"port link"    "up":true
    ${t1} =    Log Line Time    ${line}
    ${lag} =    Evaluate    ${t1} - ${t0}
    Log    access0 up acted on ${lag} s after the far end came up    console=yes
    Should Be True    ${lag} < 0.15    access0's return took ${lag} s to act on
    Wait For Port Link    ${cp}    up-lab-1    access0    up

A Port With No Hardware Filter Holds The Group's Virtual MAC In Software
    [Documentation]    DPP-20, ADR 0052 point 10 as ADR 0150 amends it:
    ...    a DPDK port takes a group's virtual MAC as a hardware filter
    ...    entry, and net_af_packet keeps one address. Every circuit is
    ...    in a group (ADR 0149), so the port must hold the MAC all the
    ...    same: bng_srg makes it promiscuous and ethernet-input checks
    ...    the destination in software. The group is active, the port
    ...    is listed as filtering in software, VPP's log says so once,
    ...    and the subscriber above came online through it.
    ${groups} =    Execute VPP Command    ${up1}    show bng srg
    Should Match Regexp    ${groups}    srg-1\\s+\\S+\\s+active\\s+1\\s
    ${ports} =    Execute VPP Command    ${up1}    show bng srg ports
    Should Match Regexp    ${ports}    access0\\s+02:00:5e:00:01:01\\s+\\d+\\s+software
    ${log} =    Execute VPP Command    ${up1}    show log
    Should Contain    ${log}    access0 has no hardware filter for vmac 02:00:5e:00:01:01
    Should Contain    ${log}    the port is promiscuous and filters in software
    ${hw} =    Execute VPP Command    ${up1}    show hardware-interfaces access0
    Should Contain    ${hw}    promisc

A Port That Is Down Is Asked For Promiscuous Mode At Once
    [Documentation]    ADR 0150, osvbng-vpp patch 0037: a port made
    ...    promiscuous while it is down used to keep a flag and be
    ...    switched at its start, where nobody read the device's
    ...    answer, so a group activated on a port that was down could
    ...    come up believed to hold its virtual MAC in software on a
    ...    device that had refused. The device is asked when the mode
    ...    is set: with core0 down in VPP, the kernel interface under
    ...    it counts the request at once, and gives it back at once.
    Kernel Promiscuity Should Be    eth2    0
    Execute VPP Command    ${up1}    set interface state core0 down
    Execute VPP Command    ${up1}    set interface promiscuous on core0
    ${state} =    Execute VPP Command    ${up1}    show interface core0
    Should Match Regexp    ${state}    core0\\s+\\d+\\s+down
    Kernel Promiscuity Should Be    eth2    1
    Execute VPP Command    ${up1}    set interface promiscuous off core0
    Kernel Promiscuity Should Be    eth2    0
    Execute VPP Command    ${up1}    set interface state core0 up
    Kernel Promiscuity Should Be    eth2    0
    Wait For Port Link    ${cp}    up-lab-1    core0    up

Two Workers Each Poll A Queue Of Every Port
    [Documentation]    DPP-4, DPP-15, ADR 0052 point 7: two workers are
    ...    a dataplane restart (ADR 0048); the new VPP renders two
    ...    receive queues per port, attaches the vdevs again under
    ...    their roles, the driver names them as before, and VPP places
    ...    one queue of each port on each worker. The ports come back
    ...    up at the CP's MTU from the mirror.
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/launch-settings.json    dataplane-restart
    Wait For State Leaf    ${cp}    /user-planes/user-plane[name=up-lab-1]/state/pending-dataplane-restart    True
    Invoke Action    ${cp}    /user-planes/user-plane[name=up-lab-1]/restart-dataplane    {"acknowledge-disruption": true, "message": "two workers"}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    90s
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    vdev net_af_packet0,iface=eth1,qpairs=2
    Should Contain    ${conf}    dev default { num-rx-queues 2 }
    Wait For Audit Clean    ${cp}    up-lab-1
    ${placement} =    Execute VPP Command    ${up1}    show interface rx-placement
    Log    ${placement}
    FOR    ${role}    IN    access0    core0
        FOR    ${worker}    IN    vpp_wk_0    vpp_wk_1
            ${queues} =    Queues Of On    ${placement}    ${role}    ${worker}
            Should Be Equal As Integers    ${queues}    1    ${role} has ${queues} queues on ${worker}
        END
    END
    ${access} =    VPP Interface    ${up1}    access0
    Should Be Equal    ${access}[state]    up
    Should Be Equal    ${access}[mtu]    1600

A Handshake's Discovery Frames On One Worker Fit The Configured Burst
    [Documentation]    vbng #64: a subscriber's frames hash whole onto
    ...    one worker, so bng_punt gives every thread the configured
    ...    burst and divides only the rate. With a burst of 2 and three
    ...    threads a divided burst left each thread one packet and
    ...    policed the PADR that follows its PADI by milliseconds; the
    ...    PADI and the PADR now both pass and the session comes up
    ...    with nothing policed.
    Execute VPP Command    ${up1}    bng_punt policer protocol pppoe-disc rate 1 burst 2
    ${before} =    Punt Frames Policed    pppoe-disc
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    ${after} =    Punt Frames Policed    pppoe-disc
    Should Be Equal As Integers    ${after}    ${before}    discovery frames policed under a burst of 2
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    [Teardown]    Execute VPP Command    ${up1}    bng_punt policer protocol pppoe-disc rate 1000 burst 100

*** Keywords ***
Punt Frames Policed
    [Documentation]    bng_punt's policed count of one protocol, summed
    ...    over the threads as its stats show prints it.
    [Arguments]    ${protocol}
    ${out} =    Execute VPP Command    ${up1}    show bng_punt stats
    ${m} =    Get Regexp Matches    ${out}    (?m)^${protocol}\\s+\\d+\\s+\\d+\\s+(\\d+)    1
    Should Not Be Empty    ${m}    no ${protocol} row: ${out}
    RETURN    ${m}[0]

Max Frame Should Be
    [Arguments]    ${port}    ${bytes}
    ${hw} =    Execute VPP Command    ${up1}    show hardware-interfaces ${port}
    Should Contain    ${hw}    max-frame-size ${bytes}${SPACE}    ${port}: ${hw}

Kernel MTU Should Be
    [Arguments]    ${ifname}    ${mtu}
    ${out} =    Docker Exec Should Succeed    ${up1}    ip -o link show ${ifname}
    Should Contain    ${out}    mtu ${mtu}${SPACE}    ${ifname}: ${out}

Set Link And Time
    [Documentation]    Sets the subscriber end of a veth to the state
    ...    and returns the epoch time the command returned, after which
    ...    the UP's end has lost or regained its carrier.
    [Arguments]    ${ifname}    ${state}
    Docker Exec Should Succeed    ${subscribers}    ip link set ${ifname} ${state}
    ${t} =    Evaluate    time.time()    modules=time
    RETURN    ${t}

Wait For New Port Link Line
    [Arguments]    ${up}    ${previous}
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Port Link Lines Exceed    ${up}    ${previous}

Port Link Lines Exceed
    [Arguments]    ${up}    ${previous}
    ${n} =    Count Log Lines    ${up1}    "msg":"port link"    "up":${up}
    Should Be True    ${n} > ${previous}

Queues Of On
    [Documentation]    How many receive queues of a port "show interface
    ...    rx-placement" lists under a worker's thread.
    [Arguments]    ${placement}    ${port}    ${worker}
    ${n} =    Evaluate
    ...    sum(1 for block in __import__('re').split(r'(?m)^Thread ', $placement) if '(${worker})' in block.split('\\n')[0] for line in block.splitlines() if line.strip().startswith('${port} ') and 'queue' in line)
    RETURN    ${n}

Deploy DPDK Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy DPDK Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    22-dpdk-vdev    ${cover-nodes}

Kernel Promiscuity Should Be
    [Documentation]    The count the kernel keeps of who asked the
    ...    interface under a vdev port for promiscuous mode.
    [Arguments]    ${ifname}    ${count}
    ${link} =    Docker Exec Should Succeed    ${up1}    ip -d link show ${ifname}
    Should Contain    ${link}    promiscuity ${count}${SPACE}
