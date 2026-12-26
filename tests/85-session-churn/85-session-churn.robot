# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Sessions that end while packets are on their way to them. Two operators'
reports of v0 are the ground: VPP died as some hundred PPPoE subscribers with a
rate limit each were torn down together, on two workers and never on one
(osvbng-vpp #38), and as PPPoE sessions came and went under traffic (osvbng
#419). In both a packet had been handed from one worker to another, and what it
named was gone when it was read. v0's plugins are not these, but bng_qos hands
packets between workers as well, so it is proven and not argued: four workers,
two hundred subscribers with a rate limit each and two hundred with a shaper
whose queue is never empty, traffic both ways all the while.

A third report was that a session's downloads were counted twice (osvbng-vpp
#37), which an operator bills by.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot

Suite Setup         Deploy Lab
Suite Teardown      Destroy Lab

*** Variables ***
${lab-name}         osvbng-session-churn
${lab-file}         ${CURDIR}/85-session-churn.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${count}            400
# How long subscribers come and go at random; more is asked for by hand.
${churn}            60s
# How many times all of them are torn down at once and brought back.
${teardowns}        5

*** Test Cases ***
The User Plane Runs Four Workers
    Wait For UP Attached    ${up1}
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json    dataplane-restart
    ${threads} =    Execute VPP Command    ${up1}    show threads
    IF    'vpp_wk_3' not in $threads
        ${out} =    Run CLI    ${cp}    request    user-planes    user-plane    up-lab-1    restart-dataplane    acknowledge-disruption    true    -m    four workers
    END
    Wait Until Keyword Succeeds    60s    1s    Four Workers Should Run
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    up-lab-1

A Download Is Counted Once And To The Octet
    [Documentation]    osvbng-vpp #37: one subscriber's traffic is stopped,
    ...    and what the control plane has for the session is what the
    ...    subscriber received, in packets and in the octets of their IP
    ...    packets: what its Accounting-Request says.
    Start BNG Blaster In Background    ${subscribers}    /config/one.json
    Wait For Sessions Established    ${subscribers}    1
    ${flows} =    Session Stream Flow Ids    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s    Flow Should Have Received    ${flows}[down]    300
    Stop Session Streams    ${subscribers}    1
    Sleep    1s    the last packets on their way arrive
    ${got} =    Stream Flow RX Packets    ${subscribers}    ${flows}[down]
    ${id} =    Subscriber IDs Over gNMI    ${cp}
    Wait Until Keyword Succeeds    15s    1s    Downloads Should Be    ${id}[0]    ${got}
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    PPPoE Sessions In VPP Should Be    ${up1}    0

Four Hundred Subscribers Are Up Under Traffic
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${count}    timeout=90s
    Wait Until Keyword Succeeds    30s    1s    PPPoE Sessions In VPP Should Be    ${up1}    ${count}
    ${pid} =    VPP PID    ${up1}
    Set Suite Variable    ${VPP}    ${pid}
    # The case is about packets handed between workers and queues that
    # hold some: with neither it would prove nothing.
    Wait Until Keyword Succeeds    20s    1s    Packets Should Be Handed Over And Queued

Subscribers Come And Go At Random And The Dataplane Holds
    [Documentation]    osvbng #419: BNG Blaster's monkey ends sessions with
    ...    and without a PADT, terminates LCP and closes IPCP, under
    ...    traffic, and each comes back.
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    monkey-start
    Should Be Equal As Integers    ${rc}    0    ${out}
    Sleep    ${churn}    the monkey at work
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    monkey-stop
    Should Be Equal As Integers    ${rc}    0    ${out}
    The Dataplane Is The One It Was
    ${flapped} =    Sessions Flapped    ${subscribers}
    Should Be True    ${flapped} > 20    the monkey ended ${flapped} sessions, which proves little
    Wait For Sessions Established    ${subscribers}    ${count}    timeout=90s

All Subscribers Are Torn Down At Once Again And Again
    [Documentation]    osvbng-vpp #38: every session ended by the control
    ...    plane at one time, with the core still sending to each, and all
    ...    brought back.
    FOR    ${round}    IN RANGE    ${teardowns}
        ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-stop
        Should Be Equal As Integers    ${rc}    0    ${out}
        Wait Until Keyword Succeeds    60s    1s    PPPoE Sessions In VPP Should Be    ${up1}    0
        The Dataplane Is The One It Was
        ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-start
        Should Be Equal As Integers    ${rc}    0    ${out}
        Wait For Sessions Established    ${subscribers}    ${count}    timeout=90s
    END
    The Dataplane Is The One It Was

Nothing Is Left Behind
    [Documentation]    With every subscriber gone the plugins hold no
    ...    session, limit or shaper, and no buffer in a queue.
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    60s    1s    PPPoE Sessions In VPP Should Be    ${up1}    0
    ${out} =    Execute VPP Command    ${up1}    show bng_qos policers
    Should Not Contain    ${out}    conform    a limit outlived its session: ${out}
    ${out} =    Execute VPP Command    ${up1}    show bng_qos schedulers
    Should Not Contain    ${out}    dequeued    a shaper outlived its session: ${out}
    The Dataplane Is The One It Was
    # osvbng #965: the last thing applied here is every session's
    # deletion, and a deletion leaves the mirror no record to take a
    # generation from. The user plane reads converged all the same.
    Wait Until Keyword Succeeds    30s    1s    UP Should Be Converged    ${cp}    up-lab-1

*** Keywords ***
Four Workers Should Run
    ${threads} =    Execute VPP Command    ${up1}    show threads
    Should Contain    ${threads}    vpp_wk_3

Flow Should Have Received
    [Arguments]    ${flow}    ${packets}
    ${got} =    Stream Flow RX Packets    ${subscribers}    ${flow}
    Should Be True    ${got} >= ${packets}

Downloads Should Be
    [Arguments]    ${id}    ${packets}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Evaluate    next((v for k, v in $state.items() if k.split(':')[-1] == 'counters'), {})
    ${octets} =    Evaluate    int($counters.get('out-octets', 0))
    ${got} =    Evaluate    int($counters.get('out-packets', 0))
    Should Be Equal As Integers    ${got}    ${packets}    the control plane has ${got} packets, the subscriber received ${packets}
    Should Be Equal As Integers    ${octets}    ${${packets} * 1000}

Packets Should Be Handed Over And Queued
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Match Regexp    ${errors}    [1-9]\\d* +bng-pppoe-encap4 +.*(owner|hand)    no packet changed worker: ${errors}
    ${out} =    Execute VPP Command    ${up1}    show bng_qos schedulers
    Should Contain    ${out}    dequeued    no shaper has sent anything: ${out}

The Dataplane Is The One It Was
    ${pid} =    VPP PID    ${up1}
    Should Be Equal    ${pid}    ${VPP}    VPP was ${VPP} and is '${pid}': it died

Deploy Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    85-session-churn    ${cover-nodes}
