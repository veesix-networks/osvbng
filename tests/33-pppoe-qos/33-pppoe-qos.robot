# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Per-subscriber QoS on PPPoE (ADR 0060 issues 1 and 2, vbng #429; v0
suite 52's intent, written from the intent and never its text, ADR
0060 point 14): suite 10's topology, one dual-stack PPPoE subscriber
under local AAA on a resilience group of two members behind a bridge,
the subscriber profile's service profile naming a one-rate policer at
4 Mbit/s upstream and the shaped scheduler (DIFFSERV4, rfc8289's
defaults) at 6 Mbit/s downstream. bngblaster offers 16 Mbit/s of IPv4
each way and two EF-marked voice streams downstream, IPv4 and IPv6
through the delegated prefix, so both encap nodes queue. Every rate is
proven at bngblaster's receiver (rx-bps-l3) within ten percent; the
plugin's counters are the second observation (v0 defect 10). Both
members hold the same policer and scheduler with the group's virtual
MAC (QOS-6, QOS-7), the voice classes arrive whole while the bulk is
cut (TR-178 R-318 to R-325, QOS-17), the scheduler's class counters
reach the subscriber's state over gNMI (QOS-43), and a switchover to
up2 and back keeps every rate with the streams running and no session
renegotiated (rule 10).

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

Suite Setup         Deploy PPPoE QoS Lab
Suite Teardown      Destroy PPPoE QoS Lab

*** Variables ***
${lab-name}         osvbng-pppoe-qos
${lab-file}         ${CURDIR}/33-pppoe-qos.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-pqos
${cover-nodes}      cp up1 up2
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The bulk streams offer 2000 packets of 1000 IP bytes a second each
# way, 16 Mbit/s; each voice stream 100 packets of 100 IP bytes a
# second downstream, 80 kbit/s, marked EF (TOS 0xb8).
${offered}          16000000
${voice}            80000
${policed-up}       4000000
${shaped}           6000000
${tolerance}        0.10

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Both Members Advertise The Scheduler
    [Documentation]    ADR 0060 point 8: qos_scheduler is bng_qos's
    ...    answer with bng_pppoe 1.7's, advertised by each member and
    ...    read by the CP's gate and the qos reconciler.
    Wait For Log Line    ${up1}    "msg":"bng_qos capabilities"    60s    "scheduler":true
    Wait For Log Line    ${up2}    "msg":"bng_qos capabilities"    60s    "scheduler":true

Configuration With A Shaped Profile Commits Over gNMI
    [Documentation]    QOS-4, QOS-17: the policer, the scheduler profile
    ...    and the service profile naming both commit.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

A PPPoE Subscriber Comes Online With Its Streams
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Sessions In VPP    ${up2}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Wait For Stream Flows Verified    ${subscribers}    4
    ${flows} =    Session Stream Flow Ids    ${subscribers}    1
    Set Suite Variable    ${FLOWS}    ${flows}
    Wait For Subscribers Over gNMI    ${cp}    1
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    1
    Set Suite Variable    ${SESSION}    ${sessions}[0]

# --- The QoS on both members ---

Both Members Hold The Policer And The Scheduler With The Virtual MAC
    [Documentation]    QOS-6, QOS-7 (TR-459 4.4.1, R-166; ADR 0060 point
    ...    9): the PppoeSession reaches the backup too, the upstream
    ...    policer and the downstream scheduler on each with the same
    ...    type, mode and rates; the owner is each member's own (rule
    ...    5); the local MAC of the rewrite is the group's virtual MAC
    ...    (ADR 0034 point 5), so the session is the same wherever the
    ...    group is active.
    ${ip} =    Set Variable    ${SESSION}[ip]
    FOR    ${up}    IN    ${up1}    ${up2}
        ${p} =    PPPoE Session Policer In VPP    ${up}    ${ip}    up
        Should Be Equal    ${p}[type] ${p}[cir]    1r2c 4000    the upstream policer on ${up}
        ${s} =    PPPoE Session Scheduler In VPP    ${up}    ${ip}
        Should Be Equal    ${s}[mode] ${s}[rate]    diffserv4 6000    the scheduler on ${up}
        PPPoE Session Owner In VPP    ${up}    ${ip}
        ${block} =    PPPoE Session Show Block    ${up}    ${ip}
        Should Contain    ${block}    local ${virtual-mac}    ${up} answers with another identity
    END

The Upstream Rate Holds At The Core Side
    [Documentation]    QOS-15, QOS-30 (TR-178 R-305; VPP's 1r2c): the
    ...    one-rate policer meters the PPP payload after decapsulation,
    ...    and the upstream stream arrives at the core side at 4 Mbit/s.
    Rate Should Be    up    ${policed-up}
    ${p} =    PPPoE Session Policer In VPP    ${up1}    ${SESSION}[ip]    up
    Should Be True    ${p}[conform] > 0 and ${p}[violate] > 0    ${p}

The Shaped Rate Holds At The Subscriber
    [Documentation]    QOS-1, QOS-2, QOS-17 (TR-178 R-319): the
    ...    downstream arrives at the profile's 6 Mbit/s in all, the
    ...    shaper charged with the PPPoE frame as it leaves; the bulk
    ...    stream takes what the two voice streams leave.
    Rate Should Be    down    ${${shaped} - 2 * ${voice}}

Both Voice Streams Are Served Ahead Of Bulk
    [Documentation]    QOS-5, QOS-13, QOS-17 (TR-178 R-320 to R-324):
    ...    the IPv4 voice stream through bng-pppoe-encap4 and the IPv6
    ...    one through bng-pppoe-encap6 (ADR 0042: the delegated
    ...    prefix's traffic) each arrive whole at 80 kbit/s and lose
    ...    nothing over five seconds while the bulk is cut; the class
    ...    counters show voice dequeued with no drop and best effort
    ...    dropped.
    Rate Should Be    voice    ${voice}
    Rate Should Be    voice6    ${voice}
    Stream Flow Should Lose Nothing Over    ${subscribers}    ${FLOWS}[voice]
    Stream Flow Should Lose Nothing Over    ${subscribers}    ${FLOWS}[voice6]
    ${s} =    PPPoE Session Scheduler In VPP    ${up1}    ${SESSION}[ip]
    ${c} =    Set Variable    ${s}[classes]
    Should Be True    ${c}[voice][dequeued] > 0 and ${c}[voice][overflow] == 0 and ${c}[voice][codel] == 0    voice: ${c}
    Should Be True    ${c}[best-effort][dequeued] > 0 and (${c}[best-effort][overflow] + ${c}[best-effort][codel]) > 0    best effort: ${c}

The Scheduler Counters Are In The Subscriber State
    [Documentation]    QOS-42, QOS-43: the session's state over gNMI
    ...    carries the scheduler with the profile, the rate and the four
    ...    classes from the forwarding member's last report, by session
    ...    id.
    Wait Until Keyword Succeeds    90s    5s    Scheduler Block Should Count    ${SESSION}[id]    shaped    ${shaped}

A Port Tree Bounds The Session Under Its S-VLAN Group
    [Documentation]    QOS-23, QOS-24 (TR-101 R-196, R-200; ADR 0060
    ...    point 5) under PPPoE: a tree on access0 with one group for the
    ...    circuit's S-VID 100 at 3 Mbit/s, committed with the session
    ...    live and hitless, attaches the session's scheduler on both
    ...    members, and its bulk arrives at the group's 3 Mbit/s less the
    ...    two voice streams, which both arrive whole (encap4 and encap6
    ...    queue under the tree); the tree removed, the profile's 6
    ...    returns and the scheduler is back on its own owner.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/tree.json
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Port Tree Should Attach The Session    ${up}
    END
    Rate Should Be    down    ${3000000 - 2 * ${voice}}
    Rate Should Be    voice    ${voice}
    Rate Should Be    voice6    ${voice}
    Verify No Session Flaps    ${subscribers}
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Delete CP Config Should Succeed    ${cp}    /user-planes/user-plane[name=${up}]/ports/port[name=access0]/qos
    END
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Port Tree Should Be Gone    ${up}
    END
    Rate Should Be    down    ${${shaped} - 2 * ${voice}}
    Verify No Session Flaps    ${subscribers}

# --- Rule 10: the group active on the other member, both directions ---

A Switchover To up2 Keeps Every Rate
    [Documentation]    QOS-6, QOS-7, rule 10 (TR-459 4.4.1): the backup
    ...    installed the same policer and scheduler, so with the group
    ...    active on up2 every rate holds at the receiver with the
    ...    streams running and nothing re-programmed; up2's scheduler
    ...    forwards and its queues fill.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For PPPoE Backup Gate    ${up1}    srg-1 backup
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Rate Should Be    up    ${policed-up}
    Rate Should Be    down    ${${shaped} - 2 * ${voice}}
    Rate Should Be    voice    ${voice}
    Rate Should Be    voice6    ${voice}
    Stream Flow Should Lose Nothing Over    ${subscribers}    ${FLOWS}[voice6]
    ${s} =    PPPoE Session Scheduler In VPP    ${up2}    ${SESSION}[ip]
    Should Be True    ${s}[classes][best-effort][dequeued] > 0    up2 shapes nothing after the switchover: ${s}
    ${p} =    PPPoE Session Policer In VPP    ${up2}    ${SESSION}[ip]    up
    Should Be True    ${p}[violate] > 0    up2 polices nothing after the switchover: ${p}
    Verify No Session Flaps    ${subscribers}

A Switchover Back To up1 Keeps Every Rate
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Rate Should Be    up    ${policed-up}
    Rate Should Be    down    ${${shaped} - 2 * ${voice}}
    Rate Should Be    voice    ${voice}
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    # The three downstream session-traffic flows share the best-effort
    # class with the saturating bulk stream, so their first packet may
    # wait behind it (a violation in blaster's report); the upstream
    # three never do.
    ${flapped} =    Verify Report    ${subscribers}    1    3    flows=6
    Should Be Equal As Integers    ${flapped}    0    the session renegotiated across the moves

*** Keywords ***
Deploy PPPoE QoS Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy PPPoE QoS Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    33-pppoe-qos    ${cover-nodes}

Rate Should Be
    [Documentation]    The session's named stream arrives within the
    ...    tolerance of the rate, waited for (a change takes a report
    ...    interval of bngblaster's to settle).
    [Arguments]    ${stream}    ${bps}
    ${low} =    Evaluate    int(${bps} * (1 - ${tolerance}))
    ${high} =    Evaluate    int(${bps} * (1 + ${tolerance}))
    Wait For Stream Flow Rate Within    ${subscribers}    ${FLOWS}[${stream}]    ${low}    ${high}

Scheduler Block Should Count
    [Arguments]    ${id}    ${profile}    ${rate}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Subscriber Block    ${state}    counters
    ${qos} =    Subscriber Block    ${counters}    qos
    ${sched} =    Set Variable    ${qos}[scheduler]
    Should Be Equal    ${sched}[profile]    ${profile}
    Should Be Equal As Integers    ${sched}[rate]    ${rate}
    ${classes} =    Evaluate    {c['name']: c['state'] for c in $sched['classes']['class']}
    Length Should Be    ${classes}    4    ${sched}
    Should Be True    int(${classes}[VOICE][dequeued-packets]) > 0 and int(${classes}[VOICE][overflow-packets]) == 0    ${classes}
    Should Be True    int(${classes}[BEST_EFFORT][dequeued-packets]) > 0 and int(${classes}[BEST_EFFORT][overflow-packets]) + int(${classes}[BEST_EFFORT][codel-packets]) > 0    ${classes}

Port Tree Should Attach The Session
    [Arguments]    ${up}
    ${trees} =    Port Trees In VPP    ${up}
    Length Should Be    ${trees}    1    ${trees}
    Should Be Equal As Integers    ${trees}[0][rate]    10000    ${trees}
    Should Be Equal As Integers    ${trees}[0][groups][0][attached]    1    ${trees}

Port Tree Should Be Gone
    [Arguments]    ${up}
    ${trees} =    Port Trees In VPP    ${up}
    Length Should Be    ${trees}    0    ${trees}
    ${out} =    Execute VPP Command    ${up}    show bng_qos schedulers
    Should Not Contain    ${out}    tree:    a scheduler is still attached: ${out}
