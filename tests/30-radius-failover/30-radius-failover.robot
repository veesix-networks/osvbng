# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The failure-driven switchover with RADIUS accounting for IPoE, v0 suite
16 ported (16-ha-failover-radius-ipoe; research/radius.md, "Appendix:
the dead member"; ADR 0033 points 7 and 8; ADR 0046 point 4; rule 10):
the 13 topology with five bngblaster DHCP clients authenticated by
RADIUS, their addresses from the Accept's Framed-Pool, which rides the
group beside the profile's pool, interim accounting on the service
profile's interval.

The active member is stopped dead where it stands (SIGSTOP, as a
powered-off node): its heartbeats stop and the CP promotes the backup
on the missed ones (TR-459 4.4.5 trigger 2, tests/20's trigger), the
core's best path for the RADIUS pool follows, every session keeps its
RADIUS address on the new active and every flow forwards again with
sessions-flapped 0. The accounting across the death is what v0 never
asserted: no Start, Stop or Access-Request leaves for a live session,
the interims continue from the new active with the dead member's
forwarding folded from its last report (what it forwarded after that
report, up to one stats interval, is lost for good), and each Stop at
the end counts what the subscriber sent through both members. The dead
member boots with its disk and returns backup: the promotion is never
reverted. The CP-managed move of tests/13 is proved for IPoE beside it,
the group moved back to up1 over gNMI with no RADIUS packet.

The core is the 03 FRR router (ADR 0038 point 13).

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

Suite Setup         Deploy Failover Lab
Suite Teardown      Destroy Failover Lab

*** Variables ***
${lab-name}         osvbng-radius-failover
${lab-file}         ${CURDIR}/30-radius-failover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-rfo
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${radius-pool}      10.1.2.0/24
${radius-prefix}    10.1.2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${vmac}             02:00:5e:00:01:01
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${counters}         /subscriber-management/statistics/state/counters
# Paired with config/subscribers/config.json: five IPoE sessions, IPv4
# only, two flows each, 10 upstream packets a second each. Integers,
# so the inline expressions below multiply, never repeat a string.
${sessions}         ${5}
${flows}            ${2}
${pps}              ${10}
# What the accounting may lose for good, summed over the cases so far
# (A Member's Forwarding Since Its Last Report Is Lost).
${LOSS_ALLOWED}     0
# How long before its Event-Timestamp an interim's counters can have
# been taken (tests/20, #299): the active member's report is at most
# half the 10 s push period old when the interim goes, the plugin dumps
# its counters once a second, and the timestamp is whole seconds.
${REPORT_AGE}       7

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

The Core Routes The RADIUS Pool To The Active Member
    [Documentation]    RT-3, ADR 0038 point 5: a pool the Accept picks
    ...    by Framed-Pool is a group prefix like the profile's; both
    ...    members advertise it and the core prefers the active one.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${radius-pool}    2
    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}

# --- Static: the RADIUS sessions on both members ---

Five RADIUS Subscribers Come Online Through up1 With The Accept's Pool On Both Members
    [Documentation]    Hot standby (SRG-17): each Accept's Framed-Pool
    ...    address is the session's on every member under the group's
    ...    virtual MAC, so a switchover installs and renegotiates
    ...    nothing; one Start each and the one Accounting-On of the
    ...    fresh journal (ADR 0033 point 8) are the counts every case
    ...    holds to.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Sessions In VPP    ${up1}    ${sessions}    prefix=${radius-prefix}
    Wait For Sessions In VPP    ${up2}    ${sessions}    prefix=${radius-prefix}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    ${sessions}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    ${sessions}
    # The accounting username is the remote-id, DEV-<n>, which is
    # blaster's session n: the pairing every counter check below uses.
    ${pairs} =    Evaluate    {s['acct']: int(s['user'].split('-')[1]) for s in $table}
    Set Suite Variable    ${PAIRS}    ${pairs}
    ${accts} =    Evaluate    list($pairs)
    Set Suite Variable    @{ACCTS}    @{accts}
    ${on} =    Radius Event Count    ${freeradius}    Accounting-On
    Should Be Equal As Integers    ${on}    1    the fresh journal sent ${on} Accounting-On
    Set Suite Variable    ${ACCOUNTING_ON}    ${on}
    ${addresses} =    Members Hold The Sessions    ${up1}
    ${on-up2} =    Members Hold The Sessions    ${up2}
    Should Be Equal    ${addresses}    ${on-up2}    the members hold different addresses
    Set Suite Variable    ${ADDRESSES}    ${addresses}

The First Interims Count The Active Member's Forwarding
    [Documentation]    ADR 0033 point 6: the active member's reports are
    ...    the accounting source; each session's first interim carries
    ...    what up1 decapsulated so far.
    The Next Interims Count The Forwarding

# --- The active member dies ---

The Active Member Stopped Dead Promotes up2 On Its Missed Heartbeats
    [Documentation]    TR-459 4.4.5 trigger 2, ADR 0046 point 2 (v0 suite
    ...    16's failure): up1 stops where it stands, its heartbeats with
    ...    it; the CP promotes up2 on the missed ones, the core's best
    ...    path for the RADIUS pool moves, every session keeps its
    ...    RADIUS address on up2 under the virtual MAC and every flow
    ...    forwards again with no session renegotiated.
    ${since} =    Get Time    epoch
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Event Count    ${freeradius}    Start
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    ${records} =    Radius Records    ${freeradius}
    # The interims already written, by session and event time: the
    # epoch has one second's grain, and a first interim of the case
    # before can carry the second this one starts in.
    ${interims} =    Evaluate    {(r['id'], r['event']) for r in $records if r['status'] == 'Interim-Update'}
    ${folds} =    Counter Of    ${cp}    ${counters}    baseline-folds-no-association
    ${folds-bound} =    Counter Of    ${cp}    ${counters}    baseline-folds-without-answer
    ${queries-failed} =    Counter Of    ${cp}    ${counters}    stats-query-failures
    Set Suite Variable    ${BEFORE_DEATH}    ${{ {'at': $since, 'requests': $requests, 'starts': $starts, 'stops': $stops, 'interims': $interims, 'folds': $folds, 'folds-bound': ${folds-bound}, 'queries-failed': ${queries-failed}} }}
    Stop Member    ${up1}
    Wait For New Log Line    ${cp}    "msg":"promoted on member loss"    ${promotions}    30s
    Log Line Present    ${cp}    "msg":"promoted on member loss"    "active_member":"up-lab-2","was":"up-lab-1"
    ${promoted} =    Get Time    epoch
    Set Suite Variable    ${PROMOTED_AT}    ${promoted}
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    SRG State In VPP Should Be    ${up2}    active
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    ${addresses} =    Members Hold The Sessions    ${up2}
    Should Be Equal    ${addresses}    ${ADDRESSES}    the sessions changed address on up2
    A Member's Forwarding Since Its Last Report Is Lost    10

No Start Stop Or Access-Request Leaves For A Live Session Across The Death
    [Documentation]    Rule 10, ADR 0033 point 7: a member's death is
    ...    not a session event to the server; the sessions are live on
    ...    up2, so no Access-Request, Start or Stop leaves for them, and
    ...    each still has exactly one Start.
    Sleep    5s    five seconds in which no Access-Request, Start or Stop may leave
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Event Count    ${freeradius}    Start
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Should Be Equal As Integers    ${requests}    ${BEFORE_DEATH}[requests]    an Access-Request left across the death
    Should Be Equal As Integers    ${starts}    ${BEFORE_DEATH}[starts]    a Start left across the death
    Should Be Equal As Integers    ${stops}    ${BEFORE_DEATH}[stops]    a Stop left for a live session
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{ACCTS}

The Interims Continue From up2 With up1's Last Report Folded At Once
    [Documentation]    RAD-82, RAD-83 (ADR 0033 point 7 and its amendment
    ...    of 2026-11-15 points 3 and 4, ADR 0046 point 4): up2's first
    ...    report as the active folds up1's last push at once, since
    ...    the dead member has no association to be queried through
    ...    (counted apart from a member asked that did not answer, and
    ...    no query failed); no Interim-Update marks the move, the first
    ...    interim after the death is the next on each session's
    ...    cadence; and it counts what both members forwarded, less
    ...    what up1 forwarded after that push, never below the last.
    ${folds} =    Counter Of    ${cp}    ${counters}    baseline-folds-no-association
    ${folds-bound} =    Counter Of    ${cp}    ${counters}    baseline-folds-without-answer
    ${queries-failed} =    Counter Of    ${cp}    ${counters}    stats-query-failures
    Should Be Equal As Integers    ${folds}    ${{ $BEFORE_DEATH['folds'] + $sessions }}    the baseline was not folded at once for every session
    Should Be Equal As Integers    ${folds-bound}    ${BEFORE_DEATH}[folds-bound]    a fold waited the bound for a member with no association
    Should Be Equal As Integers    ${queries-failed}    ${BEFORE_DEATH}[queries-failed]    a dead member was queried
    ${records} =    Radius Records    ${freeradius}
    ${marked} =    Evaluate    [r for r in $records if r['status'] == 'Interim-Update' and (r['id'], r['event']) not in $BEFORE_DEATH['interims'] and $BEFORE_DEATH['at'] <= r['event'] <= $PROMOTED_AT + 5]
    Should Be Empty    ${marked}    an interim marked the promotion: ${marked}
    The Next Interims Count The Forwarding

# --- The dead member returns ---

up1 Boots With Its Disk And Returns Backup With Every Session
    [Documentation]    ADR 0046 point 2: the promotion is never reverted;
    ...    up1 comes back backup holding every session with its RADIUS
    ...    address from the mirror, deleting nothing, its audit clean.
    ${since} =    Get Time    epoch
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${deletes} =    Count Log Lines    ${up1}    "msg":"delete"
    Boot Stopped Member    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    90s
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    60s
    ${active} =    State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/state/active-member
    Should Be Equal    ${active}    up-lab-2    the promotion was reverted
    Wait For Sessions In VPP    ${up1}    ${sessions}    timeout=90s    prefix=${radius-prefix}
    SRG State In VPP Should Be    ${up1}    backup
    ${after} =    Count Log Lines    ${up1}    "msg":"delete"
    Should Be Equal As Integers    ${after}    ${deletes}    up1 deleted entities at its boot
    ${addresses} =    Members Hold The Sessions    ${up1}
    Should Be Equal    ${addresses}    ${ADDRESSES}    up1 restored other addresses
    Wait Until Keyword Succeeds    90s    2s    Audit Clean Since    up-lab-1    ${since}
    Wait Until Keyword Succeeds    90s    2s    Audit Clean Since    up-lab-2    ${since}
    Verify No Session Flaps    ${subscribers}

# --- The CP-managed move, the IPoE flavour of tests/13 ---

Switchover Back To up1 Over gNMI Sends No RADIUS Packet And Keeps The Addresses
    [Documentation]    Rule 10, ADR 0033 point 7 (tests/13 for IPoE): an
    ...    operator's switchover is not a session event to the server;
    ...    no Access-Request, Start or Stop leaves, the sessions keep
    ...    their addresses, the core's path follows and every flow
    ...    forwards through up1 with no session renegotiated.
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Event Count    ${freeradius}    Start
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    Wait Until Keyword Succeeds    30s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Sleep    5s    five seconds in which no Access-Request may leave
    ${after} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${after}    ${requests}    an Access-Request left during the switchover
    ${starts-after} =    Radius Event Count    ${freeradius}    Start
    ${stops-after} =    Radius Event Count    ${freeradius}    Stop
    Should Be Equal As Integers    ${starts-after}    ${starts}    a Start left during the switchover
    Should Be Equal As Integers    ${stops-after}    ${stops}    a Stop left during the switchover
    Verify No Session Flaps    ${subscribers}
    ${addresses} =    Members Hold The Sessions    ${up1}
    Should Be Equal    ${addresses}    ${ADDRESSES}    the sessions changed address on up1

The Interims Continue From up1 With up2's Forwarding Folded
    [Documentation]    ADR 0033 point 7: up2 is alive and answers the
    ...    StatsQuery at the fold, so nothing is lost at this move; the
    ...    next interims count both members' forwarding.
    The Next Interims Count The Forwarding

# --- The end ---

Each Stop Counts What The Subscriber Sent Through Every Member
    [Documentation]    RAD-54, RAD-79 (rfc2866 5.5, rfc2869 2.1, ADR 0033
    ...    point 7, ADR 0046 point 4): each session's one Stop reports,
    ...    in Acct-Input-Packets, what bngblaster sent upstream less
    ...    what it saw lost, through up1, up2 and up1 again, less what
    ...    up1 forwarded after its last report before it died; never
    ...    more than was sent.
    ${sent} =    Create Dictionary
    FOR    ${acct}    IN    @{ACCTS}
        ${s}    ${l} =    Session Upstream Sent And Lost    ${subscribers}    ${PAIRS}[${acct}]
        Set To Dictionary    ${sent}    ${acct}=${{ ($s, $l) }}
    END
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${sessions}    max_violated=${{ 2 * $sessions }}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    a session renegotiated across the cases
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Stop    ${sessions}
    FOR    ${acct}    IN    @{ACCTS}
        Stop Should Count    ${acct}    ${sent}[${acct}][0]    ${sent}[${acct}][1]
    END
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{ACCTS}
    Wait For Sessions Gone From VPP    ${up1}    prefix=${radius-prefix}
    Wait For Sessions Gone From VPP    ${up2}    prefix=${radius-prefix}

# --- The member dies with nobody to promote to ---

A Session Ending While Its Member Is Dead With Nobody To Promote To Stops At Once And Is Never Idled Out
    [Tags]    slow
    [Documentation]    RAD-84, RAD-85 (ADR 0033 point 5 and its amendment
    ...    of 2026-11-15 point 5, R-174, ADR 0046 point 1): with
    ...    promote-on-member-loss cleared the group stays on its dead
    ...    active and keeps its sessions. DEV-1's Idle-Timeout of 30 s
    ...    passes with no Stop: the idle verdict is withheld while the
    ...    contributor has no association, since nobody is reporting.
    ...    A Disconnect-Request for DEV-2 ends its session through the
    ...    routine, and its Stop goes at once from what the core holds
    ...    with Admin-Reset, no final report to wait for. Then the
    ...    leaf is restored, up1 boots back active, and the clients'
    ...    releases end the rest with User-Request.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/promote-off.json
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    ${reports} =    Count Log Lines    ${cp}    "msg":"session stats"    "logical_up":"up-lab-1"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Sessions In VPP    ${up1}    ${sessions}    prefix=${radius-prefix}
    Wait For Sessions In VPP    ${up2}    ${sessions}    prefix=${radius-prefix}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    ${{ 2 * $sessions }}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    ${sessions}
    ${idle} =    Evaluate    next(s for s in $table if s['user'] == 'DEV-1')
    ${cut} =    Evaluate    next(s for s in $table if s['user'] == 'DEV-2')
    # One report from up1 as the active for each of the five, so DEV-1's
    # idle clock has a watermark to be judged from (ADR 0036 point 7)
    # and DEV-2's Stop has counters to carry. The first phase's lines
    # name the same sessions, so the count is what moves, not a match.
    Wait Until Keyword Succeeds    30s    1s
    ...    Member Reports Exceed    up-lab-1    ${{ int($reports) + 4 }}
    ${declared} =    Count Log Lines    ${cp}    "msg":"association declared down, heartbeats missed"
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    ${withheld} =    Counter Of    ${cp}    ${counters}    idle-verdicts-withheld
    ${no-report} =    Counter Of    ${cp}    ${counters}    stops-from-baseline-no-report
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Stop Member    ${up1}
    TRY
        Wait For New Log Line    ${cp}    "msg":"association declared down, heartbeats missed"    ${declared}    30s
        # DEV-1's idle timeout passes with its member dead. A member
        # with no association reports no group state, so the group's
        # placement is read from active-member, which nobody moved.
        Sleep    40s    DEV-1's idle timeout passes, as the comment above has it
        ${after} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
        Should Be Equal As Integers    ${after}    ${promotions}    a member was promoted with the leaf cleared
        ${active} =    State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/state/active-member
        Should Be Equal    ${active}    up-lab-1    the group moved with the leaf cleared
        ${stops-after} =    Radius Event Count    ${freeradius}    Stop
        Should Be Equal As Integers    ${stops-after}    ${stops}    a Stop left for a session of the dead member
        ${withheld-after} =    Counter Of    ${cp}    ${counters}    idle-verdicts-withheld
        Should Be True    ${withheld-after} > ${withheld}    the idle verdict was not withheld
        ${ids} =    Subscriber IDs Over gNMI    ${cp}
        Should Contain    ${ids}    ${idle}[id]    DEV-1 was ended with its member dead
        ${out} =    Radclient    disconnect    Acct-Session-Id = "${cut}[acct]"
        Should Contain    ${out}    Received Disconnect-ACK
        Wait Until Keyword Succeeds    15s    1s
        ...    Radius Event Count Should Be    ${freeradius}    Stop    ${{ $stops + 1 }}
        ${cause} =    Radius Detail Last For    ${freeradius}    ${cut}[acct]    Stop    Acct-Terminate-Cause
        Should Be Equal    ${cause}    Admin-Reset
        ${packets} =    Radius Detail Last For    ${freeradius}    ${cut}[acct]    Stop    Acct-Input-Packets
        Should Be True    ${packets} > 0    the Stop from what the core holds counted nothing
        ${no-report-after} =    Counter Of    ${cp}    ${counters}    stops-from-baseline-no-report
        Should Be Equal As Integers    ${no-report-after}    ${{ ${no-report} + 1 }}    the Stop waited for a report nobody could send
        Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    ${cut}[acct]
    FINALLY
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/promote-on.json
        Boot Stopped Member    ${up1}
    END
    Wait For UP Attached    ${up1}
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    60s
    Wait For Sessions In VPP    ${up1}    ${{ $sessions - 1 }}    timeout=90s    prefix=${radius-prefix}
    # The returned member forwards again before the clients release:
    # a release sent into its first second is lost with the sessions
    # not yet installed, and DEV-1 would idle out for want of traffic.
    ${rx} =    IPoE Sessions RX Packets    ${up1}
    Wait Until Keyword Succeeds    30s    1s    IPoE Sessions RX Packets Exceed    ${up1}    ${rx}
    Sleep    5s    five seconds of forwarding before the clients release, as the comment above has it
    Stop BNG Blaster    ${subscribers}
    # Every session that started has its Stop. DEV-2's client keeps
    # running after the Disconnect-Request, so a renewal (T1 30 s) that
    # falls before bngblaster stops is refused and comes back as a new
    # session with a Start and a Stop of its own (the closing nightly
    # of 2026-12-08: 11 for 10); the count of each is the client's
    # timing, the pairing is the CP's.
    Wait Until Keyword Succeeds    60s    2s
    ...    Every Start Should Have Its Stop    ${freeradius}
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Should Be True    ${stops} >= ${{ 2 * $sessions }}    ${stops} Stops for ${{ 2 * $sessions }} sessions
    ${cause} =    Radius Detail Last For    ${freeradius}    ${idle}[acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    User-Request
    Wait For Sessions Gone From VPP    ${up1}    prefix=${radius-prefix}
    Wait For Sessions Gone From VPP    ${up2}    prefix=${radius-prefix}

*** Keywords ***
Deploy Failover Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Failover Lab
    # A member left stopped by a failed case cannot be stopped for its
    # coverage; continue it first.
    Run And Return Rc And Output    for p in $(docker top ${up1} -eo pid | tail -n +2); do sudo kill -CONT $p 2>/dev/null; done
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    30-radius-failover    ${cover-nodes}

Member Reports Exceed
    [Documentation]    The CP has logged more session stats reports from
    ...    the member than the count given.
    [Arguments]    ${logical_up}    ${previous}
    ${n} =    Count Log Lines    ${cp}    "msg":"session stats"    "logical_up":"${logical_up}"
    Should Be True    ${n} > ${previous}    ${logical_up} reported ${n} times, not past ${previous}

Members Hold The Sessions
    [Documentation]    Every session on the member with an address from
    ...    the RADIUS pool under the group's virtual MAC (TR-459 4.4.6);
    ...    the sorted addresses, for the sameness check across members
    ...    and moves.
    [Arguments]    ${up}
    ${macs} =    Session Local MACs In VPP    ${up}
    ${addresses} =    Evaluate    sorted($macs)
    Length Should Be    ${addresses}    ${sessions}    ${up} holds ${addresses}
    FOR    ${ip}    IN    @{addresses}
        Should Start With    ${ip}    ${radius-prefix}.    ${ip} on ${up} is not from the RADIUS pool
        Should Be Equal    ${macs}[${ip}]    ${vmac}    ${ip} on ${up} is under ${macs}[${ip}], not the virtual MAC
    END
    RETURN    ${addresses}

The Next Interims Count The Forwarding
    [Documentation]    An interim of each session after the case counts
    ...    what bngblaster sent upstream less what it saw lost, through
    ...    every member so far, less what the cases so far may lose for
    ...    good, and never more than was sent. The interim and blaster's
    ...    counters are compared at the interim's own instant (tests/20,
    ...    #299): blaster is sampled while the suite waits, and the
    ...    floor is the last sample read before the counters the interim
    ...    carries were taken, ${REPORT_AGE} s before its
    ...    Event-Timestamp. The ceiling is a read after the interim.
    ${records} =    Radius Records    ${freeradius}
    ${counts} =    Evaluate    {i: sum(1 for r in $records if r['id'] == i and r['status'] == 'Interim-Update') for i in $ACCTS}
    ${samples} =    Create List
    Wait Until Keyword Succeeds    150s    2s    Sample Until Every Session Has A Settled Interim    ${counts}    ${samples}
    FOR    ${acct}    IN    @{ACCTS}
        Interim Should Count    ${acct}    ${PAIRS}[${acct}]    ${counts}    ${samples}
    END
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{ACCTS}

Sample Until Every Session Has A Settled Interim
    [Documentation]    One sample of every session's upstream counters,
    ...    stamped once the reads have returned (so the counters are at
    ...    most the stamp's), then the check that each session has an
    ...    interim since ${counts} whose counters were taken after the
    ...    first sample: the first interim may come too soon after the
    ...    case for any sample to precede it, and the next one is an
    ...    interval later.
    [Arguments]    ${counts}    ${samples}
    ${sample} =    Create Dictionary
    FOR    ${acct}    IN    @{ACCTS}
        ${s}    ${l} =    Session Upstream Sent And Lost    ${subscribers}    ${PAIRS}[${acct}]
        Set To Dictionary    ${sample}    ${acct}=${{ ($s, $l) }}
    END
    ${t} =    Evaluate    time.time()    modules=time
    Set To Dictionary    ${sample}    t=${t}
    Append To List    ${samples}    ${sample}
    FOR    ${acct}    IN    @{ACCTS}
        ${interim} =    Settled Interim    ${acct}    ${counts}    ${samples}
        Should Not Be Equal    ${interim}    ${None}    no interim for ${acct} since the last case taken after the first sample
    END

Settled Interim
    [Documentation]    The first interim of a session since ${counts}
    ...    whose counters were taken after the first sample, or None.
    [Arguments]    ${acct}    ${counts}    ${samples}
    ${records} =    Radius Records    ${freeradius}
    # A generator expression cannot see Evaluate's $variables; list
    # comprehensions can.
    ${since} =    Evaluate    $samples[0]['t'] + ${REPORT_AGE}
    ${interims} =    Evaluate    [r for r in $records if r['id'] == $acct and r['status'] == 'Interim-Update'][$counts[$acct]:]
    ${interim} =    Evaluate    ([r for r in $interims if r['event'] >= ${since}] + [None])[0]
    RETURN    ${interim}

Interim Should Count
    [Arguments]    ${acct}    ${blaster-id}    ${counts}    ${samples}
    ${interim} =    Settled Interim    ${acct}    ${counts}    ${samples}
    ${taken} =    Evaluate    $interim['event'] - ${REPORT_AGE}
    ${before} =    Evaluate    [s for s in $samples if s['t'] <= ${taken}][-1]['${acct}'][0]
    ${sent}    ${lost} =    Session Upstream Sent And Lost    ${subscribers}    ${blaster-id}
    ${floor} =    Evaluate    ${before} - ${lost} - ${LOSS_ALLOWED}
    ${ceiling} =    Evaluate    int(${sent} * 1.02) + 50
    Log    ${acct}: interim ${interim}[in_packets] packets at ${interim}[event], sent ${before} by ${REPORT_AGE} s before it and ${sent} after, lost ${lost}, floor ${floor}, ceiling ${ceiling}    console=yes
    Should Be True    ${interim}[in_packets] >= ${floor}    ${acct}: the interim counted ${interim}[in_packets] of the ${before} sent before it and ${lost} lost: forwarding is missing
    Should Be True    ${interim}[in_packets] <= ${ceiling}    ${acct}: the interim counted ${interim}[in_packets] for ${sent} sent: forwarding was counted twice

A Member's Forwarding Since Its Last Report Is Lost
    [Documentation]    A member that dies takes with it what it forwarded
    ...    after its last report, which no fold can recover (ADR 0046
    ...    point 4): up to the stats interval (10 s) at the session's
    ...    upstream rate.
    [Arguments]    ${seconds}
    ${allowed} =    Evaluate    ${LOSS_ALLOWED} + ${seconds} * ${pps}
    Set Suite Variable    ${LOSS_ALLOWED}    ${allowed}

Audit Clean Since
    [Documentation]    The UP's latest audit verdict is clean and was
    ...    reached after the epoch given.
    [Arguments]    ${logical_up}    ${since}
    ${line} =    Last Log Line    ${cp}    "msg":"audit    "logical_up":"${logical_up}"
    Should Contain    ${line}    "msg":"audit clean"    ${logical_up}'s last audit: ${line}
    ${at} =    Log Line Time    ${line}
    Should Be True    ${at} > ${since}    no audit of ${logical_up} since the case began

Stop Should Count
    [Documentation]    The Stop's upstream packets against what blaster
    ...    sent and lost. Above: the session's control packets the
    ...    plugin counts and blaster's traffic counters leave out (its
    ...    renewals), 2 percent. Below: what the cases may lose for
    ...    good, and a second of traffic between the read and the stop.
    [Arguments]    ${acct}    ${sent}    ${lost}
    ${stop} =    Radius Detail Last For    ${freeradius}    ${acct}    Stop    Acct-Input-Packets
    ${floor} =    Evaluate    ${sent} - ${lost} - ${LOSS_ALLOWED} - ${pps}
    ${ceiling} =    Evaluate    int(${sent} * 1.02)
    Log    ${acct}: Stop ${stop} packets, sent ${sent}, lost ${lost}, floor ${floor}, ceiling ${ceiling}    console=yes
    Should Be True    ${stop} >= ${floor}    ${acct}: the Stop counted ${stop} of the ${sent} sent and ${lost} lost: a member's forwarding is missing
    Should Be True    ${stop} <= ${ceiling}    ${acct}: the Stop counted ${stop} for ${sent} sent: forwarding was counted twice
