# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Per-subscriber policing and shaping and the port tree (ADR 0060
issues 1 to 3, vbng #428, #429 and #430; v0 suites 19 and 51's
intent, written from the intent and never their text, ADR 0060 point
14): suite 18's topology, sixteen IPoE subscribers authenticated by
RADIUS on three N:1 circuits (S-VIDs 100, 200 and 300 on one access
port, bngblaster spreading the sessions over them round robin with
its session-limit per entry) behind a bridge that reaches both members
of one resilience group, every session offered 16 Mbit/s of IP each
way by bngblaster's streams and 80 kbit/s of EF-marked voice
downstream. The Accept names the service
profile, the profile names a policer per direction (gold: two-rate 8
and 12 Mbit/s; basic: one-rate 4 Mbit/s; marked: the yellow above 4
Mbit/s marked AF13) or the shaped scheduler at 6 Mbit/s downstream
(home: DIFFSERV4, rfc8289's defaults, with gold's upstream policer),
and DEV-7 carries Veesix-Downstream-Rate 2000 over gold's downstream
policer. Every rate is proven at bngblaster's receiver (rx-bps-l3, the
IP bits per second the policer meters) within ten percent, never from
the plugin's own counters alone (research/qos.md, v0 defect 10); the
counters are the second observation, read from both members'
dataplanes and from the subscriber's state over gNMI (QOS-43). Both
members hold the same policers and scheduler (QOS-6, QOS-7), a
switchover to up2 and back keeps every rate with the streams running
(rule 10), a rate CoA from radclient moves the received rate with no
renegotiation (QOS-9, QOS-14, TR-178 R-288), and under saturation the
scheduler serves the voice class whole ahead of the bulk it cuts
(TR-178 R-318 to R-325, QOS-17). The port tree (ADR 0060 point 5;
TR-101 5.2 R-196 to R-203, QOS-23, QOS-24; v0 51's plan) is committed
onto the port with every session live and proven hitless, then the
three S-VLAN groups share the 8 Mbit/s port by weight (50/25/25) and
the subscribers of a group share it by rate (10/40 and 12.5 each) at
bngblaster's receivers, a group rate change is one hitless upsert, the
shares hold across a switchover both ways, the tree drains when the
streams stop, and it is removed as hitlessly as it came.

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

Suite Setup         Deploy QoS Lab
Suite Teardown      Destroy QoS Lab

*** Variables ***
${lab-name}         osvbng-ipoe-qos
${lab-file}         ${CURDIR}/32-ipoe-qos.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-qos
${cover-nodes}      cp up1 up2
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${pool}             10.1.2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The streams offer 2000 packets of 1000 IP bytes per second each way:
# 16 Mbit/s, above every policer's peak but marked's; the voice stream
# 100 packets of 100 IP bytes a second downstream, marked EF (TOS 0xb8):
# 80 kbit/s, small enough that every policed rate holds within the
# tolerance with it sharing the policer.
${offered}          16000000
${voice}            80000
# The shaped profile's downstream rate.
${shaped}           6000000
# The port tree (v0 51's plan): the port at 8 Mbit/s, the share
# subscribers by group (bngblaster's round robin lands sessions 2 and
# 5 on S-VID 200 and 3 and 6 on 300, see config/freeradius/authorize).
${port}             8000000
@{olt-100}          DEV-11    DEV-12
@{olt-200}          DEV-2    DEV-5
@{olt-300}          DEV-3    DEV-6
# Ten percent either side of a rate at the receiver.
${tolerance}        0.10

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration With Policers Commits Over gNMI
    [Documentation]    QOS-4, QOS-18, QOS-29, QOS-31: the policer list and
    ...    the profiles' containers commit; a burst below the port MTU
    ...    and a two-rate policer with pir under cir are refused at commit
    ...    (the verifier, ADR 0060 point 1).
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-burst.json
    Should Not Be Equal As Integers    ${rc}    0    a burst below the port MTU committed
    Should Contain    ${out}    below the largest port MTU
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-pir.json
    Should Not Be Equal As Integers    ${rc}    0    pir under cir committed
    Should Contain    ${out}    pir at or above cir

Configuration With Schedulers Commits Over gNMI
    [Documentation]    QOS-4, QOS-17, QOS-22: the scheduler-profile list
    ...    and the shaped profile's leaves committed with the tree above;
    ...    a queue limit below the port MTU, and a service profile naming
    ...    a downstream policer beside a scheduler, are refused at commit
    ...    by name (the verifier, ADR 0060 point 4).
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-limit.json
    Should Not Be Equal As Integers    ${rc}    0    a queue limit below the port MTU committed
    Should Contain    ${out}    queue-limit 1000 bytes is below the largest port MTU
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-both.json
    Should Not Be Equal As Integers    ${rc}    0    a policer beside a scheduler committed
    Should Contain    ${out}    downstream-policer and downstream-scheduler together

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

Sixteen RADIUS Subscribers Come Online On Both Members
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    16
    Wait For Sessions In VPP    ${up1}    16    prefix=${pool}
    Wait For Sessions In VPP    ${up2}    16    prefix=${pool}
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    16
    ${by-user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY-USER}    ${by-user}
    Wait For Stream Flows Verified    ${subscribers}    48
    ${flows} =    Create Dictionary
    FOR    ${n}    IN RANGE    1    17
        ${ids} =    Session Stream Flow Ids    ${subscribers}    ${n}
        Set To Dictionary    ${flows}    DEV-${n}    ${ids}
    END
    Set Suite Variable    ${FLOWS}    ${flows}

# --- The rates at the receiver ---

Both Members Hold The Same Policers For A Session
    [Documentation]    QOS-6, QOS-7 (TR-459 4.4.1, R-166; ADR 0060 point
    ...    9): gold's two policers ride DEV-1's session to the active and
    ...    the backup with the same rates; the owner thread is each
    ...    member's own choice and never crosses the SCi (rule 5); an
    ...    open session carries none.
    ${ip} =    Set Variable    ${BY-USER}[DEV-1][ip]
    FOR    ${up}    IN    ${up1}    ${up2}
        IPoE Session Policer Should Be    ${up}    ${ip}    up    2r3c    8000
        IPoE Session Policer Should Be    ${up}    ${ip}    down    2r3c    8000
        IPoE Session Owner In VPP    ${up}    ${ip}
    END
    IPoE Session Should Have No Policer    ${up1}    ${BY-USER}[DEV-8][ip]
    IPoE Session Should Have No Policer    ${up2}    ${BY-USER}[DEV-8][ip]

The Profile's Rates Hold At The Receiver Both Ways
    [Documentation]    QOS-1, QOS-2, QOS-13, QOS-15, QOS-32 (TR-459 R-24,
    ...    Table 5; TR-178 R-297, R-305; rfc2698 section 3): offered 16
    ...    Mbit/s each way, a gold session's streams arrive at the peak
    ...    rate, 12 Mbit/s, upstream at the core side and downstream at the
    ...    subscriber side, the committed 8 green and the next 4 yellow
    ...    transmitted, the rest red and dropped.
    FOR    ${dev}    IN    DEV-1    DEV-13    DEV-14
        Rate Should Be    ${dev}    up    12000000
        Rate Should Be    ${dev}    down    12000000
    END

A One-Rate Policer Holds Its Rate And Counts The Violations
    [Documentation]    QOS-18, QOS-30 (ADR 0060 point 1, VPP's 1r2c): the
    ...    basic profile's 4 Mbit/s holds both ways, and the session's
    ...    policers count green and red with no yellow.
    Rate Should Be    DEV-4    up    4000000
    Rate Should Be    DEV-4    down    4000000
    ${ip} =    Set Variable    ${BY-USER}[DEV-4][ip]
    ${p} =    IPoE Session Policer In VPP    ${up1}    ${ip}    up
    Should Be Equal    ${p}[type]    1r2c
    Should Be True    ${p}[conform] > 0 and ${p}[violate] > 0 and ${p}[exceed] == 0    ${p}

Exceeding Packets Are Marked
    [Documentation]    QOS-33 (rfc2698 sections 4 and 5; ADR 0060 point
    ...    1): marked's downstream policer transmits everything (the peak
    ...    is above the stream) and marks the yellow above 4 Mbit/s AF13:
    ...    at the subscriber side both DSCPs arrive, the default on the
    ...    green and AF13 on the yellow, and the whole stream arrives.
    Rate Should Be    DEV-15    down    ${offered}
    ${ip} =    Set Variable    ${BY-USER}[DEV-15][ip]
    ${af13} =    Downstream Frames With TOS    ${ip}    0x38
    ${df} =    Downstream Frames With TOS    ${ip}    0x00
    Should Be True    ${af13} > 0    no AF13 packets reached ${ip}
    Should Be True    ${df} > 0    no unmarked packets reached ${ip}
    ${p} =    IPoE Session Policer In VPP    ${up1}    ${ip}    down
    Should Be True    ${p}[exceed] > 0 and ${p}[violate] == 0    ${p}

A RADIUS Rate Overrides The Profile's
    [Documentation]    QOS-19, QOS-36 (TR-178 R-342, R-344; ADR 0060 point
    ...    7): DEV-7's Accept carries Veesix-Downstream-Rate 2000, so its
    ...    downstream arrives at 2 Mbit/s under gold's downstream policer
    ...    (the type and bursts gold's, the rate RADIUS's) while its
    ...    upstream is gold's 12.
    Rate Should Be    DEV-7    down    2000000
    Rate Should Be    DEV-7    up    12000000
    ${ip} =    Set Variable    ${BY-USER}[DEV-7][ip]
    IPoE Session Policer Should Be    ${up1}    ${ip}    down    2r3c    2000
    IPoE Session Policer Should Be    ${up2}    ${ip}    down    2r3c    2000

The Counters Are In The Subscriber State
    [Documentation]    QOS-42, QOS-43 (TR-459 4.2.2, 4.5.46): the
    ...    session's state over gNMI carries each policed direction's
    ...    policer name and six counters from the forwarding member's
    ...    last report, by session id, never by a dataplane handle; an
    ...    open session carries no qos block.
    ${s} =    Set Variable    ${BY-USER}[DEV-4]
    Wait Until Keyword Succeeds    90s    5s    Qos Block Should Count    ${s}[id]    basic-rate    basic-rate
    # The open session's counters block appears with its own first
    # report, which need not have come when DEV-4's has: wait for it
    # before reading what it lacks (the nightly 47587895620 read it a
    # report early and found no counters at all).
    Wait Until Keyword Succeeds    90s    5s    Counters Should Carry No Qos Block    ${BY-USER}[DEV-8][id]

# --- The scheduler (ADR 0060 point 4; issue #429) ---

Both Members Hold The Same Scheduler For A Session
    [Documentation]    QOS-6, QOS-7 (TR-459 4.4.1, R-166; ADR 0060 point
    ...    9): the shaped profile reaches DEV-9's session on the active
    ...    and the backup with the same class mode and rate, the profile
    ...    itself projected to each member by the qos reconciler; gold's
    ...    upstream policer rides beside it; an open session carries no
    ...    scheduler.
    ${ip} =    Set Variable    ${BY-USER}[DEV-9][ip]
    FOR    ${up}    IN    ${up1}    ${up2}
        IPoE Session Scheduler Should Be    ${up}    ${ip}    diffserv4    6000
        IPoE Session Policer Should Be    ${up}    ${ip}    up    2r3c    8000
    END
    IPoE Session Should Have No Scheduler    ${up1}    ${BY-USER}[DEV-8][ip]
    IPoE Session Should Have No Scheduler    ${up2}    ${BY-USER}[DEV-8][ip]

The Shaped Rate Holds At The Receiver
    [Documentation]    QOS-1, QOS-2, QOS-3, QOS-17 (TR-178 R-319: per EFP
    ...    shaping): offered 16 Mbit/s of bulk and 80 kbit/s of voice,
    ...    a home session's downstream arrives at the profile's 6 Mbit/s
    ...    in all, the bulk stream taking what the voice leaves; the
    ...    upstream is gold's 12.
    FOR    ${dev}    IN    DEV-9    DEV-10
        Rate Should Be    ${dev}    down    ${${shaped} - ${voice}}
        Rate Should Be    ${dev}    up    12000000
    END

Voice Is Served Ahead Of Bulk Under Saturation
    [Documentation]    QOS-5, QOS-13, QOS-17 (TR-178 R-320 to R-324:
    ...    classification, a queue per class with a forwarding
    ...    behaviour, strict priority): DEV-9's EF stream arrives whole
    ...    at its 80 kbit/s and loses nothing over five seconds while
    ...    the bulk stream, offered 16 Mbit/s into the same 6, is cut;
    ...    the plugin's class counters show voice dequeued with no drop
    ...    and best effort dropped.
    Rate Should Be    DEV-9    voice    ${voice}
    Stream Flow Should Lose Nothing Over    ${subscribers}    ${FLOWS}[DEV-9][voice]
    ${s} =    IPoE Session Scheduler In VPP    ${up1}    ${BY-USER}[DEV-9][ip]
    ${c} =    Set Variable    ${s}[classes]
    Should Be True    ${c}[voice][dequeued] > 0 and ${c}[voice][overflow] == 0 and ${c}[voice][codel] == 0    voice: ${c}
    Should Be True    ${c}[best-effort][dequeued] > 0 and (${c}[best-effort][overflow] + ${c}[best-effort][codel]) > 0    best effort: ${c}

The Scheduler Counters Are In The Subscriber State
    [Documentation]    QOS-42, QOS-43 (TR-459 4.2.2, 4.5.46): the
    ...    session's state over gNMI carries the scheduler with the
    ...    profile the service profile names, the rate the session is
    ...    shaped to and the four classes' counters from the forwarding
    ...    member's last report, by session id, never by a dataplane
    ...    handle.
    ${s} =    Set Variable    ${BY-USER}[DEV-9]
    Wait Until Keyword Succeeds    90s    5s    Scheduler Block Should Count    ${s}[id]    shaped    ${shaped}

A Rate CoA Moves The Shaped Rate With No Renegotiation
    [Documentation]    QOS-9, QOS-14, QOS-38, QOS-41 (TR-459 4.5.33;
    ...    TR-178 R-288; rfc5176 3.6 Note 3; rule 12): a
    ...    Veesix-Downstream-Rate of 3000 on DEV-10 moves its downstream
    ...    to 3 Mbit/s at the receiver on both members, the scheduler
    ...    rewritten in place (the pool index kept, the queues with it),
    ...    no session flap; a rate of 0 lifts it and the profile's 6
    ...    returns.
    ${s} =    Set Variable    ${BY-USER}[DEV-10]
    ${before} =    IPoE Session Scheduler In VPP    ${up1}    ${s}[ip]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Downstream-Rate = 3000
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-10    down    ${3000000 - ${voice}}
    IPoE Session Scheduler Should Be    ${up1}    ${s}[ip]    diffserv4    3000
    IPoE Session Scheduler Should Be    ${up2}    ${s}[ip]    diffserv4    3000
    ${after} =    IPoE Session Scheduler In VPP    ${up1}    ${s}[ip]
    Should Be Equal    ${after}[index]    ${before}[index]    the scheduler was re-made rather than rewritten
    Verify No Session Flaps    ${subscribers}
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Downstream-Rate = 0
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-10    down    ${${shaped} - ${voice}}
    Verify No Session Flaps    ${subscribers}

# --- The CoA ---

A Rate CoA Moves The Received Rate With No Renegotiation
    [Documentation]    QOS-9, QOS-14, QOS-38, QOS-41 (TR-459 4.5.33;
    ...    TR-178 R-288; rfc5176 3.6 Note 3; rule 12): a
    ...    Veesix-Upstream-Rate of 6000 on DEV-13 moves its upstream to 6
    ...    Mbit/s at the receiver within one interval, on both members,
    ...    with the session's lease untouched (bngblaster renegotiates
    ...    nothing); a rate of 0 lifts it and gold's 12 returns.
    ${s} =    Set Variable    ${BY-USER}[DEV-13]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Upstream-Rate = 6000
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-13    up    6000000
    IPoE Session Policer Should Be    ${up1}    ${s}[ip]    up    2r3c    6000
    IPoE Session Policer Should Be    ${up2}    ${s}[ip]    up    2r3c    6000
    Verify No Session Flaps    ${subscribers}
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Upstream-Rate = 0
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-13    up    12000000
    Verify No Session Flaps    ${subscribers}

A Profile CoA Moves A Session Between Policers
    [Documentation]    QOS-14, QOS-35 (ADR 0045 point 9): a CoA naming
    ...    basic replaces gold's two policers with basic's one-rate ones
    ...    in place on both members, the rate at the receiver following;
    ...    open removes them and the stream arrives whole.
    ${s} =    Set Variable    ${BY-USER}[DEV-14]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "basic"
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-14    up    4000000
    Rate Should Be    DEV-14    down    4000000
    IPoE Session Policer Should Be    ${up2}    ${s}[ip]    down    1r2c    4000
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "open"
    Should Contain    ${out}    Received CoA-ACK
    Rate Should Be    DEV-14    down    ${offered}
    Verify No Session Flaps    ${subscribers}

# --- Rule 10: the group active on the other member, both directions ---

A Switchover To up2 Keeps Every Rate
    [Documentation]    QOS-6, QOS-7, rule 10 (TR-459 4.4.1, 4.4.10.1):
    ...    the backup installed the same policers, so with the group
    ...    active on up2 every rate holds at the receiver with the streams
    ...    running and nothing re-programmed.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Every Session Flow Moves    ${subscribers}    16
    Rate Should Be    DEV-1    up    12000000
    Rate Should Be    DEV-1    down    12000000
    Rate Should Be    DEV-4    down    4000000
    Rate Should Be    DEV-7    down    2000000
    ${p} =    IPoE Session Policer In VPP    ${up2}    ${BY-USER}[DEV-4][ip]    down
    Should Be True    ${p}[violate] > 0    up2 polices nothing after the switchover: ${p}
    # The scheduler too (ADR 0060 point 4; rule 10): up2's installed
    # from the same entity, its queues fill as it forwards, voice whole.
    Rate Should Be    DEV-9    down    ${${shaped} - ${voice}}
    Rate Should Be    DEV-9    voice    ${voice}
    Stream Flow Should Lose Nothing Over    ${subscribers}    ${FLOWS}[DEV-9][voice]
    ${s} =    IPoE Session Scheduler In VPP    ${up2}    ${BY-USER}[DEV-9][ip]
    Should Be True    ${s}[classes][best-effort][dequeued] > 0    up2 shapes nothing after the switchover: ${s}

A Switchover Back To up1 Keeps Every Rate
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Every Session Flow Moves    ${subscribers}    16
    Rate Should Be    DEV-1    up    12000000
    Rate Should Be    DEV-1    down    12000000
    Rate Should Be    DEV-4    up    4000000
    Rate Should Be    DEV-7    down    2000000
    Rate Should Be    DEV-9    down    ${${shaped} - ${voice}}
    Rate Should Be    DEV-9    voice    ${voice}
    Verify No Session Flaps    ${subscribers}

# --- The port tree (ADR 0060 point 5; v0 51's plan) ---

A Port Tree Commits Over gNMI And Is Hitless For The Port's Sessions
    [Documentation]    QOS-23, QOS-24, QOS-40, QOS-42 (TR-101 R-196,
    ...    R-198, R-200; ADR 0060 point 5): access0 gains a tree on both
    ...    members, 8 Mbit/s with the groups olt-100 (6 Mbit/s, weight
    ...    2), olt-200 and olt-300 (3 Mbit/s, weight 1 each), with every
    ...    session live: no session flaps, both members show the tree
    ...    with its owner and the eight shaped sessions attached, four
    ...    under olt-100 and two under each other group, and a group
    ...    rate above the port's and an S-VID in two groups are refused
    ...    at commit by name (the verifier).
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-group-rate.json
    Should Not Be Equal As Integers    ${rc}    0    a group above its port committed
    Should Contain    ${out}    is above the port's
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-svid.json
    Should Not Be Equal As Integers    ${rc}    0    an S-VID in two groups committed
    Should Contain    ${out}    is also in svlan-group
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/tree.json
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Port Tree Should Hold    ${up}    8000    8    4    2    2
    END
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    16
    Verify No Session Flaps    ${subscribers}
    # The home sessions share olt-100 with the two share subscribers:
    # their streams stop while the shares are read, and DEV-11's and
    # DEV-12's queues then carry the group.
    Stop Session Streams    ${subscribers}    9
    Stop Session Streams    ${subscribers}    10

The S-VLAN Groups Share The Port By Weight
    [Documentation]    QOS-23, QOS-24 (TR-101 R-196, R-200: the S-VID
    ...    group tier with its weight): with every share subscriber
    ...    saturating, the sum of each group's down streams is 50, 25
    ...    and 25 percent of the 8 Mbit/s port within 5 points (the
    ...    groups' rates, 6, 3 and 3, oversubscribe the port, so the
    ...    weights 2, 1, 1 decide).
    Group Share Should Be    ${olt-100}    50
    Group Share Should Be    ${olt-200}    25
    Group Share Should Be    ${olt-300}    25

The Subscribers Share Their Group By Rate
    [Documentation]    QOS-23, QOS-24 (TR-101 R-201 to R-203: the
    ...    session tier under its group): DEV-11 at 2 Mbit/s and DEV-12
    ...    at 8 under olt-100's 4 Mbit/s share arrive at 10 and 40
    ...    percent of the port, and the four 4 Mbit/s subscribers under
    ...    olt-200 and olt-300 at 12.5 each, within 4 points (the DRR
    ...    quantum is a millisecond of the subscriber's rate).
    Share Should Be    DEV-11    10    4
    Share Should Be    DEV-12    40    4
    FOR    ${dev}    IN    @{olt-200}    @{olt-300}
        Share Should Be    ${dev}    12.5    4
    END

A Group Rate Change Is One Hitless Upsert
    [Documentation]    QOS-41, rule 12 (ADR 0060 point 5): olt-200 at 1
    ...    Mbit/s (below its 2 Mbit/s share of the port, so the group's
    ...    own shaper binds) moves its two subscribers to 500 kbit/s each
    ...    with no session touched (the schedulers' pool indices kept, no
    ...    flap), and the tree's rate back restores the shares.
    ${before} =    IPoE Session Scheduler In VPP    ${up1}    ${BY-USER}[DEV-2][ip]
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/tree-group-rate.json
    FOR    ${dev}    IN    @{olt-200}
        Share Should Be    ${dev}    6.25    3
    END
    ${after} =    IPoE Session Scheduler In VPP    ${up1}    ${BY-USER}[DEV-2][ip]
    Should Be Equal    ${before}[index]    ${after}[index]    the scheduler was re-made
    Verify No Session Flaps    ${subscribers}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/tree.json
    Group Share Should Be    ${olt-200}    25

A Switchover To up2 Keeps The Shares
    [Documentation]    QOS-6, QOS-7, rule 10: the backup holds the same
    ...    tree, so with the group active on up2 the shares hold at the
    ...    receivers with the streams running.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Group Share Should Be    ${olt-100}    50
    Group Share Should Be    ${olt-200}    25
    Share Should Be    DEV-12    40    4
    ${t} =    Port Trees In VPP    ${up2}
    Should Be True    ${t}[0][groups][0][active]    up2's olt-100 is idle after the switchover: ${t}

A Switchover Back To up1 Keeps The Shares
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Group Share Should Be    ${olt-100}    50
    Group Share Should Be    ${olt-300}    25
    Share Should Be    DEV-11    10    4
    Verify No Session Flaps    ${subscribers}

The Tree Drains On Teardown
    [Documentation]    The share subscribers' streams stop: the groups
    ...    and the port show nothing active and no buffer held.
    FOR    ${n}    IN    2    3    5    6    11    12
        Stop Session Streams    ${subscribers}    ${n}
    END
    Wait Until Keyword Succeeds    30s    2s    Port Tree Should Be Idle    ${up1}

The Port Tree Is Removed Hitlessly
    [Documentation]    ADR 0060 point 5 (the hitless classification):
    ...    the container deleted on both members, every session stays,
    ...    the schedulers return to their own owners, and the earlier
    ...    cases' rates are unchanged by it.
    FOR    ${up}    IN    up-lab-1    up-lab-2
        Delete CP Config Should Succeed    ${cp}    /user-planes/user-plane[name=${up}]/ports/port[name=access0]/qos
    END
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Port Tree Should Be Gone    ${up}
    END
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    16
    FOR    ${n}    IN    2    3    5    6    9    10    11    12
        Start Session Streams    ${subscribers}    ${n}
    END
    Rate Should Be    DEV-9    down    ${${shaped} - ${voice}}
    Rate Should Be    DEV-12    down    ${8000000 - ${voice}}
    Verify No Session Flaps    ${subscribers}

*** Keywords ***
Deploy QoS Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy QoS Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    32-ipoe-qos    ${cover-nodes}

Rate Should Be
    [Documentation]    The session's stream that way arrives within the
    ...    tolerance of the rate, waited for (a change takes a report
    ...    interval of bngblaster's to settle).
    [Arguments]    ${dev}    ${direction}    ${bps}
    ${flow} =    Set Variable    ${FLOWS}[${dev}][${direction}]
    ${low} =    Evaluate    int(${bps} * (1 - ${tolerance}))
    ${high} =    Evaluate    int(${bps} * (1 + ${tolerance}))
    Wait For Stream Flow Rate Within    ${subscribers}    ${flow}    ${low}    ${high}

Downstream Frames With TOS
    [Documentation]    Frames toward the address with the TOS byte seen
    ...    at the subscriber side (tcpdump in bngblaster's namespace from
    ...    the host), counted over a short capture.
    [Arguments]    ${ip}    ${tos}
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${subscribers}
    Should Be Equal As Integers    ${rc}    0    ${pid}
    # The frames carry the circuit's two tags (vlan and vlan); the
    # escaped = keeps Robot from reading the filter as a named argument.
    ${result} =    Run Process    sudo    nsenter    -t    ${pid}    -n    timeout    5    tcpdump    -i    eth1    -nn    -c    200
    ...    vlan and vlan and dst host ${ip} and ip[1] & 0xfc \= ${tos}    timeout=20s
    Log    ${result.stderr}
    ${n} =    Get Line Count    ${result.stdout}
    RETURN    ${n}

Scheduler Block Should Count
    [Documentation]    The session's counters block carries the scheduler
    ...    with the profile, the rate and four classes, best effort
    ...    having sent and dropped and voice having sent.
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

Counters Should Carry No Qos Block
    [Documentation]    The session's state has a counters block, from
    ...    its forwarding member's report, and no qos block in it.
    [Arguments]    ${id}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Subscriber Block    ${state}    counters
    ${qos} =    Evaluate    [k for k in $counters if k.endswith('qos')]
    Should Be Empty    ${qos}    an open session carries a qos block: ${counters}

Qos Block Should Count
    [Documentation]    The session's counters block carries both
    ...    directions' policer names and counts packets on each.
    [Arguments]    ${id}    ${up-name}    ${down-name}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${counters} =    Subscriber Block    ${state}    counters
    ${qos} =    Subscriber Block    ${counters}    qos
    Should Be Equal    ${qos}[upstream][policer]    ${up-name}
    Should Be Equal    ${qos}[downstream][policer]    ${down-name}
    Should Be True    int(${qos}[upstream][conform-packets]) > 0 and int(${qos}[upstream][violate-packets]) > 0    ${qos}
    Should Be True    int(${qos}[downstream][conform-packets]) > 0    ${qos}

Share Should Be
    [Documentation]    The subscriber's down stream arrives at the share
    ...    of the 8 Mbit/s port in percent, within the points given, the
    ...    voice stream's 80 kbit/s counted toward the share (it rides
    ...    the same scheduler ahead of the bulk).
    [Arguments]    ${dev}    ${percent}    ${points}
    ${flow} =    Set Variable    ${FLOWS}[${dev}][down]
    ${low} =    Evaluate    int(${port} * (${percent} - ${points}) / 100 - ${voice})
    ${high} =    Evaluate    int(${port} * (${percent} + ${points}) / 100)
    Wait For Stream Flow Rate Within    ${subscribers}    ${flow}    ${low}    ${high}

Group Share Should Be
    [Documentation]    The sum of the group's subscribers' down streams
    ...    arrives at the share of the port in percent within 5 points,
    ...    their voice streams counted toward it.
    [Arguments]    ${devs}    ${percent}
    ${low} =    Evaluate    int(${port} * (${percent} - 5) / 100 - ${voice} * len($devs))
    ${high} =    Evaluate    int(${port} * (${percent} + 5) / 100)
    Wait Until Keyword Succeeds    40s    2s    Group Rate Should Be Within    ${devs}    ${low}    ${high}

Group Rate Should Be Within
    [Arguments]    ${devs}    ${low}    ${high}
    ${sum} =    Set Variable    ${0}
    FOR    ${dev}    IN    @{devs}
        ${info} =    Stream Flow Rate    ${subscribers}    ${FLOWS}[${dev}][down]
        ${sum} =    Evaluate    ${sum} + ${info}[rx-bps-l3]
    END
    Should Be True    ${low} <= ${sum} <= ${high}    the group's down streams sum to ${sum}, want ${low} to ${high}

Port Tree Should Hold
    [Documentation]    The member's one port tree at the rate in kbps
    ...    with the schedulers attached in all and per group.
    [Arguments]    ${up}    ${rate}    ${attached}    @{per_group}
    ${trees} =    Port Trees In VPP    ${up}
    Length Should Be    ${trees}    1    ${trees}
    ${t} =    Set Variable    ${trees}[0]
    Should Be Equal As Integers    ${t}[rate]    ${rate}    ${t}
    Should Be Equal As Integers    ${t}[attached]    ${attached}    ${t}
    ${got} =    Evaluate    [g['attached'] for g in $t['groups']]
    ${want} =    Evaluate    [int(x) for x in $per_group]
    Should Be Equal    ${got}    ${want}    ${t}

Port Tree Should Be Idle
    [Arguments]    ${up}
    ${trees} =    Port Trees In VPP    ${up}
    Should Be True    not ${trees}[0][active]    the port is active: ${trees}
    ${groups} =    Set Variable    ${trees}[0][groups]
    FOR    ${g}    IN    @{groups}
        Should Be True    not ${g}[active]    a group is active: ${trees}
    END

Port Tree Should Be Gone
    [Arguments]    ${up}
    ${trees} =    Port Trees In VPP    ${up}
    Length Should Be    ${trees}    0    ${trees}
    ${out} =    Execute VPP Command    ${up}    show bng_qos schedulers
    Should Not Contain    ${out}    tree:    a scheduler is still attached: ${out}
