# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The two-UP RADIUS switchover with accounting of research/radius.md's
exit (v0 suite 16's RADIUS half; ADR 0033 point 7, rule 10): the 10
topology with FreeRADIUS, one PPPoE subscriber authenticated by RADIUS
with its address from the Accept's Framed-Pool and interim accounting
on the service profile's interval. A CP-managed switchover to up2 and
back: the address is kept on both members, no RADIUS packet leaves
during the move, the interims keep counting, and the Stop after the
moves reports both members' forwarding: the counters of each member
are cumulative since the session was installed on it, and the core's
baseline folds the old active's at each move (the StatsQuery to it
first), so the Stop's packets equal what up1 and up2 each decapsulated,
added. sessions-flapped 0 throughout.

The core is the 03 FRR router (ADR 0038 point 13): the RADIUS pool
rides the group as a second SrgPrefix beside the profile's pool, and
the core's best path for it follows the active member on each move.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot

Suite Setup         Deploy Switchover Lab
Suite Teardown      Destroy Switchover Lab

*** Variables ***
${lab-name}         osvbng-radius-switchover
${lab-file}         ${CURDIR}/13-radius-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-rad
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${radius-pool}      10.1.2.0/24
${routed-pool}      10.1.3.0/24
${framed-route}     10.1.3.0/26
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true
    Wait For Log Line    ${up2}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

The Core Routes The RADIUS Pool To The Active Member
    [Documentation]    RT-3: a pool the Accept picks by Framed-Pool is a
    ...    group prefix like the profile's; both members advertise it
    ...    and the core prefers the active one.
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${radius-pool}    2
    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${radius-pool}    10.100.1.1

# --- Static: the RADIUS session on both members ---

A RADIUS Subscriber Comes Online Through up1 With The Accept's Pool On Both Members
    [Documentation]    The Accept's Framed-Pool address is the session's
    ...    on every member (hot standby, SRG-17): the same PppoeSession
    ...    reaches up2 with the same address, so a switchover installs
    ...    and renegotiates nothing.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius access accepted"    30s    "username":"user1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Sessions In VPP    ${up2}    1
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    ${on-up2} =    Execute VPP Command    ${up2}    show bng_pppoe sessions
    ${addr} =    Get Regexp Matches    ${on-up1}    (10\\.1\\.2\\.\\d+) vrf 0    1
    Should Not Be Empty    ${addr}    the address on up1 is not from the RADIUS pool: ${on-up1}
    Should Contain    ${on-up2}    ${addr}[0] vrf 0    up2 holds another address
    Wait For Traffic Flowing    ${subscribers}    1
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Start
    Wait For Log Line    ${cp}    "msg":"radius accounting acknowledged"    30s    "kind":"Start"

# --- The Accept's Framed-Route (research/framed-route.md, ADR 0038 point 4) ---

The Accept's Framed-Route Is In The FIB Of Both Members Next Hop The Session
    [Documentation]    FR-7, FR-10 (rfc2865 5.22; ADR 0038 point 4; rule
    ...    10): the /26 of user1's Accept is an entry of both members'
    ...    tables resolving to the session's DPO, the backup's like the
    ...    active's, and the session line names it.
    Wait Until Keyword Succeeds    20s    1s    Framed Route Should Be In FIB    ${up1}    ${framed-route}
    Wait Until Keyword Succeeds    20s    1s    Framed Route Should Be In FIB    ${up2}    ${framed-route}
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Contain    ${on-up1}    framed ${framed-route}    no session line names the framed route: ${on-up1}

The Core Routes The Framed Prefix Under The Advertised Aggregate
    [Documentation]    FR-8 (ADR 0038 point 4): the /26 reaches the core
    ...    only inside the routed pool's /24 the group advertises,
    ...    preferred from the active member; the /26 itself is never
    ...    announced.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${routed-pool}    2
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.1.1
    Core Prefix Should Be Absent    ${core}    ${framed-route}

Traffic Through The Framed Route Flows Both Ways
    [Documentation]    FR-9 (TR-459 6.8.1.5): the upstream sourced from
    ...    inside the /26 is admitted by bng_pppoe's filter (the lookup
    ...    on the mismatch, counted apart from the session's own
    ...    address) and the downstream to an address in it is routed to
    ...    the session; both stream flows verified by bngblaster's
    ...    receive side.
    Wait For Stream Flows Verified    ${subscribers}    2
    ${framed} =    VPP Node Error Count    ${cp}    up-lab-1    bng-pppoe-input    framed
    Should Be True    ${framed} > 0    bng-pppoe-input admitted no framed source on up1

The First Interim Counts The Active Member's Forwarding
    [Documentation]    ADR 0033 point 6: the active member's reports are
    ...    the accounting source; the first interim within 60 s plus 10
    ...    percent carries what up1 decapsulated so far.
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Interim-Update    90s
    ${packets} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Should Be True    ${packets} > 0

# --- Switchover to up2 ---

Switchover To up2 Sends No RADIUS Packet And Keeps The Address
    [Documentation]    Rule 10, ADR 0033 point 7: a switchover is not a
    ...    session event to the server: no Access-Request, no Start, no
    ...    Stop leaves during the move; the subscriber keeps its
    ...    address and its session (sessions-flapped 0).
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    ${starts} =    Radius Event Count    ${freeradius}    Start
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up2}
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For PPPoE Backup Gate    ${up1}    srg-1 backup
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    Sleep    5s
    ${after} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be Equal As Integers    ${after}    ${requests}    an Access-Request left during the switchover
    ${starts-after} =    Radius Event Count    ${freeradius}    Start
    ${stops-after} =    Radius Event Count    ${freeradius}    Stop
    Should Be Equal As Integers    ${starts-after}    ${starts}    a Start left during the switchover
    Should Be Equal As Integers    ${stops-after}    ${stops}    a Stop left during the switchover
    Verify No Session Flaps    ${subscribers}

The Baseline Folds up1's Forwarding When up2 Reports
    [Documentation]    ADR 0033 point 7: up2's first report as the active
    ...    member starts the fold, the CP queries up1 for its latest
    ...    counters and folds them into the baseline; the next interim
    ...    is never below the last one.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Wait Until Keyword Succeeds    30s    1s
    ...    PPPoE Echoes Flow In VPP    ${up2}
    ${before} =    PPPoE Session RX Packets    ${up2}
    Sleep    10s
    ${after} =    PPPoE Session RX Packets    ${up2}
    Should Be True    ${after} - ${before} >= 50    traffic did not move to up2
    Wait Until Keyword Succeeds    90s    5s
    ...    Interim Packets Exceed    ${interim}

The Framed Route Forwards On The New Active
    [Documentation]    FR-10 (rule 10): nothing was re-programmed, the
    ...    route stays on both members, the core's path to the aggregate
    ...    moved with the SrgPrefix, and up2 now admits the framed
    ...    sources and encapsulates the downstream of the /26: both
    ...    stream flows keep moving.
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up2}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.2.1
    Framed Route Should Be In FIB    ${up1}    ${framed-route}
    Framed Route Should Be In FIB    ${up2}    ${framed-route}
    ${before} =    VPP Node Error Count    ${cp}    up-lab-2    bng-pppoe-input    framed
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-2    bng-pppoe-input    framed    ${before}
    Every Stream Flow Moves    ${subscribers}    2

# --- Switchover back to up1 ---

Switchover Back To up1 Keeps Counting
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait Until Keyword Succeeds    10s    0.2s
    ...    Core Best Path Should Be From    ${core}    ${radius-pool}    ${lo-up1}
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    Sleep    10s
    Verify No Session Flaps    ${subscribers}

The Framed Route Forwards On up1 Again
    [Documentation]    FR-10 in the other direction.
    Core Best Path Should Be From    ${core}    ${routed-pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${routed-pool}    10.100.1.1
    ${before} =    VPP Node Error Count    ${cp}    up-lab-1    bng-pppoe-input    framed
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-pppoe-input    framed    ${before}
    Every Stream Flow Moves    ${subscribers}    2

The Stop After A Switchover Reports Both Members' Forwarding
    [Documentation]    RAD-54, RAD-79 (ADR 0033 point 7): each member's
    ...    plugin counter is cumulative since the session was installed
    ...    on it, up1's resumed where it left off; the Stop's
    ...    Acct-Input-Packets is the two members' upstream added (the
    ...    final report from up1 plus up2's last contribution), within
    ...    the push interval's slack, never below the last interim.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    ${rx-up2} =    PPPoE Session RX Packets    ${up2}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1
    Should Be Equal As Integers    ${flapped}    0    the session renegotiated across the moves
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":1
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    30s
    ${rx-up1} =    PPPoE Session RX Packets Final    ${cp}    up-lab-1
    ${stop} =    Radius Detail Last    ${freeradius}    Stop    Acct-Input-Packets
    ${sum} =    Evaluate    ${rx-up1} + ${rx-up2}
    Log    stop ${stop} packets, up1 ${rx-up1}, up2 ${rx-up2}, last interim ${interim}    console=yes
    Should Be True    ${stop} >= ${interim}    the Stop reported less than the last interim
    # Within one announce gap of traffic (ADR 0034: the old active
    # keeps forwarding for up to an echo interval after a switchover,
    # and the backup's final report is not the Stop's source).
    Should Be True    ${stop} >= ${sum} - 100    the Stop reported ${stop} packets for ${sum} forwarded on both members
    Should Be True    ${stop} <= ${sum} + 20    the Stop reported ${stop} packets for ${sum} forwarded on both members
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}

The Framed Route Leaves With The Session
    [Documentation]    FR-7: the route is the session's; the Stop takes
    ...    it from both members' tables.
    Framed Route Should Be Absent From FIB    ${up1}    ${framed-route}
    Framed Route Should Be Absent From FIB    ${up2}    ${framed-route}

The Accounting Clear Gives Up A Pending Stop
    [Tags]    slow
    [Documentation]    OS-32 (ADR 0033 point 5, ADR 0044 point 8): with
    ...    FreeRADIUS's accounting port dropped in its network namespace
    ...    (a pause would queue the retried Stop in its socket and answer
    ...    it on unpause), the client's ending leaves a TERMINATING entry
    ...    whose Stop retries; the accounting clear answers STOP, the
    ...    entry leaves the tree, and with the port open again no Stop
    ...    for that Acct-Session-Id ever reaches the detail file. A clear
    ...    of the session's accounting with nothing pending is refused.
    ${starts} =    Count Log Lines    ${cp}    "msg":"radius accounting acknowledged"    "kind":"Start"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"radius accounting acknowledged","kind":"Start"    ${starts}    30s
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${id} =    Set Variable    ${ids}[0]
    ${state} =    Subscriber State    ${cp}    ${id}
    ${accounting} =    Subscriber Block    ${state}    accounting
    ${sid} =    Set Variable    ${accounting}[session-id]
    Invoke Action Should Fail    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state/accounting/clear    FailedPrecondition
    Drop RADIUS Accounting    ${freeradius}
    TRY
        Stop BNG Blaster    ${subscribers}
        Wait Until Keyword Succeeds    60s    1s
        ...    Accounting State Should Be    ${cp}    ${id}    STOP_PENDING
        Wait For Log Line    ${cp}    "msg":"radius accounting retry scheduled"    30s    "acct_session_id":"${sid}"
        ${out} =    Invoke Action    ${cp}    /subscriber-management/subscribers/subscriber[id=${id}]/state/accounting/clear    {"message": "server gone for good"}
        Should Be Equal    ${out}[dropped]    STOP
        Wait For Log Line    ${cp}    "msg":"accounting given up"    10s    "acct_session_id":"${sid}"
        Wait Until Keyword Succeeds    15s    1s    No Subscribers Over gNMI    ${cp}
        # A send in flight at the clear finishes its schedule (two sends,
        # 1 s each) before the port opens, so nothing of it lands later.
        Sleep    5s
    FINALLY
        Restore RADIUS Accounting    ${freeradius}
    END
    # Past the provider's backoff cap: a Stop still queued would have
    # gone by now.
    Sleep    65s
    ${last} =    Radius Detail Last    ${freeradius}    Stop    Acct-Session-Id
    Should Not Contain    ${last}    ${sid}    a Stop for the cleared session reached the server
    ${dropped} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    accounting-given-up
    Should Be True    ${dropped} >= 1
    # The dropped Stops timed the server out and marked it dead; the
    # next admission's answered request marks it alive again, as the
    # next case expects to find it.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s
    ...    Server Should Be Alive    ${cp}    g1    172.31.100.20
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    No Subscribers Over gNMI    ${cp}

The Dead Server Shows dead-since And Its Counters
    [Documentation]    OS-38 (ADR 0044 point 7; rfc2865 2.5, research/
    ...    radius.md "Dead servers"): with FreeRADIUS paused a new
    ...    subscriber's Access-Request runs through the schedule
    ...    unanswered, the server is dead for the group's dead-time and
    ...    its state shows dead-since with the timeout counted, the
    ...    group counts the refusal (every server dead) and the state
    ...    tree moved on the group's entry (state.changed). FreeRADIUS
    ...    back and the dead-time over, the next subscriber is accepted
    ...    and dead-since is gone.
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Dictionary Should Not Contain Key    ${server}    dead-since    the server is dead before the pause: ${server}
    ${timeouts0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state/counters    timeout-access-requests
    ${refused0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters    refused
    ${accepts0} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=172.31.100.20]/state/counters    access-accepts
    ${dead-lines} =    Count Log Lines    ${cp}    "msg":"radius server dead"
    Run Process    docker    pause    ${freeradius}
    Start BNG Blaster In Background    ${subscribers}
    Wait For New Log Line    ${cp}    "msg":"radius server dead"    ${dead-lines}    30s
    Wait Until Keyword Succeeds    15s    1s
    ...    Server Should Be Dead    ${cp}    g1    172.31.100.20
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Should Be True    int(${server}[dead-since]) > 0    ${server}
    Should Be True    ${server}[counters][timeout-access-requests] > ${timeouts0}    no timeout counted: ${server}[counters]
    Should Be True    ${server}[counters][retried-access-requests] >= 1    no retransmission counted: ${server}[counters]
    Wait Until Keyword Succeeds    15s    1s
    ...    Group Refused Exceeds    ${refused0}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Process    docker    unpause    ${freeradius}
    FreeRADIUS Ready    ${freeradius}
    Sleep    6s
    ${alive-lines} =    Count Log Lines    ${cp}    "msg":"radius server alive"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"radius server alive"    ${alive-lines}    30s
    Wait Until Keyword Succeeds    15s    1s
    ...    Server Should Be Alive    ${cp}    g1    172.31.100.20
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Should Be True    ${server}[counters][access-accepts] > ${accepts0}    no Accept counted after the server returned: ${server}[counters]
    Stop BNG Blaster    ${subscribers}

A Framed-Route No Advertised Prefix Covers Is Refused By Name
    [Documentation]    FR-8 (ADR 0038 point 4, rule 8a): user2's Accept
    ...    routes 192.0.2.0/24, inside no pool srg-1 advertises; the
    ...    admission is refused at stage 3 with the route and the group
    ...    named, counted under framed-routes-refused, and no session is
    ...    installed on either member.
    ${refused0} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    framed-routes-refused
    Start BNG Blaster In Background    ${subscribers}    /config/config-uncovered.json
    Wait For Log Line    ${cp}    "msg":"framed route refused"    30s    192.0.2.0/24 is covered by no advertised prefix of group srg-1 in the default instance
    Wait For Log Line    ${cp}    "msg":"pppoe admission refused"    10s    192.0.2.0/24
    ${refused} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    framed-routes-refused
    Should Be True    ${refused} > ${refused0}    framed-routes-refused did not move (still ${refused})
    Sleep    3s
    Sessions Established Should Be    ${subscribers}    0
    No PPPoE Sessions In VPP    ${up1}
    No PPPoE Sessions In VPP    ${up2}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}

*** Keywords ***
Group Refused Exceeds
    [Arguments]    ${previous}
    ${refused} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters    refused
    Should Be True    ${refused} > ${previous}    the group counted no refusal (still ${refused})

Deploy Switchover Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Switchover Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    13-radius-switchover    ${cover-nodes}

Interim Packets Exceed
    [Arguments]    ${previous}
    ${now} =    Radius Detail Max    ${freeradius}    Acct-Input-Packets
    Should Be True    ${now} > ${previous}    no interim above ${previous} yet (${now})

PPPoE Session RX Packets Final
    [Documentation]    The final report's packets as the CP logged them
    ...    from the member (the session is gone from the plugin by now).
    [Arguments]    ${cp}    ${logical_up}
    ${line} =    Last Log Line    ${cp}    "msg":"session stats"    "logical_up":"${logical_up}","session":"sess-ac-pppoe-
    ${n} =    Get Regexp Matches    ${line}    "rx_packets":(\\d+)    1
    Should Not Be Empty    ${n}    no final report from ${logical_up} in the CP's log
    RETURN    ${n}[0]
