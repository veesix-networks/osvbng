# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Subscriber load balancing by resilience group (ADR 0065, work package
7; research/load-balancing.md LB-4, LB-7, LB-8, LB-15, LB-18, LB-25;
TR-459 4.4.3, 4.4.8, R-71, R-74): two user planes share one access
handoff, the common small-ISP shape, and both forward in normal
operation. One N:1 circuit on the shared port is in two groups, srg-1
active on up1 and srg-2 active on up2. The CP's Place stage puts each
new session in the group whose active member holds the fewest sessions,
so bngblaster's six subscribers land three and three; a session's
address comes from its own group's pool, its gateway is its own
group's, both members hold every session, and each member forwards the
half it is active for.

The groups are `placement BALANCED` and name no active member (ADR
0065 points 6 and 7 as amended on 2026-11-26, vbng #486; LB-9, LB-19,
LB-20, LB-24): the CP writes one per group, on opposite members, as a
generation of cp:access. Then, on the six established sessions and
with none of them renegotiated: the operator's switchover of one group
both ways, which the other group does not see; the active member of
one group stopped dead, which promotes that group only (R-174, ADR
0046 point 2); the rebalance action after its return, which moves one
group back; a third user plane joining both groups as a backup that a
rebalance gives nothing while the two groups are spread, and one group
while a member is away; the operator's own active-member standing on a
balanced group.

The topology is tests/03's with a third user plane: the members on a
Linux bridge with the subscribers, an FRR core that all three peer
with, the pools riding their groups as SrgPrefixes so the core's best
path for each pool is the member active for its group. up3 is routed
from the start; its access port and its membership of the groups are
what a case commits, and the suite's last cases take them out again
and put each group back on its first member, so a second run on a
standing lab starts where the first did (ADR 0063).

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

Suite Setup         Deploy Load Balancing Lab
Suite Teardown      Destroy Load Balancing Lab

*** Variables ***
${lab-name}         osvbng-load-balancing
${lab-file}         ${CURDIR}/43-load-balancing.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${up3}              clab-${lab-name}-up3
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${pppoe-subscribers}    clab-${lab-name}-pppoe-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2 up3
${session-count}    6
${per-group}        3
${vmac-1}           02:00:5e:00:01:01
${vmac-2}           02:00:5e:00:01:02
${gateway-1}        10.1.1.1
${gateway-2}        10.1.2.1
${pool-1}           10.1.1.0/24
${pool-2}           10.1.2.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${lo-up3}           10.254.0.3
${local-1}          192.0.2.1
${local-1-v6}       2001:db8:69::1
${local-2}          192.0.2.2
${link-up1}         10.100.1.1
${link-up2}         10.100.2.1
${link6-up1}        2001:db8:ffff:1::1
${link6-up2}        2001:db8:ffff:2::1
${sm-counters}      /subscriber-management/statistics/state/counters
${groups}           /access/resilience-groups
${rebalance}        /access/resilience-groups/rebalance

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    Wait For UP Attached    ${up3}

Configuration Commits Over gNMI
    [Documentation]    ADR 0065 points 2, 5 and 6: a second group on the
    ...    port, the circuit in both (no resilience-groups leaf: every
    ...    group of its port), the subscriber profile naming one pool
    ...    per group, and both groups balanced with no active member.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For Audit Clean    ${cp}    up-lab-3

The CP Wrote Each Group's Active Member On Opposite Members
    [Documentation]    LB-8, LB-24 (ADR 0065 point 6; TR-459 R-74): the
    ...    groups were committed balanced and without an active member,
    ...    so the CP chose one for each as one generation of cp:access.
    ...    With no session anywhere the tie goes to the member active
    ...    for the fewest groups, then the first name: srg-1 on up1 and
    ...    srg-2 on up2. On a standing lab the leaves are what the
    ...    suite's last cases left, the same.
    Wait Until Keyword Succeeds    30s    1s
    ...    Active Member Should Be    srg-1    up-lab-1
    Active Member Should Be    srg-2    up-lab-2
    Log Line Present    ${cp}    "msg":"balanced active member written"    "moves":"srg-1 active on up-lab-1, srg-2 active on up-lab-2"
    Log Line Present    ${cp}    "msg":"configuration committed"    "principal":"cp:access"

Each Member Is Active For One Group And Backup For The Other
    [Documentation]    LB-3 (TR-459 4.4.4): a user plane is active for
    ...    one set of groups and backup for another at the same time,
    ...    which is how the capacity of both is used.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-2
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    srg=srg-2

Both Members Peer With The Core And Each Pool Follows Its Group
    [Documentation]    LB-16 (TR-459 R-135): each group's pool is
    ...    advertised by both members and the core's best path is the
    ...    member active for that group, so the downstream of each half
    ...    of the subscribers arrives at the member that forwards it.
    Wait For OSPF Full Neighbors On Core    ${core}    3
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait For Core BGP Peer Established    ${core}    ${lo-up3}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-1}    ${lo-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo-up2}

# --- The group's local address (ADR 0069, vbng #556) ---

Each Group's Local Address Is Held By Both Members Whatever Their State
    [Documentation]    ADR 0069 point 2: every member of a group owns
    ...    the group's local address, active or backup. bng_srg holds
    ...    it on both members, and each member answers for it when the
    ...    core sends to it through that member's own link, the backup
    ...    one included, where no route points. The IPv6 address of
    ...    srg-1 is held and answered the same way.
    FOR    ${up}    IN    ${up1}    ${up2}
        Member Should Own Local Address    ${up}    srg-1    ${local-1}
        Member Should Own Local Address    ${up}    srg-1    ${local-1-v6}
        Member Should Own Local Address    ${up}    srg-2    ${local-2}
    END
    FOR    ${via}    ${via6}    IN
    ...    ${link-up1}    ${link6-up1}
    ...    ${link-up2}    ${link6-up2}
        Core Ping Through Should Answer    ${core}    ${local-1}    ${via}
        Core Ping Through Should Answer    ${core}    ${local-2}    ${via}
        Core Ping Through Should Answer    ${core}    ${local-1-v6}    ${via6}
    END

The Core's Best Path For A Group's Address Is Its Active Member's
    [Documentation]    ADR 0069 point 2: the host route is advertised by
    ...    the group's state with the address's policies, as the group's
    ...    pool is, and with no blackhole static on either member. Both
    ...    members advertise it (advertise-when-backup), the active one
    ...    is the core's best path, and the address answers by the
    ...    core's own routes.
    FOR    ${address}    ${lo}    IN
    ...    ${local-1}    ${lo-up1}
    ...    ${local-2}    ${lo-up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${address}/32    ${lo}
        Core Path Count Should Be    ${core}    ${address}/32    2
        Core Ping Should Answer    ${core}    ${address}
    END
    FOR    ${up}    IN    ${up1}    ${up2}
        ${routes} =    Docker Exec Should Succeed    ${up}    vtysh -c "show running-config"
        Should Not Contain    ${routes}    ip route ${local-1}/32    ${up} holds a static for the group's address
        Should Not Contain    ${routes}    ip route ${local-2}/32    ${up} holds a static for the group's address
    END

# --- Placement ---

Subscribers Are Split Between The Groups By The Rule
    [Documentation]    LB-7, LB-8 (TR-459 R-71, R-74; ADR 0065 point
    ...    3): six subscribers on one N:1 circuit come online and the
    ...    Place stage puts each in the group whose active member is
    ...    active for the fewest sessions, ties by group name, so three
    ...    land in each group, each forwarded by its group's active
    ...    member, and the session-count list says so.
    # Counted from here: the CP's counters and log outlive an earlier
    # run of the suite on a standing lab (ADR 0063).
    ${dropped_before} =    Counter Of    ${cp}    ${sm-counters}    punts-dropped-not-the-groups-active
    ${committed_before} =    Count Log Lines    ${cp}    "msg":"session committed"
    Set Suite Variable    ${dropped_before}
    Set Suite Variable    ${committed_before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    Every Subscriber Should Read    ${cp}    status    ESTABLISHED    ${session-count}
    ${split} =    Subscribers By Group    ${cp}
    Log    ${split}    console=yes
    Length Should Be    ${split}[srg-1]    ${per-group}    srg-1 holds ${split}[srg-1]
    Length Should Be    ${split}[srg-2]    ${per-group}    srg-2 holds ${split}[srg-2]
    FOR    ${row}    IN    @{split}[srg-1]
        Should Be Equal    ${row}[member]    up-lab-1    a session of srg-1 is forwarded by ${row}[member]
    END
    FOR    ${row}    IN    @{split}[srg-2]
        Should Be Equal    ${row}[member]    up-lab-2    a session of srg-2 is forwarded by ${row}[member]
    END

Each Session's Address Is Its Group's Pool's
    [Documentation]    LB-15 (TR-459.2 3.3.3; ADR 0065 point 5): the
    ...    subscriber profile names one pool per group and the Address
    ...    stage allocates from the one bound to the session's group,
    ...    so a session's address lies in the prefix its own group's
    ...    active member advertises.
    ${split} =    Subscribers By Group    ${cp}
    FOR    ${row}    IN    @{split}[srg-1]
        Should Start With    ${row}[ip]    10.1.1.    a session of srg-1 holds ${row}[ip]
    END
    FOR    ${row}    IN    @{split}[srg-2]
        Should Start With    ${row}[ip]    10.1.2.    a session of srg-2 holds ${row}[ip]
    END
    Pool Should Hold    ${cp}    ipv4-pool    homes-1    ${per-group}    87
    Pool Should Hold    ${cp}    ipv4-pool    homes-2    ${per-group}    87

Every Session Is On Both Members With Its Group's Virtual MAC
    [Documentation]    LB-2, LB-21 (TR-459 4.4.3, R-132; rule 10): a
    ...    placed session is projected to every member of its group,
    ...    and on each member its local MAC is its own group's virtual
    ...    MAC, whichever state the group has there (4.4.6).
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait For Sessions In VPP    ${up}    ${per-group}    prefix=10.1.1
        Wait For Sessions In VPP    ${up}    ${per-group}    prefix=10.1.2
    END
    ${split} =    Subscribers By Group    ${cp}
    FOR    ${up}    IN    ${up1}    ${up2}
        ${macs} =    Session Local MACs In VPP    ${up}
        FOR    ${row}    IN    @{split}[srg-1]
            Should Be Equal    ${macs}[${row}[ip]]    ${vmac-1}    ${row}[ip] of srg-1 on ${up}
        END
        FOR    ${row}    IN    @{split}[srg-2]
            Should Be Equal    ${macs}[${row}[ip]]    ${vmac-2}    ${row}[ip] of srg-2 on ${up}
        END
    END

Both Members Forward Their Half
    [Documentation]    The point of the work package: with one handoff
    ...    and two user planes, both forward. Every session's traffic
    ...    flows both ways, each member counts the upstream of the
    ...    sessions of the group it is active for, and nothing of the
    ...    group it is backup for (a session is active on one member,
    ...    its group's: TR-459 4.4 items 2 and 3, LB-1).
    ${own1} =    Upstream Packets Of Pool    ${up1}    10.1.1
    ${other1} =    Upstream Packets Of Pool    ${up1}    10.1.2
    ${own2} =    Upstream Packets Of Pool    ${up2}    10.1.2
    ${other2} =    Upstream Packets Of Pool    ${up2}    10.1.1
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=2
    Sleep    2s    two seconds of traffic, which the counts by pool below are read after
    ${n} =    Upstream Packets Of Pool    ${up1}    10.1.1
    Should Be True    ${n} > ${own1}    up1 forwarded nothing of srg-1 (${n}, was ${own1})
    ${n} =    Upstream Packets Of Pool    ${up2}    10.1.2
    Should Be True    ${n} > ${own2}    up2 forwarded nothing of srg-2 (${n}, was ${own2})
    ${n} =    Upstream Packets Of Pool    ${up1}    10.1.2
    Should Be Equal As Integers    ${n}    ${other1}    up1 forwarded upstream of srg-2, the group it is backup for
    ${n} =    Upstream Packets Of Pool    ${up2}    10.1.1
    Should Be Equal As Integers    ${n}    ${other2}    up2 forwarded upstream of srg-1, the group it is backup for
    Verify No Session Flaps    ${subscribers}

The Other Member's Punts Were Dropped And Never Answered
    [Documentation]    LB-25 (ADR 0065 point 3): both members are active
    ...    for a group of the port, so both punt a subscriber's
    ...    broadcast; the CP answers through the session's group's
    ...    active member and drops the other member's copy of a placed
    ...    subscriber's frame, counted. Every subscriber holds exactly
    ...    one lease and established once.
    ${dropped} =    Counter Of    ${cp}    ${sm-counters}    punts-dropped-not-the-groups-active
    Should Be True    ${dropped} > ${dropped_before}    no punt from the other member was dropped (${dropped}, was ${dropped_before})
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    ${session-count}    ${committed} sessions committed for ${session-count} subscribers
    Sessions Flapped Should Be    ${subscribers}    0

A Placed Session Keeps Its Group Across Its Renewals
    [Documentation]    ADR 0065 point 3, the record-first rule (rfc2131
    ...    4.4.5 RENEWING; DH4-29): the lease is 60 s with T1 at 15 s, so
    ...    within twenty seconds every subscriber has renewed; each is
    ...    answered from its own record, in its own group, with its own
    ...    address, and nothing moves.
    [Tags]    slow
    ${before} =    Subscribers By Group    ${cp}
    Sleep    20s    twenty seconds in which no session may change its group
    ${after} =    Subscribers By Group    ${cp}
    Should Be Equal    ${before}    ${after}    a renewal moved a session
    Verify No Session Flaps    ${subscribers}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=2

Each Member Advertises The Address Of Every Session It Is Active For
    [Documentation]    ADR 0118 (osvbng #585, OFR-1, OFR-2): with both
    ...    groups' subscriber-routes set and the members redistributing
    ...    SUBSCRIBER, the core holds every session's /32, each from the
    ...    member its own group is active on and from no other: the
    ...    sessions balanced over the two members are each advertised
    ...    from the one that holds them, PPPoE as IPoE. Four PPPoE
    ...    sessions join the six IPoE ones and are placed two and two.
    ...    Unset again, every /32 leaves and the groups' pools are what
    ...    the core holds, as before; the PPPoE sessions end, so the cases
    ...    after see the six IPoE sessions they rely on.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-on.json
    Start BNG Blaster In Background    ${pppoe-subscribers}
    Wait For Sessions Established    ${pppoe-subscribers}    4
    ${split} =    Subscribers By Group    ${cp}
    Length Should Be    ${split}[srg-1]    5    srg-1 holds ${split}[srg-1]
    Length Should Be    ${split}[srg-2]    5    srg-2 holds ${split}[srg-2]
    FOR    ${row}    IN    @{split}[srg-1]
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path From    ${core}    ${row}[ip]/32    ${lo-up1}
        Core Should Hold No Path From    ${core}    ${row}[ip]/32    ${lo-up2}
    END
    FOR    ${row}    IN    @{split}[srg-2]
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path From    ${core}    ${row}[ip]/32    ${lo-up2}
        Core Should Hold No Path From    ${core}    ${row}[ip]/32    ${lo-up1}
    END
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-off.json
    FOR    ${row}    IN    @{split}[srg-1]    @{split}[srg-2]
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Prefix Should Be Absent    ${core}    ${row}[ip]/32
    END
    Stop BNG Blaster    ${pppoe-subscribers}
    Wait Until Keyword Succeeds    60s    2s
    ...    Session Count Over gNMI Should Be    ${cp}    ${session-count}
    Verify No Session Flaps    ${subscribers}

# --- The active member by policy (vbng #486) ---

A Switchover Of One Group Is Hitless And The Other Group Does Not See It
    [Documentation]    LB-19, LB-20 (TR-459 4.4.5 trigger 1, 4.5.47.2;
    ...    rule 10): the operator writes srg-2's active member, which a
    ...    balanced group takes as the directed switchover. Its three
    ...    sessions move to up1 and back within a second each way; the
    ...    three of srg-1 lose nothing, srg-1's states do not move and
    ...    the core's entry for its pool is not touched; nobody
    ...    renegotiates.
    ${own} =    Blaster Sessions Of Pool    10.1.2.
    ${other} =    Blaster Sessions Of Pool    10.1.1.
    Length Should Be    ${own}    ${per-group}
    Length Should Be    ${other}    ${per-group}
    ${entry} =    Core Prefix Entry    ${pool-1}
    FOR    ${to}    ${from}    ${lo}    IN
    ...    up-lab-1    up-lab-2    ${lo-up1}
    ...    up-lab-2    up-lab-1    ${lo-up2}
        ${own_before} =    Session Losses    ${own}
        ${other_before} =    Session Losses    ${other}
        ${file} =    Set Variable If    '${to}' == 'up-lab-1'    srg-2-up1.json    srg-2-up2.json
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/${file}
        Wait For SRG State    ${cp}    ${to}    ACTIVE    srg=srg-2
        Wait For SRG State    ${cp}    ${from}    BACKUP    srg=srg-2
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo}
        Wait Until Keyword Succeeds    30s    1s
        ...    Group Should Be Forwarded By    srg-2    ${to}
        Sleep    5s    traffic after the move, so a loss that came with it is in the count
        Session Losses Since Should Be Within    ${own}    ${own_before}    10
        Session Losses Since Should Be Within    ${other}    ${other_before}    0
        SRG State Should Be    ${cp}    up-lab-1    ACTIVE    srg-1
        SRG State Should Be    ${cp}    up-lab-2    BACKUP    srg-1
        Group Should Be Forwarded By    srg-1    up-lab-1
        ${now} =    Core Prefix Entry    ${pool-1}
        Should Be Equal    ${now}    ${entry}    the core's entry for srg-1's pool moved with srg-2's switchover
        Verify No Session Flaps    ${subscribers}
    END

A Group's Local Address Moves With A Switchover In Both Directions
    [Documentation]    ADR 0069 points 2 and 5 (rule 10): the operator
    ...    moves srg-2 to up1 and back. Each way the core's best path
    ...    for srg-2's address becomes the new active member's and the
    ...    address answers by the core's routes; both members hold the
    ...    address throughout, since nothing in bng_srg follows the
    ...    state; the core's entry for srg-1's address is not touched.
    ${entry} =    Core Prefix Entry    ${local-1}/32
    FOR    ${to}    ${from}    ${lo}    IN
    ...    up-lab-1    up-lab-2    ${lo-up1}
    ...    up-lab-2    up-lab-1    ${lo-up2}
        ${file} =    Set Variable If    '${to}' == 'up-lab-1'    srg-2-up1.json    srg-2-up2.json
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/${file}
        Wait For SRG State    ${cp}    ${to}    ACTIVE    srg=srg-2
        Wait For SRG State    ${cp}    ${from}    BACKUP    srg=srg-2
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${local-2}/32    ${lo}
        Core Path Count Should Be    ${core}    ${local-2}/32    2
        Core Ping Should Answer    ${core}    ${local-2}
        Member Should Own Local Address    ${up1}    srg-2    ${local-2}
        Member Should Own Local Address    ${up2}    srg-2    ${local-2}
        Core Best Path Should Be From    ${core}    ${local-1}/32    ${lo-up1}
        ${now} =    Core Prefix Entry    ${local-1}/32
        Should Be Equal    ${now}    ${entry}    the core's entry for srg-1's address moved with srg-2's switchover
    END

The Active Member Of One Group Stopped Dead Promotes That Group Only
    [Documentation]    LB-9, LB-17 (TR-459 R-72, R-174, 4.4.5 trigger 2;
    ...    ADR 0046 point 2; rule 10): up2 stops where it stands. The
    ...    Promoter acts on a balanced group as on a pinned one: srg-2,
    ...    the group up2 was active for, is promoted to up1 in one
    ...    generation and srg-1 is left alone; every session forwards
    ...    through up1 and none renegotiates. up2 boots and comes back
    ...    backup for both: nothing reverts on its return. RSV-26: its
    ...    restore takes srg-2 from the CP's sync, not from its mirror,
    ...    so it never reports srg-2 active and never announces it.
    ...    SWR-1, SWR-9 (ADR 0066 point 1): back with its dataplane and
    ...    before its OSPF and BGP have converged it reports both
    ...    groups NOT_READY, which is what the next case's rebalance
    ...    is held by.
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    ${unready} =    Count Log Lines    ${cp}    "logical_up":"up-lab-2"    srg-2=BACKUP/NOT_READY
    Stop Member    ${up2}
    ${reports}    ${announces} =    Group Claims    ${cp}    ${up2}    up-lab-2    srg-2
    TRY
        Wait For New Log Line    ${cp}    "msg":"promoted on member loss"    ${promotions}    60s
        Wait For SRG State    ${cp}    up-lab-1    ACTIVE    srg=srg-2
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo-up1}
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${session-count}
        Verify No Session Flaps    ${subscribers}
        ${after} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
        ${n} =    Evaluate    ${after} - ${promotions}
        Should Be Equal As Integers    ${n}    1    ${n} groups were promoted for one group's active member
        Log Line Present    ${cp}    "msg":"promoted on member loss"    "srg":"srg-2","active_member":"up-lab-1","was":"up-lab-2"
        Active Member Should Be    srg-1    up-lab-1
        Active Member Should Be    srg-2    up-lab-1
    FINALLY
        Boot Stopped Member    ${up2}
    END
    Wait For New Dataplane Epoch    ${up2}    ${epochs}    90s
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    90s    srg=srg-1
    Member Returned Without Claiming The Group    ${cp}    ${up2}    up-lab-2    srg-2    ${reports}    ${announces}
    ${now} =    Count Log Lines    ${cp}    "logical_up":"up-lab-2"    srg-2=BACKUP/NOT_READY
    Should Be True    ${now} > ${unready}    up-lab-2 never reported srg-2 NOT_READY on its return
    Active Member Should Be    srg-2    up-lab-1
    Verify No Session Flaps    ${subscribers}

A Rebalance After The Member Returns Moves One Group Back
    [Documentation]    LB-9, LB-19 (ADR 0065 point 7; TR-459 4.4.5
    ...    trigger 1): up2 is back and carries nothing until the
    ...    operator says so. The rebalance action reads srg-1 first: a
    ...    tie, so it stays on up1; then srg-2, for which up2 carries no
    ...    session against up1's three, so it moves. One generation of
    ...    cp:access names the move, the action's output names the
    ...    group, the move is the hitless switchover and srg-1 does not
    ...    see it. A second rebalance has nothing to gain and writes
    ...    nothing.
    ...    SWR-7, SWR-8 (vbng #496, ADR 0066 point 3): the rebalance is
    ...    issued the moment up2's dataplane is back, with nothing
    ...    waiting on the core's routing. While up2 reports NOT_READY
    ...    the rule passes it over and the rebalance moves nothing; the
    ...    first one after its OSPF and BGP have converged moves srg-2,
    ...    inside the one-second budget (the same move cost 2.4 s of
    ...    upstream before the member said whether it was ready). The
    ...    member's restore is part of its readiness, so its sessions
    ...    are in its dataplane by then.
    ${own} =    Blaster Sessions Of Pool    10.1.2.
    ${other} =    Blaster Sessions Of Pool    10.1.1.
    ${own_before} =    Session Losses    ${own}
    ${other_before} =    Session Losses    ${other}
    ${rebalanced} =    Count Log Lines    ${cp}    "msg":"rebalanced"
    ${idle} =    Count Log Lines    ${cp}    "msg":"rebalance moved nothing"
    ${out} =    Wait Until Keyword Succeeds    60s    1s
    ...    Rebalance Should Move    srg-2
    ${held} =    Count Log Lines    ${cp}    "msg":"rebalance moved nothing"
    ${held} =    Evaluate    ${held} - ${idle}
    Log    ${held} rebalances moved nothing while up-lab-2 was not ready    console=yes
    Wait For Sessions In VPP    ${up2}    ${per-group}    prefix=10.1.1    timeout=5s
    Wait For Sessions In VPP    ${up2}    ${per-group}    prefix=10.1.2    timeout=5s
    Dictionary Should Contain Key    ${out}    generation    the output names no generation: ${out}
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-2
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    srg=srg-2
    Active Member Should Be    srg-2    up-lab-2
    Active Member Should Be    srg-1    up-lab-1
    Wait For New Log Line    ${cp}    "msg":"rebalanced"    ${rebalanced}    10s
    Log Line Present    ${cp}    "msg":"rebalanced"    "moves":"srg-2 active on up-lab-2 (was up-lab-1)"
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Group Should Be Forwarded By    srg-2    up-lab-2
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    Session Losses Since Should Be Within    ${own}    ${own_before}    10
    Session Losses Since Should Be Within    ${other}    ${other_before}    0
    Verify No Session Flaps    ${subscribers}
    Rebalance Should Move Nothing

A Third Member Joins Both Groups As A Backup And A Rebalance Gives It Nothing
    [Documentation]    ADR 0065 points 6 and 7 as amended (LB-21, LB-24):
    ...    up3 gets the access port and joins both groups in one commit.
    ...    Its join is a backup joining: every session is installed on
    ...    it with its group's virtual MAC, neither group moves, and a
    ...    rebalance moves nothing either, since both groups are spread
    ...    and a tie stays with the current active member.
    ${written} =    Count Log Lines    ${cp}    "msg":"balanced active member written"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/third-member.json
    Wait For SRG State    ${cp}    up-lab-3    BACKUP    60s    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-3    BACKUP    60s    srg=srg-2
    Wait For Sessions In VPP    ${up3}    ${per-group}    prefix=10.1.1
    Wait For Sessions In VPP    ${up3}    ${per-group}    prefix=10.1.2
    ${split} =    Subscribers By Group    ${cp}
    ${macs} =    Session Local MACs In VPP    ${up3}
    FOR    ${row}    IN    @{split}[srg-1]
        Should Be Equal    ${macs}[${row}[ip]]    ${vmac-1}    ${row}[ip] of srg-1 on up3
    END
    FOR    ${row}    IN    @{split}[srg-2]
        Should Be Equal    ${macs}[${row}[ip]]    ${vmac-2}    ${row}[ip] of srg-2 on up3
    END
    Rebalance Should Move Nothing
    Active Member Should Be    srg-1    up-lab-1
    Active Member Should Be    srg-2    up-lab-2
    ${after} =    Count Log Lines    ${cp}    "msg":"balanced active member written"
    Should Be Equal As Integers    ${after}    ${written}    the join made the CP write an active member
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=2
    Verify No Session Flaps    ${subscribers}

With A Member Away The Third Member Takes A Group At The Rebalance
    [Documentation]    LB-8, LB-9 (TR-459 R-74: the UPs' current load and
    ...    the UPs that are unavailable): up1 stops dead and srg-1 is
    ...    promoted to up2, which now carries both groups. The
    ...    rebalance reads srg-1 first, a tie between up2 and up3 that
    ...    stays with up2, then srg-2, for which up3 carries nothing
    ...    against up2's three: up3 takes srg-2 and forwards sessions
    ...    it was never active for, none of them renegotiated. up1
    ...    boots and is a backup for both.
    ${own} =    Blaster Sessions Of Pool    10.1.2.
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Stop Member    ${up1}
    TRY
        Wait For New Log Line    ${cp}    "msg":"promoted on member loss"    ${promotions}    60s
        Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-1
        Active Member Should Be    srg-1    up-lab-2
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${session-count}
        ${own_before} =    Session Losses    ${own}
        ${out} =    Rebalance Should Move    srg-2
        Wait For SRG State    ${cp}    up-lab-3    ACTIVE    srg=srg-2
        Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-2
        Active Member Should Be    srg-1    up-lab-2
        Active Member Should Be    srg-2    up-lab-3
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo-up3}
        Wait Until Keyword Succeeds    30s    1s
        ...    Group Should Be Forwarded By    srg-2    up-lab-3
        Sleep    5s    traffic after the move, so a loss that came with it is in the count
        Session Losses Since Should Be Within    ${own}    ${own_before}    10
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${session-count}
        Verify No Session Flaps    ${subscribers}
    FINALLY
        Boot Stopped Member    ${up1}
    END
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    90s
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    90s    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    90s    srg=srg-2
    Wait For Sessions In VPP    ${up1}    ${per-group}    prefix=10.1.1
    Wait For Sessions In VPP    ${up1}    ${per-group}    prefix=10.1.2
    Verify No Session Flaps    ${subscribers}

The Operator's Own Active Member Stands On A Balanced Group
    [Documentation]    ADR 0065 point 6 as amended (LB-19): active-member
    ...    written by the operator on a balanced group is the directed
    ...    switchover and the CP does not write over it. Both groups go
    ...    back to their first members in one commit, hitless, which is
    ...    also where a second run on a standing lab starts. The
    ...    operator's own switchover is run as committed whatever the
    ...    member says (ADR 0066 point 4 as amended, vbng #501), so the
    ...    operator reads up1's condition first, up1 having booted in
    ...    the case before.
    Wait For Member Ready    ${cp}    up-lab-1    srg=srg-1
    Wait For Member Ready    ${cp}    up-lab-2    srg=srg-2
    ${written} =    Count Log Lines    ${cp}    "msg":"balanced active member written"
    ${rebalanced} =    Count Log Lines    ${cp}    "msg":"rebalanced"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/actives-back.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-2
    Wait For SRG State    ${cp}    up-lab-3    BACKUP    srg=srg-2
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-1}    ${lo-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-2}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${session-count}
    Sleep    3s    three seconds in which neither group may move
    Active Member Should Be    srg-1    up-lab-1
    Active Member Should Be    srg-2    up-lab-2
    ${n} =    Count Log Lines    ${cp}    "msg":"balanced active member written"
    Should Be Equal As Integers    ${n}    ${written}    the CP wrote over the operator's active member
    ${n} =    Count Log Lines    ${cp}    "msg":"rebalanced"
    Should Be Equal As Integers    ${n}    ${rebalanced}    a rebalance ran that nobody asked for
    Verify No Session Flaps    ${subscribers}

The Third Member Leaves Both Groups And Keeps No Session
    [Documentation]    The member's leave (ADR 0065 point 6): up3 was a
    ...    backup for both groups, so its leaving moves neither; its
    ...    sessions and its groups go with its membership, and its
    ...    access port with the last of them. The lab is as the suite found it.
    Delete CP Config Should Succeed    ${cp}    ${groups}/resilience-group[name=srg-1]/members/member[user-plane=up-lab-3]
    Wait For Sessions Gone From VPP    ${up3}    prefix=10.1.1
    # The last group goes with the port in one commit: a user plane that
    # held the port and was in no group would serve its circuits alone,
    # and is refused (ADR 0149).
    Delete CP Config In One Commit Should Succeed    ${cp}
    ...    ${groups}/resilience-group[name=srg-2]/members/member[user-plane=up-lab-3]
    ...    /user-planes/user-plane[name=up-lab-3]/ports/port[name=access0]
    Wait For Sessions Gone From VPP    ${up3}    prefix=10.1.2
    Active Member Should Be    srg-1    up-lab-1
    Active Member Should Be    srg-2    up-lab-2
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=2
    Verify No Session Flaps    ${subscribers}

# --- The active member isolated, and the held switchover (vbng #501) ---

The Active Member's Core Cut Moves Its Group To The Ready Member
    [Documentation]    SWR-12, SWR-14, SWR-15, SWR-16 (ADR 0067 points
    ...    1, 2 and 6; TR-459 4.4.5 trigger 7, 6.7.6 Table 49, R-118):
    ...    up1's core link is cut on the core router's side with its
    ...    access up and its association up. It reports srg-1 DOWN, a
    ...    core that was connected and is lost, not NOT_READY, and the
    ...    CP promotes srg-1 to up2 under promote-on-isolation in one
    ...    generation. The loss is the routing protocol's own detection
    ...    and the switchover: upstream OSPF's four second dead
    ...    interval, downstream the lab core's nine second BGP hold
    ...    time (its next hop for up1 resolves through the management
    ...    network, ADR 0046), 3.6 to 3.9 s and 7.6 to 7.7 s when the
    ...    case was written, bounded at twelve; srg-2, which up2 was already serving, loses
    ...    nothing, and nobody renegotiates. The link's return reverts
    ...    nothing.
    ${own} =    Blaster Sessions Of Pool    10.1.1.
    ${other} =    Blaster Sessions Of Pool    10.1.2.
    Wait For Member Ready    ${cp}    up-lab-2    srg=srg-1
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on isolation"
    ${own_before} =    Session Losses    ${own}
    ${other_before} =    Session Losses    ${other}
    Cut Core Link    eth1
    TRY
        Wait For New Log Line    ${cp}    "msg":"promoted on isolation"    ${promotions}    30s
        Log Line Present    ${cp}    "msg":"promoted on isolation"    "srg":"srg-1","active_member":"up-lab-2","was":"up-lab-1"
        Log Line Present    ${cp}    "logical_up":"up-lab-1"    srg-1=ACTIVE/DOWN(the default network instance lost its connectivity
        Wait For SRG State    ${cp}    up-lab-2    ACTIVE    srg=srg-1
        Wait For SRG State    ${cp}    up-lab-1    BACKUP    srg=srg-1
        Wait Until Keyword Succeeds    30s    1s
        ...    Group Should Be Forwarded By    srg-1    up-lab-2
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${session-count}
        Sleep    3s    traffic after the move, so a loss that came with it is in the count
        Session Losses Since Should Be Within    ${own}    ${own_before}    120
        Session Losses Since Should Be Within    ${other}    ${other_before}    0
        ${after} =    Count Log Lines    ${cp}    "msg":"promoted on isolation"
        ${n} =    Evaluate    ${after} - ${promotions}
        Should Be Equal As Integers    ${n}    1    ${n} promotions for one group's isolated member
        Active Member Should Be    srg-2    up-lab-2
        Verify No Session Flaps    ${subscribers}
    FINALLY
        Restore Core Link    eth1
    END
    Wait For Member Ready    ${cp}    up-lab-1    srg=srg-1
    Active Member Should Be    srg-1    up-lab-2
    SRG State Should Be    ${cp}    up-lab-1    BACKUP    srg-1

With Both Members' Cores Cut Nothing Moves
    [Documentation]    SWR-17 (ADR 0067 point 3; rule 10): both groups
    ...    are on up2. up1's core is cut first, so it is DOWN for both
    ...    groups, then up2's. Nobody is ready, nothing is promoted and
    ...    no generation is written: the promotions are owed. up2's
    ...    core returns first and its cause is gone, so the owed
    ...    promotions are dropped and both groups stay where they were;
    ...    no session ended through any of it.
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on isolation"
    ${owed} =    Count Log Lines    ${cp}    "msg":"no member ready to promote, the promotion waits for one"    "trigger":"promote-on-isolation"
    ${dropped} =    Count Log Lines    ${cp}    "msg":"owed promotion dropped, its cause no longer holds"
    Cut Core Link    eth1
    TRY
        Wait Until Keyword Succeeds    30s    1s
        ...    Member Condition Should Be    ${cp}    up-lab-1    DOWN    srg-1
        ${generations} =    Count Log Lines    ${cp}    "msg":"configuration committed"
        Cut Core Link    eth2
        TRY
            Wait Until Keyword Succeeds    30s    1s
            ...    Member Condition Should Be    ${cp}    up-lab-2    DOWN    srg-1
            Sleep    5s    both groups' promotions are owed and logged
            ${now} =    Count Log Lines    ${cp}    "msg":"no member ready to promote, the promotion waits for one"    "trigger":"promote-on-isolation"
            Should Be True    ${now} >= ${owed} + 2    the two groups' promotions were not owed (${now}, was ${owed})
            ${after} =    Count Log Lines    ${cp}    "msg":"configuration committed"
            Should Be Equal As Integers    ${after}    ${generations}    a generation was written with nobody ready
            Active Member Should Be    srg-1    up-lab-2
            Active Member Should Be    srg-2    up-lab-2
            SRG State Should Be    ${cp}    up-lab-2    ACTIVE    srg-1
            SRG State Should Be    ${cp}    up-lab-2    ACTIVE    srg-2
        FINALLY
            Restore Core Link    eth2
        END
        Wait For Member Ready    ${cp}    up-lab-2    srg=srg-1
        Wait For Member Ready    ${cp}    up-lab-2    srg=srg-2
        Wait For New Log Line    ${cp}    "msg":"owed promotion dropped, its cause no longer holds"    ${dropped}    30s
    FINALLY
        Restore Core Link    eth1
    END
    Wait For Member Ready    ${cp}    up-lab-1    srg=srg-1
    Wait For Member Ready    ${cp}    up-lab-1    srg=srg-2
    ${after} =    Count Log Lines    ${cp}    "msg":"promoted on isolation"
    Should Be Equal As Integers    ${after}    ${promotions}    a group was promoted with both members isolated
    Active Member Should Be    srg-1    up-lab-2
    Active Member Should Be    srg-2    up-lab-2
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=2
    Verify No Session Flaps    ${subscribers}

An Operator's Switchover Onto A Member That Is Not Ready Is Held And Completes By Itself
    [Documentation]    SWR-5, SWR-18 (ADR 0067 points 7 and 8; TR-459
    ...    6.9.18, 4.5.47.2): up1's BGP session is shut on the core, so
    ...    it could not advertise srg-1's pool, and the operator commits
    ...    srg-1 back to it. The commit is taken and nothing is
    ...    requested: up2 stays active, the CP names the wait and up1's
    ...    reason, and the sessions of srg-1 are still forwarded and
    ...    answered through up2. The lease is 60 s with T1 at 15 s, so
    ...    in twenty seconds every subscriber of srg-1 has renewed
    ...    through the member that holds the role: no punt is dropped
    ...    as the wrong member's and no packet is lost. The session
    ...    returns, up1 reports ready, and the switchover runs by
    ...    itself within a second's loss. The groups are back where the
    ...    suite started them.
    [Tags]    slow
    ${own} =    Blaster Sessions Of Pool    10.1.1.
    ${held} =    Count Log Lines    ${cp}    srg-1 on up-lab-1, held while it is not ready: DOWN
    Core BGP Neighbor    ${lo-up1}    shutdown
    TRY
        Wait Until Keyword Succeeds    30s    1s
        ...    Member Condition Should Be    ${cp}    up-lab-1    DOWN    srg-1
        ${before} =    Session Losses    ${own}
        ${wrong} =    Counter Of    ${cp}    ${sm-counters}    punts-dropped-not-the-groups-active
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/actives-back.json
        Wait For New Log Line    ${cp}    srg-1 on up-lab-1, held while it is not ready: DOWN    ${held}    30s
        Sleep    20s    twenty seconds in which the held group must not move
        # The applied leaf: the commit is taken and not yet applied.
        Active Member Should Be    srg-1    up-lab-2
        SRG State Should Be    ${cp}    up-lab-2    ACTIVE    srg-1
        SRG State Should Be    ${cp}    up-lab-1    BACKUP    srg-1
        Group Should Be Forwarded By    srg-1    up-lab-2
        Session Losses Since Should Be Within    ${own}    ${before}    0
        ${now} =    Counter Of    ${cp}    ${sm-counters}    punts-dropped-not-the-groups-active
        Should Be Equal As Integers    ${now}    ${wrong}    a renewal of the held group was dropped as the wrong member's
        Verify No Session Flaps    ${subscribers}
        ${before} =    Session Losses    ${own}
    FINALLY
        Core BGP Neighbor    ${lo-up1}    no shutdown
    END
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    60s    srg=srg-1
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    srg=srg-1
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool-1}    ${lo-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Group Should Be Forwarded By    srg-1    up-lab-1
    Sleep    3s    traffic after the move, so a loss that came with it is in the count
    Session Losses Since Should Be Within    ${own}    ${before}    10
    Active Member Should Be    srg-1    up-lab-1
    Active Member Should Be    srg-2    up-lab-2
    Verify No Session Flaps    ${subscribers}

The Subscribers Leave And Each Pool Has Its Addresses Back
    [Documentation]    The suite's own subscribers end here, so a second
    ...    run on a standing lab starts from none (ADR 0063): blaster's
    ...    stop releases every lease through its own group's active
    ...    member, every session ends on both members, and each group's
    ...    pool is whole again.
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s
    ...    No Subscribers Over gNMI    ${cp}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait For Sessions Gone From VPP    ${up}    prefix=10.1.1
        Wait For Sessions Gone From VPP    ${up}    prefix=10.1.2
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Pool Should Hold    ${cp}    ipv4-pool    homes-1    0    90
    Pool Should Hold    ${cp}    ipv4-pool    homes-2    0    90

*** Keywords ***
Session Count Over gNMI Should Be
    [Arguments]    ${cp}    ${expected}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${ids}    ${expected}    the cp holds ${ids}

Subscribers By Group
    [Documentation]    The subscribers tree grouped by the session's
    ...    resilience-group: per group a list of rows (id, ip, member),
    ...    sorted by address so two reads compare.
    [Arguments]    ${cp}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${groups} =    Evaluate    {"srg-1": [], "srg-2": []}
    FOR    ${id}    IN    @{ids}
        ${state} =    Subscriber State    ${cp}    ${id}
        ${group} =    Evaluate    next((v for k, v in $state.items() if k.endswith('resilience-group')), '')
        ${ip} =    Evaluate    next((v for k, v in $state.items() if k.endswith('ipv4-address')), '')
        ${member} =    Evaluate    next((v for k, v in $state.items() if k.endswith('forwarding-member')), '')
        ${row} =    Create Dictionary    id=${id}    ip=${ip}    member=${member}
        ${rows} =    Evaluate    sorted($groups.get($group, []) + [$row], key=lambda r: r['ip'])
        Set To Dictionary    ${groups}    ${group}=${rows}
    END
    RETURN    ${groups}

Active Member Should Be
    [Documentation]    The group's applied active-member leaf.
    [Arguments]    ${group}    ${expected}
    ${active} =    State Leaf Or Empty    ${cp}    ${groups}/resilience-group[name=${group}]/state/active-member
    Should Be Equal As Strings    ${active}    ${expected}    ${group} is active on "${active}", want ${expected}

Group Should Be Forwarded By
    [Documentation]    Every session of the group reads the member as
    ...    its forwarding-member, and the group holds its three.
    [Arguments]    ${group}    ${member}
    ${split} =    Subscribers By Group    ${cp}
    Length Should Be    ${split}[${group}]    ${per-group}    ${group} holds ${split}[${group}]
    FOR    ${row}    IN    @{split}[${group}]
        Should Be Equal    ${row}[member]    ${member}    a session of ${group} is forwarded by ${row}[member]
    END

Blaster Sessions Of Pool
    [Documentation]    bngblaster's session ids whose address lies in a
    ...    pool (its first three octets with the dot): the sessions of
    ...    one group, as the oracle numbers them.
    [Arguments]    ${prefix}
    ${ids} =    Create List
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        ${ip} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        IF    $ip is not None and $ip.startswith($prefix)    Append To List    ${ids}    ${id}
    END
    RETURN    ${ids}

Session Losses
    [Documentation]    bngblaster's sequence gaps of the sessions named,
    ...    upstream then downstream per session: the baseline a move is
    ...    measured against.
    [Arguments]    ${ids}
    ${losses} =    Create List
    FOR    ${id}    IN    @{ids}
        FOR    ${direction}    IN    upstream    downstream
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    ${direction}-ipv4-loss
            Append To List    ${losses}    ${loss}
        END
    END
    RETURN    ${losses}

Session Losses Since Should Be Within
    [Documentation]    Each session's flows run at 10 pps, so the gaps
    ...    counted since the baseline bound the outage in tenths of a
    ...    second: 10 is a second, 0 is a session that saw nothing.
    [Arguments]    ${ids}    ${before}    ${bound}
    ${now} =    Session Losses    ${ids}
    FOR    ${i}    ${id}    IN ENUMERATE    @{ids}
        FOR    ${j}    ${direction}    IN ENUMERATE    upstream    downstream
            ${delta} =    Evaluate    $now[2 * ${i} + ${j}] - $before[2 * ${i} + ${j}]
            Log    session ${id} lost ${delta} ${direction} packets across the move    console=yes
            Should Be True    ${delta} <= ${bound}    session ${id} lost ${delta} ${direction} packets across the move, more than ${bound}
        END
    END

Core Prefix Entry
    [Documentation]    What says whether the core's BGP entry for a
    ...    prefix was touched: the table version of the prefix, which
    ...    FRR raises on every change of its paths, and each path's
    ...    peer and local preference. Not a path's lastUpdate: FRR
    ...    derives its epoch from the path's age at the time of the
    ...    show, and it reads a second apart on an untouched path.
    [Arguments]    ${prefix}
    ${t} =    Core JSON    ${core}    show ip bgp ${prefix}
    ${entry} =    Evaluate    [$t.get("version")] + sorted((p.get("peer", {}).get("peerId", ""), p.get("locPrf")) for p in $t.get("paths", []))
    RETURN    ${entry}

Rebalance
    [Documentation]    The operator's rebalance action; returns its
    ...    output with the groups moved as a list under "moved".
    ${out} =    Invoke Action    ${cp}    ${rebalance}    {"message": "tests/43"}
    ${moved} =    Evaluate    next((v for k, v in $out.items() if k.endswith('moved')), [])
    ${result} =    Create Dictionary    moved=${moved}
    ${generation} =    Evaluate    next((v for k, v in $out.items() if k.endswith('generation')), None)
    IF    $generation is not None    Set To Dictionary    ${result}    generation=${generation}
    RETURN    ${result}

Rebalance Should Move
    [Documentation]    The rebalance moves exactly the group named.
    [Arguments]    ${group}
    ${out} =    Rebalance
    ${want} =    Create List    ${group}
    Should Be Equal    ${out}[moved]    ${want}    the rebalance moved ${out}[moved], want ${group} alone
    RETURN    ${out}

Rebalance Should Move Nothing
    ${generations} =    Count Log Lines    ${cp}    "msg":"configuration committed"
    ${out} =    Rebalance
    Should Be Empty    ${out}[moved]    a rebalance with nothing to gain moved ${out}[moved]
    Dictionary Should Not Contain Key    ${out}    generation
    ${after} =    Count Log Lines    ${cp}    "msg":"configuration committed"
    Should Be Equal As Integers    ${after}    ${generations}    a rebalance that moved nothing wrote a generation

Upstream Packets Of Pool
    [Documentation]    The upstream packets bng_ipoe counted on a member
    ...    for the sessions whose address lies in a pool's prefix (its
    ...    first three octets), summed: what the member forwarded for
    ...    one group's subscribers.
    [Arguments]    ${up}    ${prefix}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Replace String    ${prefix}    .    \\.
    ${m} =    Get Regexp Matches    ${out}    client \\S+ ${pattern}\\.\\d+ [^\\n]*\\n[^\\n]*\\n\\s+rx (\\d+) packets    1
    Should Not Be Empty    ${m}    no bng_ipoe session in ${prefix} on ${up}: ${out}
    ${n} =    Evaluate    sum(int(x) for x in ${m})
    RETURN    ${n}

Cut Core Link
    [Documentation]    Sets the core router's interface toward a member
    ...    down: the member's core port loses its link with its access
    ...    port, its management network and so its association up.
    [Arguments]    ${interface}
    Docker Exec Should Succeed    ${core}    ip link set ${interface} down

Restore Core Link
    [Arguments]    ${interface}
    Docker Exec Should Succeed    ${core}    ip link set ${interface} up

Core BGP Neighbor
    [Documentation]    Shuts or restores the core router's BGP session
    ...    to one member ("shutdown", "no shutdown"): the member keeps
    ...    its links and its OSPF and loses the neighbor it advertises
    ...    its pools to.
    [Arguments]    ${neighbor}    ${action}
    ${line} =    Set Variable If    '${action}' == 'shutdown'    neighbor ${neighbor} shutdown    no neighbor ${neighbor} shutdown
    Docker Exec Should Succeed    ${core}    vtysh -c "configure terminal" -c "router bgp 65000" -c "${line}"

Deploy Load Balancing Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Load Balancing Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${pppoe-subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}    ${up3}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    43-load-balancing    ${cover-nodes}
