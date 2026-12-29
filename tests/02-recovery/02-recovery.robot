# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The ADR 0022 recovery matrix on the layer-3 IPoE lab (phase 1 step 1b
exit, research/up-intended-state.md UPS-20, ADR 0026 state epochs and
fault windows). Each case deploys the 01 topology fresh, brings one
subscriber online with bngblaster session traffic flowing, then kills
one process or wipes one store while the flows are watched.

"Never pauses" is the report's violated-flows counters staying at 0;
"resumes" is every flow verified by a fresh blaster run after the
event. The last case restarts the CP mid-admission with the scripted
client (dhcpclient.robot) instead of blaster. Coverage counters
accumulate across the cases' deploys and are harvested once at the
end.

The 01 topology's core is an FRR router the UP peers with (ADR 0038);
the VPP-kill cases assert ADR 0038 point 10: the routing stack is not
restarted on a dataplane epoch, the mirror pairs return with the new
VPP life, OSPF re-forms, the core's routes are back in the UP's VPP
table and the pool is back at the core.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../dhcpclient.robot
Resource            ../frr.robot
Resource            ../gnmi.robot

Suite Setup         Reset Coverage    ${cover-nodes}
Suite Teardown      Harvest Coverage    02-recovery    ${cover-nodes}
Test Setup          Deploy And Bring Subscriber Online
Test Teardown       Destroy Topology    ${lab-file}    ${cp}    ${up1}

*** Variables ***
${lab-name}         osvbng-ipoe-punt
${lab-file}         ${CURDIR}/../01-ipoe-punt/01-ipoe-punt.clab.yml
${config}           ${CURDIR}/../01-ipoe-punt/config/cp/config.json
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${redis}            clab-${lab-name}-redis
${cover-nodes}      cp up1
${session-count}    1
${pool}             10.1.1.0/24
${blaster-net}      10.100.0.0/24
${blaster-net6}     2001:db8:ffff::/64
${pool6}            2001:db8:2::/64
${uplink6-up1}      2001:db8:ffff:1::1
# The subscriber is dual stack since #203: six flows per session, and
# every recovery brings both families back.
${flows}            6
# The scripted client's device and MAC on the 01 topology's circuit.
${iface}            eth1.100.7
${mac}              02:00:00:00:07:01

*** Test Cases ***
CP Kill
    [Documentation]    CP container restarted: traffic never pauses,
    ...    the CP replays its journal and configuration, re-associates,
    ...    audits clean, and the subscriber's lease comes back from
    ...    the journal's lease record, not from the session entity
    ...    (ADR 0031, DH4-27, RS-3).
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    ${restores} =    Count Log Lines    ${cp}    "msg":"leases restored","count":1
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"leases restored","count":1    ${restores}    60s
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    Sleep    5s    five seconds of traffic after the recovery, which the report then answers for
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}

The Tree Is Rebuilt After A CP Kill
    [Documentation]    OS-21, OS-24, OS-25: the operational state is
    ...    nothing stored. Before the kill the tree reads converged
    ...    with every component at the running generation and the UP
    ...    associated at that generation with a clean audit; after the
    ...    restart the same leaves read the same from the drivers' runs
    ...    and the UP's first reports, through gnmic (ADR 0044).
    [Setup]    Deploy And Converge
    Wait For State Leaf    ${cp}    /system/state/converged    True
    ${gen} =    Component Applied Generation    ${cp}    access
    Every Component Should Report    ${cp}    ${gen}
    ${up} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/state
    State Leaf Should Be    ${cp}    ${up}/associated    True
    Wait Until Keyword Succeeds    30s    1s    UP Should Be Converged    ${cp}    up-lab-1
    State Leaf Should Be    ${cp}    ${up}/dataplane    vpp
    State Leaf Should Be    ${cp}    ${up}/pending-dataplane-restart    False
    ${access0} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/ports/port[name=access0]/state/link-up
    State Leaf Should Be    ${cp}    ${access0}    True
    Wait For State Leaf    ${cp}    ${up}/last-audit-clean    True
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Restart CP    ${cp}
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    Wait For State Leaf    ${cp}    /system/state/converged    True
    Every Component Should Report    ${cp}    ${gen}
    Wait For State Leaf    ${cp}    ${up}/associated    True
    Wait Until Keyword Succeeds    30s    1s    UP Should Be Converged    ${cp}    up-lab-1
    Wait For State Leaf    ${cp}    ${up}/last-audit-clean    True
    State Leaf Should Be    ${cp}    ${access0}    True

Redis Outage
    [Documentation]    Redis stopped: the subscriber's release and its
    ...    next admission are refused and counted, nothing else is
    ...    answered (ADR 0016: no admissions and no endings without the
    ...    shard's lock), the session stays programmed and its flows
    ...    verified; Redis back: the subscriber comes online again on
    ...    its own retry and the flows verify (ADR 0031 point 3).
    ${refusals} =    Count Log Lines    ${cp}    "msg":"dhcpv4 frame refused"
    Stop Redis    ${redis}
    Stop BNG Blaster    ${subscribers}
    Wait For New Log Line    ${cp}    "msg":"dhcpv4 frame refused"    ${refusals}    30s
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Sessions In VPP Should Be    ${up1}    ${session-count}
    Start BNG Blaster In Background    ${subscribers}
    Sleep    3s    three seconds in which no session may establish
    Sessions Established Should Be    ${subscribers}    0
    Start Redis    ${redis}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}

Agent Kill
    [Documentation]    osvbng-up killed: VPP keeps its PID, the new agent
    ...    adopts the dataplane with nothing created and re-applies
    ...    its mirror, traffic never pauses.
    ${pid} =    VPP PID    ${up1}
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted"
    Kill Agent    ${up1}
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted"    ${adoptions}    30s
    ${line} =    Last Log Line    ${up1}    "msg":"dataplane adopted"
    Should Contain    ${line}    "ports_created":0,"circuits":1    dataplane not adopted as is: ${line}
    Wait For Log Line    ${up1}    dataplane adopted, mirror re-applied    10s
    ${new} =    VPP PID    ${up1}
    Should Be Equal    ${new}    ${pid}    VPP restarted across the agent kill
    Sleep    5s    five seconds of traffic after the recovery, which the report then answers for
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}

VPP Kill With The CP Up
    [Documentation]    VPP killed: relaunched by the driver, the session
    ...    reprogrammed from the mirror, the CP audits clean, the core's
    ...    routes are back in the UP's table and the pool back at the
    ...    core with FRR untouched (ADR 0038 point 10), traffic resumes.
    ${pid} =    VPP PID    ${up1}
    ${frr} =    FRR Daemon PIDs    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Log Line    ${up1}    dataplane epoch started, reprogrammed from mirror    10s
    ${new} =    VPP PID    ${up1}
    Should Not Be Equal    ${new}    ${pid}    VPP pid unchanged
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For New Audit Clean    ${cp}    ${audits}
    Routing Recovers Without An FRR Restart    ${frr}
    Traffic Resumes After Recovery

A Full Shared Memory Never Ends VPP Or Keeps It Down
    [Documentation]    osvbng #865: every page of shared memory VPP writes
    ...    is taken at its start, the punt region's and its API's, so a
    ...    message that reaches a new one never asks the filesystem for
    ...    it. With /dev/shm filled to the last page under a running VPP
    ...    a subscriber still logs out and in and the process is the
    ...    same. A VPP that ends then leaves the room its next life
    ...    needs, and that one starts and forwards with nothing cleared.
    ...    That VPP had not run for two minutes, so its links went down
    ...    with it (ADR 0120) and routing re-forms before the flows are
    ...    asked for.
    Shared Memory File Is Held    ${up1}    /dev/shm/osvbng-punt
    Shared Memory File Is Held    ${up1}    /dev/shm/vpe-api
    ${pid} =    VPP PID    ${up1}
    Docker Exec    ${up1}    dd if=/dev/zero of=/dev/shm/filler bs=4k
    ${rc}    ${free} =    Docker Exec    ${up1}    df --output=avail /dev/shm | tail -1
    Should Be Equal As Integers    ${free}    0    /dev/shm is not full
    Stop BNG Blaster    ${subscribers}
    Wait For Sessions Gone From VPP    ${up1}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    ${same} =    VPP PID    ${up1}
    Should Be Equal    ${same}    ${pid}    VPP restarted under a full /dev/shm
    ${frr} =    FRR Daemon PIDs    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Docker Exec Should Succeed    ${up1}    test -s /dev/shm/filler
    Routing Recovers Without An FRR Restart    ${frr}
    Traffic Resumes After Recovery

A VPP Kill Keeps The Port's MAC For A Neighbour That Does Not Re-Resolve
    [Documentation]    vbng #608, ADR 0052's amendment of 2026-12-06: a
    ...    port on a kernel interface carries that interface's own MAC,
    ...    the same in every VPP life. The core's IPv6 neighbour entries
    ...    for the UP are made permanent, as a static entry or a
    ...    neighbour that resolves once would hold them; VPP is killed
    ...    and the downstream flows return through those entries. The
    ...    core's IPv4 entry is zebra's own, which replaces a pin at the
    ...    kill, so that one is read before and after. The kernel's own
    ...    stack is off the interface: no IPv6 address of its own and
    ...    every received frame dropped before it.
    ${mac} =    Docker Exec Should Succeed    ${up1}    cat /sys/class/net/eth2/address
    ${arp} =    Docker Exec Should Succeed    ${core}    ip -4 neigh show 10.100.1.1 dev eth1
    Should Contain    ${arp}    lladdr ${mac}    the core does not hold the UP at its kernel interface's MAC
    Docker Exec Should Succeed    ${core}
    ...    ip -6 neigh show dev eth1 | while read a l m rest; do [ "$l" = lladdr ] && ip neigh del $a dev eth1 && ip neigh add $a lladdr $m dev eth1 nud permanent protocol static; done; true
    ${pinned} =    Docker Exec Should Succeed    ${core}    ip -6 neigh show dev eth1 nud permanent
    Should Not Be Empty    ${pinned}    the core holds no IPv6 neighbour on the link to pin
    ${lines} =    Get Line Count    ${pinned}
    Should Contain X Times    ${pinned}    lladdr ${mac}    ${lines}    a neighbour of the core's on that link is not the port: ${pinned}
    ${own6} =    Docker Exec Should Succeed    ${up1}    ip -6 addr show dev eth2
    Should Be Empty    ${own6}    the kernel holds an IPv6 address on the port's interface
    ${filter} =    Docker Exec Should Succeed    ${up1}    tc filter show dev eth2 ingress
    Should Contain    ${filter}    gact action drop    the kernel's stack still receives on the port's interface
    ${frr} =    FRR Daemon PIDs    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For New Audit Clean    ${cp}    ${audits}
    Routing Recovers Without An FRR Restart    ${frr}
    Traffic Resumes After Recovery
    ${after} =    Docker Exec Should Succeed    ${core}    ip -6 neigh show dev eth1 nud permanent
    Should Be Equal    ${after}    ${pinned}    the core's permanent entries changed
    ${arp} =    Docker Exec Should Succeed    ${core}    ip -4 neigh show 10.100.1.1 dev eth1
    Should Contain    ${arp}    lladdr ${mac}    the port's MAC changed with the VPP life

VPP Kill With The CP Down
    [Documentation]    CP stopped, then VPP killed: the session is back
    ...    in VPP from the mirror with no CP, and so are the core's
    ...    routes and the pool's advertisement (ADR 0038 point 10, ADR
    ...    0003: the UP keeps serving without the CP); the CP returns
    ...    and audits clean.
    ${frr} =    FRR Daemon PIDs    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Stop CP    ${cp}
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Routing Recovers Without An FRR Restart    ${frr}
    Start CP    ${cp}
    Wait For New Audit Clean    ${cp}    ${audits}
    Traffic Resumes After Recovery

CP State Loss
    [Documentation]    ADR 0026, R-173: the CP's journal is wiped and
    ...    its configuration kept (a PVC lost, the custom resource
    ...    not). The new state epoch makes the UP delete its sessions
    ...    and its group and keep its circuits (ADR 0046 point 3,
    ...    RSV-2): the pool is withdrawn from the core, the sync
    ...    re-creates the group at once and the core receives the pool
    ...    again, which only a withdrawal in between makes a new path.
    ...    The subscriber re-establishes.
    # A second's gap so the path the setup converged on is older.
    Sleep    1s    a second's gap, as the comment above has it
    ${lost} =    Get Time    epoch
    Stop CP    ${cp}
    Wipe CP Journal
    Start CP    ${cp}
    Wait For Log Line    ${up1}    cp state lost, sessions deleted    60s
    Wait For Log Line    ${up1}    srgs deleted, prefixes withdrawn    10s    cp state lost
    Wait For Sessions Gone From VPP    ${up1}
    Circuit Should Exist In VPP    ${up1}
    Pool Re-advertised Since    ${lost}
    Subscriber Re-establishes

CP Fault Window
    [Documentation]    ADR 0026, R-173 and R-174: a CP away longer than
    ...    the fault window (20 s here) makes the UP delete its
    ...    sessions and its group (ADR 0046 point 3, RSV-2), so the
    ...    pool is gone from the core while the UP holds no group; the
    ...    CP, back after the same silence, drops the sessions from
    ...    its journal too, so the sync agrees, and the sync's group
    ...    brings the pool back. The window is this case's own: every
    ...    other case and suite runs with the product's 15 minutes,
    ...    so none of them races it (osvbng #1006).
    [Setup]    Deploy And Bring Subscriber Online    fault_window=20s
    Stop CP    ${cp}
    Wait For Log Line    ${up1}    cp connectivity fault, sessions deleted    60s
    Wait For Log Line    ${up1}    srgs deleted, prefixes withdrawn    10s    cp connectivity fault
    Wait For Sessions Gone From VPP    ${up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Prefix Should Be Absent    ${core}    ${pool}
    Core Route Should Be Absent    ${core}    ${pool}
    ${back} =    Get Time    epoch
    Sleep    5s    five seconds in which the prefix must stay absent
    Core Prefix Should Be Absent    ${core}    ${pool}
    Start CP    ${cp}
    Wait For Log Line    ${cp}    "reason":"up connectivity fault"    60s
    Pool Re-advertised Since    ${back}
    Subscriber Re-establishes

Hitless Redeploy
    [Documentation]    ADR 0019 impact classes: a punt protocol added to
    ...    the circuit over gNMI mid-run. The access reconciler
    ...    re-renders the circuit, the driver reconciles the punt set
    ...    on the live sub-interface, the session never leaves VPP and
    ...    traffic never pauses.
    ${applies} =    Count Log Lines    ${up1}    "msg":"apply","type":"attachment_circuit"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/redeploy.json
    Wait For Component Converged    ${cp}    access    2
    Wait For New Log Line    ${up1}    "msg":"apply","type":"attachment_circuit"    ${applies}    20s
    Sessions In VPP Should Be    ${up1}    ${session-count}
    Wait For New Audit Clean    ${cp}    ${audits}
    Sleep    5s    five seconds of traffic after the recovery, which the report then answers for
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}

The Staged Commit Shows Pending Dataplane Restart Until Acknowledged
    [Documentation]    ADR 0022 point 3, ADR 0048, UPS-17: a worker count
    ...    and a heap size for the UP are dataplane-restart. Without
    ...    the acknowledgement the commit is refused; acknowledged it
    ...    is staged, the UP holds the settings and reports the restart
    ...    pending, and VPP is not restarted (the same process, no new
    ...    epoch). The restart is the operator's action (ADR 0049):
    ...    refused on this UP, whose circuit is in no group, until the
    ...    disruption is acknowledged; then a new VPP process, the
    ...    action's answer the new epoch with nothing pending, the new
    ...    life's startup.conf carries the settings, VPP runs a worker,
    ...    the leaf reads false, the session is back from the mirror
    ...    and forwards.
    ${pending} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/state/pending-dataplane-restart
    ${pid} =    VPP PID    ${up1}
    ${frr} =    FRR Daemon PIDs    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Wait For State Leaf    ${cp}    ${pending}    False
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/launch-settings.json
    Should Not Be Equal As Integers    ${rc}    0    a launch setting committed without the acknowledgement
    Should Contain    ${out}    dataplane-restart
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/launch-settings.json    dataplane-restart
    Wait For State Leaf    ${cp}    ${pending}    True
    State Leaf Should Be    ${cp}    /user-planes/user-plane[name=up-lab-1]/dataplane/state/workers    1
    Sleep    5s    five seconds in which a staged commit must not restart VPP
    ${same} =    VPP PID    ${up1}
    Should Be Equal    ${same}    ${pid}    VPP was restarted by a staged commit
    ${after} =    Count Log Lines    ${up1}    dataplane epoch started
    Should Be Equal As Integers    ${after}    ${epochs}    a dataplane epoch began without a restart
    State Leaf Should Be    ${cp}    ${pending}    True
    ${restart} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/restart-dataplane
    Invoke Action Should Fail    ${cp}    ${restart}    FailedPrecondition
    ${still} =    VPP PID    ${up1}
    Should Be Equal    ${still}    ${pid}    a refused restart restarted VPP
    ${out} =    Invoke Action    ${cp}    ${restart}    {"acknowledge-disruption": true, "message": "take the worker"}
    Should Be Equal    ${out}[pending-dataplane-restart]    ${False}
    ${new} =    VPP PID    ${up1}
    Should Not Be Equal    ${new}    ${pid}    the action did not start a new VPP
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For State Leaf    ${cp}    ${pending}    False
    ${epoch} =    State Leaf    ${cp}    /user-planes/user-plane[name=up-lab-1]/state/dataplane-epoch
    Should Be Equal As Integers    ${out}[dataplane-epoch]    ${epoch}
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    cpu { relative main-core 0 workers 1 }
    Should Contain    ${conf}    memory { main-heap-size 1024M default-hugepage-size 2M }
    # HLM-13: the 01 topology's cpuset (common.robot, Lab Cpuset: 2,12,14
    # on a host that has them); main takes its first CPU and the
    # worker the next, and the agent that launched this VPP moves to
    # the one CPU left (ADR 0102).
    ${set} =    Lab Cpuset
    ${cpu} =    Split String    ${set}    ,
    ${main} =    VPP Thread CPU    ${up1}    vpp_main
    Should Be Equal    ${main}    ${cpu}[0]
    ${worker} =    VPP Thread CPU    ${up1}    vpp_wk_0
    Should Be Equal    ${worker}    ${cpu}[1]
    Wait Until Keyword Succeeds    30s    2s    Agent Threads Should Run On    ${up1}    ${cpu}[2]    0
    Wait For Sessions In VPP    ${up1}    ${session-count}
    # The action stops the dataplane alone (ADR 0049 point 4): FRR
    # keeps running and its routes return to the new VPP as after a
    # kill. The restart answers in about 4 s, before linux-cp has
    # mirrored the IPv4 routes back, so traffic is checked after them.
    Routing Recovers Without An FRR Restart    ${frr}
    Traffic Resumes After Recovery

CP Restart Between OFFER And REQUEST
    [Documentation]    RS-3, RS-12: the scripted client holds an OFFER
    ...    when the CP restarts. The lease record (OFFERED) replays, then
    ...    the pipeline withdraws the interrupted admission with it: the
    ...    crash cut the attempt short, so the client's REQUEST for the
    ...    offered address is NAKed back to INIT and its new exchange
    ...    ends in exactly one session, never a half one or two.
    [Setup]    Deploy And Converge
    ${offer} =    Client Discover    ${subscribers}    ${iface}    ${mac}
    Reply Should Be    ${offer}    offer
    ${restores} =    Count Log Lines    ${cp}    "msg":"leases restored","count":1
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"leases restored","count":1    ${restores}    60s
    Wait For Log Line    ${cp}    "msg":"sessions restored","count":0,"withdrawn":1    10s
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    Wait Until Keyword Succeeds    60s    2s
    ...    Request For The Withdrawn Offer Is Naked    ${offer}
    ${ack} =    Client Exchange    ${subscribers}    ${iface}    ${mac}
    Wait For Sessions In VPP    ${up1}    1
    ${n} =    Sessions In VPP    ${up1}
    Should Be Equal As Integers    ${n}    1    ${n} sessions for one client
    ${failed} =    Count Log Lines    ${cp}    "msg":"session install failed"
    Should Be Equal As Integers    ${failed}    0

*** Keywords ***
Deploy And Converge
    [Arguments]    ${fault_window}=${EMPTY}
    Deploy Topology    ${lab-file}    fault_window=${fault_window}
    Wait For UP Attached    ${up1}
    Configure CP Should Succeed    ${cp}    ${config}
    Wait For Audit Clean    ${cp}    up-lab-1
    Routing Converged

Routing Converged
    [Documentation]    The core's route to the pool points at the UP and
    ...    the UP's VPP table holds the blaster's network, in both
    ...    families: what the six session-traffic flows of every case
    ...    ride on.
    Wait For Core BGP Peer Established    ${core}    10.254.0.1
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Route Should Be Via    ${core}    ${pool6}    ${uplink6-up1}
    Wait Until Keyword Succeeds    60s    1s
    ...    UP FIB Should Contain    ${up1}    ${blaster-net}
    Wait Until Keyword Succeeds    60s    1s
    ...    UP FIB Should Contain    ${up1}    ${blaster-net6}

FRR Daemon PIDs
    [Documentation]    zebra's and bgpd's pids on the UP, the witnesses
    ...    that no daemon was restarted across an event.
    [Arguments]    ${up}
    ${zebra} =    FRR Daemon PID    ${up}    zebra
    ${bgpd} =    FRR Daemon PID    ${up}    bgpd
    RETURN    ${zebra} ${bgpd}

Routing Recovers Without An FRR Restart
    [Documentation]    ADR 0038 point 10 (research/routing.md option
    ...    14): the new VPP life recreates the linux-cp pairs, zebra
    ...    re-installs its routes when the taps of the same names
    ...    return, linux-cp mirrors them back into VPP and the core gets
    ...    the pool again, with zebra and bgpd never restarted.
    [Arguments]    ${pids}
    Routing Converged
    FRR Reload Delta Should Be Empty    ${up1}
    ${after} =    FRR Daemon PIDs    ${up1}
    Should Be Equal    ${after}    ${pids}    an FRR daemon was restarted across the dataplane epoch (zebra bgpd: ${pids} then ${after})

Request For The Withdrawn Offer Is Naked
    [Documentation]    The CPRi comes back on the agent's own schedule
    ...    after the restart, so the REQUEST is retried until the CP
    ...    answers; the answer must be a NAK (the offer was withdrawn).
    [Arguments]    ${offer}
    ${reply} =    Client Request Selecting    ${subscribers}    ${iface}    ${mac}
    ...    ${offer}[server_id]    ${offer}[yiaddr]
    Reply Should Be    ${reply}    nak

Deploy And Bring Subscriber Online
    [Arguments]    ${fault_window}=${EMPTY}
    Deploy And Converge    ${fault_window}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}

Shared Memory File Is Held
    [Documentation]    The file holds as many bytes of the filesystem as
    ...    it is long.
    [Arguments]    ${container}    ${file}
    ${rc}    ${short} =    Docker Exec    ${container}    echo $(( $(stat -c %s ${file}) - $(stat -c %b ${file}) * 512 ))
    Should Be True    ${short} <= 0    ${short} bytes of ${file} are not held

Traffic Resumes After Recovery
    [Documentation]    The flows were verified before the event; a
    ...    fresh blaster run proves the restored dataplane forwards.
    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}

Pool Re-advertised Since
    [Documentation]    The pool is back at the core through the UP, on a
    ...    path received after the epoch.
    [Arguments]    ${epoch}
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Path From Should Be Newer Than    ${core}    ${pool}    10.254.0.1    ${epoch}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1

Subscriber Re-establishes
    [Documentation]    After both sides dropped the session, blaster's
    ...    retry brings it back and the audit agrees.
    Stop BNG Blaster    ${subscribers}
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Wait For New Audit Clean    ${cp}    ${audits}
    Stop BNG Blaster    ${subscribers}
    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
