# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Layer-3 lab (testing-strategy layer 3), the M0 exit kept green: one
IPoE subscriber comes online against the CUPS pair. The discover punts
to the CP with circuit identity, the CP answers OFFER and ACK over
CPRi inject, asserts the IpoeSession entity, and the driver programs
the subscriber adjacency and host route into VPP. bngblaster holds the
network side behind an FRR core router the UP peers with (ADR 0038),
so session traffic is verified in both directions through the UP by
routing. Configuration arrives over gNMI (ADR 0019), as an operator's
would. The osvbng descendant of v0's 03-ipoe-local and 01-smoke.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Punt Lab
Suite Teardown      Destroy Punt Lab

*** Variables ***
${lab-name}         osvbng-ipoe-punt
${lab-file}         ${CURDIR}/01-ipoe-punt.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${session-count}    1

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

No Read The User Plane Makes Holds A Worker
    [Documentation]    CLAUDE.md rule 16: every message the driver reads
    ...    with (internal/dataplane/vpp/testdata/reads.txt, which a unit
    ...    test holds to the code) is marked in the running VPP to be
    ...    answered beside the workers. A plugin this lab does not load
    ...    has no messages; the rest are most of them.
    ${reads} =    Get File    ${CURDIR}/../../internal/dataplane/vpp/testdata/reads.txt
    ${table} =    Execute VPP Command    ${up1}    show api message-table verbose
    ${safe} =    Evaluate    {p[1]: p[-1] for p in (l.split() for l in $table.splitlines()) if len(p) == 4}
    ${there} =    Evaluate    [r for r in $reads.split() if r in $safe]
    ${n} =    Get Length    ${there}
    Should Be True    ${n} >= 30    only ${n} of the reads are in the message table: ${table}
    ${hold} =    Evaluate    [r for r, s in $safe.items() if r in $reads.split() and s != '1']
    Should Be Empty    ${hold}    these reads stop every worker while VPP answers: ${hold}

VPP Runs Inside The Cpuset With The Agent And FRR On Its Main Core
    [Documentation]    HLM-13, HLM-25 (ADR 0050 point 8): the UP's
    ...    cpuset is three CPUs without CPU 0. The rendered `cpu {
    ...    relative main-core 0 }` puts VPP's main thread on the
    ...    set's first CPU, where an absolute main-core 0 aborted;
    ...    FRR's daemons may run on that CPU alone, never on a core a worker
    ...    polls. This VPP has no workers, so the agent that launched
    ...    it over the whole set runs on the two CPUs it leaves spare,
    ...    at its own priority (ADR 0102).
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    cpu { relative main-core 0 }
    # The set is 2,12,14 on a host that has those CPUs and 1,2,3 on
    # a smaller one (common.robot, Lab Cpuset).
    ${set} =    Lab Cpuset
    ${cpu} =    Split String    ${set}    ,
    ${main} =    VPP Thread CPU    ${up1}    vpp_main
    Should Be Equal    ${main}    ${cpu}[0]
    FOR    ${process}    IN    zebra    bgpd    ospfd    watchfrr
        ${cpus} =    Process CPUs    ${up1}    ${process}
        Should Be Equal    ${cpus}    ${cpu}[0]    ${process} may run on ${cpus}
    END
    Wait Until Keyword Succeeds    30s    2s    Agent Threads Should Run On    ${up1}    ${cpu}[1],${cpu}[2]    0
    Log Line Present    ${up1}    vpp launch settings    "cpus":"${set}"

The Buffer Pool Is On The Requested Hugepages
    [Documentation]    HLM-14, HLM-15 (ADR 0050 point 9): with
    ...    hugepage-size 2M the buffer pool takes 2 MiB pages on this
    ...    host whose default huge size is 1 GiB, never VPP's silent
    ...    fallback to normal pages; the default 16384 buffers fit the
    ...    256 MiB budget, so the launch was not refused.
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    # half the machine's memory up to 4 GB; one of the lab's has more
    Should Contain    ${conf}    memory { main-heap-size 4096M default-hugepage-size 2M }
    ${physmem} =    Execute VPP Command    ${up1}    show physmem
    # 19 pages is the driver's budget arithmetic (bufferPoolBytes).
    Should Contain    ${physmem}    arena 'buffers-numa-0' pages 19 subpage-size 2M
    ${fallbacks} =    Count Log Lines    ${up1}    falling back to non-hugepage
    Should Be Equal As Integers    ${fallbacks}    0

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The One-Member Group Advertises The Pool
    [Documentation]    RT-18 (4.4.11): a lone UP's pool rides a
    ...    one-member group, state Active, and reaches the core by iBGP
    ...    with the active policy; the UP learns the blaster's network
    ...    by OSPF into its VPP table (ADR 0038 points 7 and 13).
    Wait For OSPF Full Neighbors On Core    ${core}    1
    Wait For Core BGP Peer Established    ${core}    10.254.0.1
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    10.1.1.0/24    10.100.1.1
    Core Path From Should Have Local Preference    ${core}    10.1.1.0/24    10.254.0.1    200
    Wait Until Keyword Succeeds    30s    1s
    ...    UP FIB Should Contain    ${up1}    10.100.0.0/24
    FRR Reload Delta Should Be Empty    ${up1}

Attachment Circuit Converges
    [Documentation]    The circuit must be programmed before blaster
    ...    talks, or early discovers die on the not-enabled gate.
    Wait For Audit Clean    ${cp}    up-lab-1

The Named Ports Forward And An Unnamed Bound Port Stays Down
    [Documentation]    DPP-26, ADR 0052 point 5: the node binds eth3 to
    ...    spare0 and no configuration names it, so the driver holds
    ...    its interface admin down; access0 and core0, named by the
    ...    CP's DataplanePorts, are up at the unset 1500 (DPP-16).
    ${spare} =    VPP Interface    ${up1}    host-eth3
    Should Be Equal    ${spare}[state]    down    an unnamed bound port forwards
    FOR    ${name}    IN    host-eth1    host-eth2
        ${port} =    VPP Interface    ${up1}    ${name}
        Should Be Equal    ${port}[state]    up    the named port ${name} is down
        Should Be Equal    ${port}[mtu]    1500    the named port ${name} is not at the unset 1500
    END

A Port The Node Has No Device For Is Refused By Name
    [Documentation]    DPP-1, ADR 0052 point 5: a port the CP names on
    ...    up-lab-1 that the node binds to nothing is refused by name,
    ...    the refusal the CP logs from the entity status; deleting it
    ...    leaves the UP converged.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/port-access9.json
    Wait For Log Line    ${cp}    "msg":"entity status"    30s    no device is bound to \\"access9\\" on this node
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Delete CP Config Should Succeed    ${cp}    /user-planes/user-plane[name=up-lab-1]/ports/port[name=access9]
    Wait For New Audit Clean    ${cp}    ${audits}

Subscriber Comes Online End To End
    [Documentation]    Dual stack since #203: one session with its IPv4
    ...    address, its IA_NA and its IA_PD (ADR 0040 point 2).
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}

The Sessions Are Listed Over gNMI
    [Documentation]    The show-path checklist's model read of "show
    ...    bng_ipoe sessions" (ADR 0044 point 11; OS-28, OS-40; v0
    ...    tests/sessions.robot's read): every blaster session is one
    ...    entry of the subscribers tree, ESTABLISHED, admitted by IPoE
    ...    on its circuit in the group with up-lab-1 forwarding it, with
    ...    its IPv4 address, its IA_NA and IA_PD arms (OS-29) and its
    ...    DHCPv4 evidence; the VPP read above stays as the one dataplane
    ...    case of the suite.
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    FOR    ${id}    IN    @{ids}
        ${state} =    Subscriber State    ${cp}    ${id}
        Should Be Equal    ${state}[status]    ESTABLISHED
        Should End With    ${state}[access-protocol]    IPOE
        Should Be Equal    ${state}[resilience-group]    srg-1
        Should Be Equal    ${state}[forwarding-member]    up-lab-1
        Should Start With    ${state}[ipv4-address]    10.1.1.
        Should Not Be Empty    ${state}[mac-address]
        ${lease6} =    Subscriber Block    ${state}    ipv6-lease
        Should Start With    ${lease6}[ia-na][address]    2001:db8:2:
        Should Be Equal    ${lease6}[ia-na][status]    BOUND
        Should Contain    ${lease6}[ia-pd][address]    /56
        Should Be Equal    ${lease6}[ia-pd][status]    BOUND
        ${lease4} =    Subscriber Block    ${state}    ipv4-lease
        Should Be Equal    ${lease4}[status]    BOUND
        Should Be Equal    ${lease4}[address]    ${state}[ipv4-address]
        ${dhcpv4} =    Subscriber Block    ${state}    dhcpv4
        Should Not Be Empty    ${dhcpv4}[profile]
        ${accounting} =    Subscriber Block    ${state}    accounting
        Should Be Equal    ${accounting}[state]    NONE
    END

The CLI Lists The Sessions
    [Documentation]    OS-37 (ADR 0044 point 10): the product's CLI in
    ...    the CP image prints the subscribers view as one row per entry
    ...    of the tree gnmic reads, the same ids, status, forwarding
    ...    member and addresses; nothing is computed in the client.
    ${rows} =    CLI Table    ${cp}    subscribers
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${rows}    ${session-count}
    FOR    ${row}    IN    @{rows}
        List Should Contain Value    ${ids}    ${row}[id]
        ${state} =    Subscriber State    ${cp}    ${row}[id]
        Should Be Equal    ${row}[status]    ${state}[status]
        Should Be Equal    ${row}[access-protocol]    IPOE
        Should Be Equal    ${row}[forwarding-member]    ${state}[forwarding-member]
        Should Be Equal    ${row}[ipv4-address]    ${state}[ipv4-address]
        Should Be Equal    ${row}[mac-address]    ${state}[mac-address]
    END

Discover Was Punted With Circuit Identity
    ${punts} =    Count Log Lines    ${cp}    "ac":"ac-1"
    Should Be True    ${punts} >= 1    no discover reached the CP as an ac-1 punt

Handshake Completed With An ACK
    ${acks} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5
    Should Be True    ${acks} >= 1    no ACK sent

Session Programmed At The UP
    ${applies} =    Count Log Lines    ${up1}    "type":"ipoe_session"
    Should Be True    ${applies} >= 1    session never programmed at the UP
    ${sessions} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Contain    ${sessions}    10.1.1.    no subscriber session in bng_ipoe
    ${fib} =    Execute VPP Command    ${up1}    show ip fib 10.1.1.10/32
    Should Contain    ${fib}    bng-ipoe-session    the subscriber host route does not resolve to bng_ipoe's DPO

A Full-Size Packet Crosses The QinQ Circuit Both Ways
    [Documentation]    ADR 0052 point 4 as amended 2026-12-13: the
    ...    port's mtu is its circuits' L3 MTU, so a 1500 byte packet
    ...    of the QinQ subscriber crosses access0 at the unset 1500,
    ...    eight bytes of tags above it. The kernel interface under the
    ...    af_packet port is sized to 1508; at 1500, af_packet's send
    ...    dropped the downstream frame, so pings passed and downloads
    ...    stalled.
    ${mtu} =    Docker Exec Should Succeed    ${up1}    cat /sys/class/net/eth1/mtu
    Should Be Equal    ${mtu.strip()}    1508    access0's kernel interface
    Wait For Stream Flows Verified    ${subscribers}    2

Session Traffic Forwards Both Ways
    [Documentation]    The M0 forwarding assertion: access to core and
    ...    back through the UP, all six flows (IPv4, the IA_NA address
    ...    and the delegated prefix, each both ways) verified by
    ...    blaster's own receive side; the core routes the v6 pools by
    ...    the ipv6 unicast family (ADR 0042 point 4).
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=6

A Repeated Punt Enable Is Undone By One Disable
    [Documentation]    ADR 0047: bng_punt's enable is idempotent, so
    ...    the DHCPv4 broadcast route an interface's enable holds in its
    ...    table leaves with that interface's one disable however often
    ...    the enable was repeated. Two loopbacks in private tables keep
    ...    the case off the subscriber's circuit.
    [Teardown]    Remove Punt Probes
    ${a} =    Punt Probe In Table    4242
    Execute VPP Command    ${up1}    bng_punt enable ${a} protocol dhcpv4
    Execute VPP Command    ${up1}    bng_punt enable ${a} protocol dhcpv4
    Broadcast Route Should Be In Table    4242
    Execute VPP Command    ${up1}    bng_punt disable ${a} protocol dhcpv4
    Broadcast Route Should Not Be In Table    4242

A Stray Punt Disable Leaves Another Interface's Route
    [Documentation]    ADR 0047: a disable on an interface that never
    ...    enabled the punt changes nothing, so it cannot take the
    ...    broadcast route another interface in the same table holds.
    [Teardown]    Remove Punt Probes
    ${a} =    Punt Probe In Table    4243
    ${b} =    Punt Probe In Table    4243
    Execute VPP Command    ${up1}    bng_punt enable ${a} protocol dhcpv4
    Execute VPP Command    ${up1}    bng_punt disable ${b} protocol dhcpv4
    Broadcast Route Should Be In Table    4243
    Execute VPP Command    ${up1}    bng_punt disable ${a} protocol dhcpv4
    Broadcast Route Should Not Be In Table    4243

A Port MTU Change Applies Live To The Port And Its Mirror
    [Documentation]    DPP-16, ADR 0052 point 4: core0's mtu leaf set to
    ...    1400 is hitless; the port's VPP interface takes it and
    ...    linux-cp copies it to the uplink's mirror tap, where FRR
    ...    reads it. Clearing the leaf returns both to the unset 1500
    ...    and the OSPF adjacency on the port stays full.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/port-core0-mtu-1400.json
    Wait Until Keyword Succeeds    30s    1s    Port And Mirror MTU Should Be    1400
    Delete CP Config Should Succeed    ${cp}    /user-planes/user-plane[name=up-lab-1]/ports/port[name=core0]/config/mtu
    Wait Until Keyword Succeeds    30s    1s    Port And Mirror MTU Should Be    1500
    Wait For OSPF Full Neighbors On Core    ${core}    1

A Circuit Retuned On Its Grouped Port Stays In Its Group
    [Documentation]    #1060: ac-1's inner tag goes from 7 to 8, which
    ...    is a new sub-interface, and VPP gives it the index the old
    ...    one had. bng_srg dropped the old one from the group when it
    ...    was deleted, so the group is told of the new one or nobody
    ...    answers its subscribers' ARP: a subscriber on the new tags
    ...    comes online, its six flows forward (the gateway's MAC came
    ...    from the group's ARP reply) and the group holds the circuit.
    ...    The circuit is put back as the suite found it.
    ${before} =    Group Row Field    4
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/circuit-ac-1-inner-8.json    entity-disruptive
    Docker Exec Should Succeed    ${subscribers}    sed "s/\\\\(inner-vlan-m[a-z]*.: \\\\)7/\\\\18/" /config/config.json > /tmp/config-retuned.json
    Start BNG Blaster In Background    ${subscribers}    /tmp/config-retuned.json
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=6
    ${circuits} =    Group Row Field    2
    Should Be Equal As Integers    ${circuits}    1    the group holds ${circuits} circuits after the retune
    ${after} =    Group Row Field    4
    Should Be True    ${after} > ${before}    the group answered no ARP on the retuned circuit (${before} before, ${after} after)
    Stop BNG Blaster    ${subscribers}
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/circuit-ac-1-inner-7.json    entity-disruptive
    Wait For Audit Clean    ${cp}    up-lab-1

A Resynchronization With The Kernel Drops A Path The Kernel Dropped
    [Documentation]    osvbng #1034: a multipath kernel route loses a
    ...    next hop while VPP's netlink listener overflows, so no
    ...    notification says so and only linux-cp's reading of the
    ...    kernel again can. The dump names the route without
    ...    NLM_F_REPLACE; its paths were added to the entry VPP held,
    ...    and the path the kernel had dropped stayed and went on
    ...    forwarding (osvbng-vpp patch 0036). The entry now has the
    ...    kernel's one next hop. Two kernel routes for the prefix
    ...    with different metrics are one entry with two paths, and
    ...    both are there after a second resynchronization.
    ${prefix} =    Set Variable    198.51.100.0/24
    Docker Exec Should Succeed    ${up1}    ip -n dataplane route add ${prefix} proto static nexthop via 10.100.1.2 dev ci-core0 nexthop via 10.100.1.3 dev ci-core0
    Wait Until Keyword Succeeds    10s    0.5s    Route Next Hops Should Be    ${prefix}    10.100.1.2    10.100.1.3
    ${syncs} =    Route Synchronizations
    VPP Misses    route replace ${prefix} proto static via 10.100.1.2 dev ci-core0
    Wait Until Keyword Succeeds    30s    0.5s    Route Synchronizations Should Exceed    ${syncs}
    Route Next Hops Should Be    ${prefix}    10.100.1.2
    Docker Exec Should Succeed    ${up1}    ip -n dataplane route add ${prefix} proto static metric 20 via 10.100.1.3 dev ci-core0
    Wait Until Keyword Succeeds    10s    0.5s    Route Next Hops Should Be    ${prefix}    10.100.1.2    10.100.1.3
    ${syncs} =    Route Synchronizations
    VPP Misses    route add 198.51.101.0/24 proto static via 10.100.1.2 dev ci-core0
    Wait Until Keyword Succeeds    30s    0.5s    Route Synchronizations Should Exceed    ${syncs}
    Route Next Hops Should Be    ${prefix}    10.100.1.2    10.100.1.3
    Route Next Hops Should Be    198.51.101.0/24    10.100.1.2
    [Teardown]    Docker Exec    ${up1}    ip -n dataplane route flush proto static

*** Keywords ***
VPP Misses
    [Documentation]    A change to a kernel route that VPP's listener
    ...    never hears of: VPP held still while it is made and until
    ...    the kernel has dropped a message at a netlink socket of the
    ...    dataplane's namespace (tests/lib/lcp-miss.sh).
    [Arguments]    ${change}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo ${CURDIR}/../lib/lcp-miss.sh ${up1} ${change} 2>&1
    Should Be Equal As Integers    ${rc}    0    ${out}

Route Synchronizations
    [Documentation]    How many times linux-cp has finished reading the
    ...    kernel's IPv4 routes again, from VPP's log.
    ${log} =    Execute VPP Command    ${up1}    show log
    ${ends} =    Get Regexp Matches    ${log}    End synchronization of ipv4 routes in table 0
    RETURN    ${{ len($ends) }}

Route Synchronizations Should Exceed
    [Arguments]    ${before}
    ${now} =    Route Synchronizations
    Should Be True    ${now} > ${before}    linux-cp has not read the kernel's routes again

Route Next Hops Should Be
    [Documentation]    The next hops of the paths VPP's FIB entry for a
    ...    prefix holds, exactly.
    [Arguments]    ${prefix}    @{expected}
    ${fib} =    Execute VPP Command    ${up1}    show ip fib ${prefix}
    ${paths} =    Get Regexp Matches    ${fib}    path:\\[\\d+\\][^\\n]*\\n\\s+\\[@\\d+\\]: (?:ipv4|arp-ipv4:) via (\\S+)    1
    ${have} =    Evaluate    sorted(set($paths))
    ${want} =    Evaluate    sorted($expected)
    Should Be Equal    ${have}    ${want}    the paths of ${prefix}: ${fib}

Group Row Field
    [Documentation]    One column of srg-1's row in "show bng srg",
    ...    counted from the state at 1: 2 is the circuits the group
    ...    holds, 4 the ARP requests it has answered.
    [Arguments]    ${column}
    ${out} =    Execute VPP Command    ${up1}    show bng srg
    ${row} =    Get Regexp Matches    ${out}    srg-1\\s+\\S+\\s+(.*)    1
    Should Not Be Empty    ${row}    no group srg-1 in bng_srg: ${out}
    ${fields} =    Split String    ${row}[0]
    RETURN    ${fields}[${{int($column) - 1}}]

Port And Mirror MTU Should Be
    [Arguments]    ${mtu}
    ${port} =    VPP Interface    ${up1}    host-eth2
    Should Be Equal    ${port}[mtu]    ${mtu}    core0's VPP interface
    ${tap} =    Mirror MTU    ${up1}    ci-core0
    Should Be Equal    ${tap}    ${mtu}    ci-core0's mirror tap

Punt Probe In Table
    [Documentation]    A loopback bound to a private IPv4 table, made
    ...    for a punt reference case and removed by Remove Punt Probes.
    [Arguments]    ${table}
    Execute VPP Command    ${up1}    ip table add ${table}
    ${name} =    Execute VPP Command    ${up1}    create loopback interface
    ${name} =    Strip String    ${name}
    Should Match Regexp    ${name}    ^loop\\d+$
    Execute VPP Command    ${up1}    set interface ip table ${name} ${table}
    Append To List    ${punt-probes}    ${name}
    RETURN    ${name}

Remove Punt Probes
    FOR    ${name}    IN    @{punt-probes}
        Execute VPP Command    ${up1}    bng_punt disable ${name} protocol dhcpv4
        Execute VPP Command    ${up1}    delete loopback interface intfc ${name}
    END
    Set Suite Variable    @{punt-probes}    @{EMPTY}

Broadcast Route Should Be In Table
    [Documentation]    VPP keeps a drop entry for 255.255.255.255/32 in
    ...    every table; the punt's receive route is the bng-punt source
    ...    on it.
    [Arguments]    ${table}
    ${fib} =    Execute VPP Command    ${up1}    show ip fib table ${table} 255.255.255.255/32
    Should Contain    ${fib}    bng-punt refs:    no broadcast receive route in table ${table}

Broadcast Route Should Not Be In Table
    [Arguments]    ${table}
    ${fib} =    Execute VPP Command    ${up1}    show ip fib table ${table} 255.255.255.255/32
    Should Not Contain    ${fib}    bng-punt refs:    the broadcast route outlived every enable in table ${table}

Deploy Punt Lab
    Set Suite Variable    @{punt-probes}    @{EMPTY}
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Punt Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    01-ipoe-punt    ${cover-nodes}
