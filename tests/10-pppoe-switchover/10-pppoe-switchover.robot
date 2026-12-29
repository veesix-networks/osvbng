# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The two-UP echo switchover of research/pppoe.md's exit (ADR 0032 points
7 and 8, ADR 0034 point 4, TR-459 R-108, 4.4.1 and 4.4.6): the 03
topology with one PPPoE subscriber on a resilience group. The
PppoeSession reaches both members with the group's virtual MAC as its
local identity; the backup's port is gated in bng_pppoe so it generates
and answers no echo; a CP-managed switchover in both directions moves
the gate and the echo generation with it while the client never
renegotiates and every flow verifies. A second bngblaster run ignores
our Echo-Requests: the active member reports KEEPALIVE_TIMEOUT, the CP
ends the session with Lost Carrier through the one routine and the PADT
reaches the client. This suite closes PP-85.

The core is the 03 FRR router (ADR 0038 points 6 and 13): the pool
rides the group as its SrgPrefix and the core's best path follows the
active member on each move, asserted together with the downstream
counted on the new member and an empty frr-reload delta on both.

The session is dual stack (issue #205, rule 10 for PPPoE IPv6): the
SLAAC /64 and the delegated /56 ride the group as SrgPrefixes too, both
members hold the session's IPv6 members and the link's RA state, the RA
comes from the active member only, and the ipv6 and ipv6pd flows cross
each move with the IPv4 one, the IPv6 upstream counted on the new
member within the budget.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../tcpsyn.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Switchover Lab
Suite Teardown      Destroy Switchover Lab

*** Variables ***
${lab-name}         osvbng-pppoe-switchover
${lab-file}         ${CURDIR}/10-pppoe-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-ppp
${cover-nodes}      cp up1 up2
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1.0/24
${slaac-pool}       2001:db8:3::/48
${pd-pool}          2001:db8:300::/40
${capture-file}     ${TEST_LOG_DIR}/osvbng-pppoe-ra.txt
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The downstream's switchover budget, as in 03: the 4.5.47.2 sequence
# plus one in-place network update per member and the core's best path.
${move-budget}      2.0

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Both Members Advertise The Echo Offload
    [Documentation]    PP-82: the PADI is refused unless every member
    ...    of the circuit's group carries the bit (ADR 0032 point 5).
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true
    Wait For Log Line    ${up2}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    [Documentation]    OS-27 (ADR 0044 point 6): each member's state in
    ...    the group carries what the CP placed for it and what it last
    ...    reported; a watch opens on the groups for the moves below.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Member Leaf Should Be    ${cp}    up-lab-1    requested-state    ACTIVE
    Member Leaf Should Be    ${cp}    up-lab-2    requested-state    BACKUP
    ${members-watch} =    Start gNMI Watch    ${cp}    /access/resilience-groups    members
    Set Suite Variable    ${members-watch}

The Core Prefers The Active Member's Path
    [Documentation]    RT-3, RT-5: both members peer with the core; the
    ...    active advertises the pool at local preference 200 and the
    ...    backup at 50 (advertise-when-backup), so the core's route to
    ...    the pool points at up1.
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${pool}    2
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

# --- Static: the session on both members, echoes on the active ---

A PPPoE Subscriber Comes Online Through up1
    # The punt counts before the subscriber, so the backup's are read as
    # a delta on a standing lab whose last run punted through up2 (ADR
    # 0063: a case asserts what it changed).
    ${punts_up1_before} =    Punts Through    ${cp}    up-lab-1
    ${punts_up2_before} =    Punts Through    ${cp}    up-lab-2
    ${answered_up2_before} =    PPPoE Echo Requests Answered    ${cp}    up-lab-2
    Set Suite Variable    ${punts_up1_before}
    Set Suite Variable    ${punts_up2_before}
    Set Suite Variable    ${answered_up2_before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6

The Session Is Listed With up1 Forwarding It
    [Documentation]    OS-28, OS-40 (ADR 0044 point 6) for PPPoE: the
    ...    entry is ESTABLISHED by PPPoE in srg-1 with up-lab-1
    ...    forwarding, its pppoe block carries the wire's SESSION_ID and
    ...    the negotiated MRU (the same on both members, rule 5), and a
    ...    watch opens on the tree for the moves below.
    Wait For Subscribers Over gNMI    ${cp}    1
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${state} =    Subscriber State    ${cp}    ${ids}[0]
    Should Be Equal    ${state}[status]    ESTABLISHED
    Should End With    ${state}[access-protocol]    PPPOE
    Should Be Equal    ${state}[resilience-group]    srg-1
    Should Be Equal    ${state}[forwarding-member]    up-lab-1
    ${pppoe} =    Subscriber Block    ${state}    pppoe
    Should Be True    int($pppoe['session-id']) > 0    no SESSION_ID on the pppoe block: ${pppoe}
    Should Be Equal As Integers    ${pppoe}[peer-mru]    1492
    Should Be Equal    ${pppoe}[ipcp-opened]    ${True}
    Should Be Equal    ${pppoe}[ipv6cp-opened]    ${True}
    Set Suite Variable    ${subscriber-id}    ${ids}[0]
    ${watch} =    Start gNMI Watch    ${cp}    /subscriber-management/subscribers    ppp
    Set Suite Variable    ${watch}

The Dual-Stack Session Is On Both Members With Its Prefixes
    [Documentation]    Hot standby for the IPv6 half (rule 10; ADR 0042
    ...    amendment point 1): the SLAAC /64 and the delegated /56 are on
    ...    the PppoeSession on both members, the client holds both, and
    ...    the core carries the two IPv6 SrgPrefixes with the active's
    ...    path preferred (ADR 0038 point 5).
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait For PPPoE Session Holding IPv6    ${up2}    2001:db8:3    2001:db8:3
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    FOR    ${prefix}    IN    ${slaac-pool}    ${pd-pool}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path Count Should Be    ${core}    ${prefix}    2
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
    END

The Link's RA Comes From The Active Member Only
    [Documentation]    ADR 0041 amendment point 1 (rfc4861 6.2.4; rfc9568
    ...    6.4.2): the RA framed inside the session comes from the
    ...    virtual MAC on the bridge at the interval; the backup's RA
    ...    state for the link is silent (nothing sent while backup).
    # Every frame from the virtual MAC: tcpdump's "pppoes" does not look
    # past the session's tags, the keyword's regexp does.
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${virtual-mac}    ${capture-file}
    Sleep    14s    the capture's window, which the RAs at the link's interval fall inside
    ${out} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    ${times} =    PPPoE RA Times In Capture    ${out}    ${virtual-mac}
    ${n} =    Get Length    ${times}
    Should Be True    ${n} >= 2    ${n} RAs in 14 s: ${out}
    ${sent-up2} =    PPPoE RAs Sent    ${up2}
    Should Be Equal As Integers    ${sent-up2}    0    the backup sent ${sent-up2} RAs on the link

The Session Is On Both Members With The Group's Virtual MAC
    [Documentation]    Hot standby (SRG-17) and TR-459 4.4.6: the
    ...    PppoeSession reaches the backup too, and the local MAC of the
    ...    rewrite on each member is the group's virtual MAC, so the
    ...    session id and the AC identity are the same wherever the
    ...    group is active (ADR 0034 point 5).
    Wait For PPPoE Sessions In VPP    ${up2}    1
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    ${on-up2} =    Execute VPP Command    ${up2}    show bng_pppoe sessions
    Should Contain    ${on-up1}    local ${virtual-mac}    up1 answers with another identity
    Should Contain    ${on-up2}    local ${virtual-mac}    up2 answers with another identity
    ${id} =    Get Regexp Matches    ${on-up1}    \\] id (\\d+) client    1
    Should Contain    ${on-up2}    ] id ${id}[0] client    the session id differs between members

The Clamp Is On Both Members And The Active Rewrites The SYN
    [Documentation]    ADR 0043 point 6 (rule 10): the MSS clamp rides
    ...    the ServiceBundle of the entity both members hold, 1452 and
    ...    1432 for the 1492 MRU on each, and the active member rewrites
    ...    a home LAN's SYN (1460 announced) to 1452 in both directions
    ...    through the core.
    Session Clamp In VPP Should Be    ${up1}    bng_pppoe    1452    1432
    Session Clamp In VPP Should Be    ${up2}    bng_pppoe    1452    1432
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up1}
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}    extra=--syn-ack

A Packet Too Large For The Session Is Answered With What Fits
    [Documentation]    osvbng #910 (rfc792, rfc4443 3.2; ADR 0034 point
    ...    1): the core sends 1500 octets to a session that takes 1492,
    ...    over IPv4 with DF and over IPv6, and learns 1492 for each. It
    ...    sends 1492 from then on, a frame of 1522 octets behind two
    ...    tags, and the bridge of this access network takes 1500: the
    ...    member's port loses that frame alone and goes on sending. One
    ...    such frame stopped the port for good (osvbng-vpp patch 0030).
    The Core Is Told What Fits The Session    ${core}    ${up1}    bng_pppoe
    ${before} =    Session Downstream Received    ${subscribers}
    Sleep    3s    the 3 s the downstream is counted over, at ten packets a second
    ${after} =    Session Downstream Received    ${subscribers}
    Should Be True    ${after} - ${before} >= 20    ten packets a second were sent and ${after} - ${before} arrived in 3 s: ${up1}'s port stopped at a frame its access network refused

Only The Active Member Generates And Answers Echoes
    [Documentation]    R-108, ADR 0032 point 8, ADR 0034 point 4: up1
    ...    answers the client's Echo-Requests and sends its own; up2's
    ...    access port is marked backup in the plugin and its count
    ...    stays at zero with nothing answered.
    Wait Until Keyword Succeeds    30s    2s
    ...    PPPoE Echoes Flow In VPP    ${up1}
    PPPoE Backup Gate Should Be    ${up1}    no group marked backup
    PPPoE Backup Gate Should Be    ${up2}    srg-1 backup
    ${sent} =    PPPoE Echo Requests Sent    ${up2}
    Should Be Equal As Integers    ${sent}    0    the backup generated ${sent} Echo-Requests
    # The node counter is the dataplane's since it started: a delta
    # against the count before the subscriber, since the last run of a
    # standing lab had up2 active and answering (ADR 0063).
    ${answered} =    PPPoE Echo Requests Answered    ${cp}    up-lab-2
    Should Be Equal As Integers    ${answered}    ${answered_up2_before}    the backup answered ${answered} Echo-Requests (${answered_up2_before} before the subscriber)
    Verify No Session Flaps    ${subscribers}

The PPPoE Shows Answer On osvbng-show
    [Documentation]    OS-39 (ADR 0044 point 5, ADR 0038 point 8): the
    ...    pppoe-sessions show is bng_pppoe's dump per member, the one
    ...    session with its wire identity, its addresses, the clamp, the
    ...    echo offload's parameters and running state and the counters
    ...    per family, on the circuit and the port by their portable
    ...    names (rule 5), the same session on both members with the
    ...    active's echoes sent and the backup's not; the
    ...    pppoe-groups show is the backup gate by group (ADR 0065 point
    ...    4), the group held backup on up2 and active on up1, with its
    ...    session counted on both.
    ${rows} =    Show    ${cp}    pppoe-sessions    up-lab-1
    Length Should Be    ${rows}    1    ${rows}
    ${s} =    Set Variable    ${rows}[0]
    Should Be True    ${s}[session_id] > 0    ${s}
    Should Be Equal    ${s}[circuit]    ac-pppoe
    Should Be Equal    ${s}[port]    access0
    Should Be Equal    ${s}[local_mac]    ${virtual-mac}
    Should Start With    ${s}[ipv4]    10.1.
    Should Be Equal As Integers    ${s}[mtu]    1492
    Should Be True    ${s}[echo][enabled] and ${s}[echo][interval] > 0 and ${s}[echo][max_missed] > 0    echo offload not shown: ${s}[echo]
    Should Be True    ${s}[echo][sent] > 0 and not ${s}[echo][timed_out]    up1 shows no echoes sent: ${s}[echo]
    Should Be True    ${s}[counters][rx_packets] > 0 and ${s}[counters][tx_packets] > 0    no forwarding counted on up1: ${s}[counters]
    ${rows} =    Show    ${cp}    pppoe-sessions    up-lab-2
    Length Should Be    ${rows}    1    ${rows}
    Should Be Equal As Integers    ${rows}[0][session_id]    ${s}[session_id]    the session differs on up2
    Should Be Equal    ${rows}[0][client_mac]    ${s}[client_mac]
    Should Be Equal As Integers    ${rows}[0][echo][sent]    0    the backup sent echoes: ${rows}[0][echo]
    ${gate} =    Show    ${cp}    pppoe-groups    up-lab-2
    Should Be Equal    ${gate}[backup]    ${{ ['srg-1'] }}    up2's gate: ${gate}
    Should Be Equal    ${gate}[groups]    ${{ [{'name': 'srg-1', 'backup': True, 'sessions': 1}] }}    up2's groups: ${gate}
    ${gate} =    Show    ${cp}    pppoe-groups    up-lab-1
    Should Be Empty    ${gate}[backup]    up1's gate: ${gate}
    Should Be Equal    ${gate}[groups]    ${{ [{'name': 'srg-1', 'backup': False, 'sessions': 1}] }}    up1's groups: ${gate}

Backup Member Punts Nothing
    [Documentation]    SRG-10 (R-108): the bridge floods the PADI to
    ...    both members; the backup's punt gate drops it.
    ${through-up1} =    Punts Through    ${cp}    up-lab-1
    ${punts} =    Punts Through    ${cp}    up-lab-2
    Should Be True    ${through-up1} - ${punts_up1_before} >= 1    no punt came through the active member
    Should Be Equal As Integers    ${punts}    ${punts_up2_before}    the backup punted ${punts} frames (${punts_up2_before} before the subscriber)

The Gateway Answers A Ping From The Active Member Only
    [Documentation]    TR-459 R-109 and R-108 (#182) over PPPoE: the
    ...    bridge is made to forget the virtual MAC while the session
    ...    pings the gateway, so the requests flood to both members; the
    ...    active answers every one and the backup refuses every one at
    ...    ethernet-input, ahead of bng_pppoe, the virtual MAC having
    ...    left its port with the group's state.
    Gateway Pings Are Answered By The Active Alone    ${up1}    ${up2}    up-lab-2    pacc-up1

# --- Switchover to up2 ---

Switchover To up2 Announces The Session At Once
    [Documentation]    ADR 0035 (amending ADR 0032 point 8 and ADR 0034
    ...    point 4): the gratuitous ARP burst (ADR 0028 decision 5) is
    ...    per IPoE session address and a PPPoE session has none, so
    ...    the new active announces the session with its Echo-Request
    ...    from the virtual MAC the moment its port leaves backup. The
    ...    bridge moves the MAC on that frame and up2 decapsulates the
    ...    subscriber's upstream within a second of its gate opening,
    ...    before up1 is even told BACKUP. ADR 0038 point 6: the core's
    ...    best path moves to up2 within the budget and the downstream
    ...    is encapsulated there.
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    ${loss} =    Session Upstream Loss    ${subscribers}
    ${down} =    Session Downstream Loss    ${subscribers}
    Set Suite Variable    ${loss-before-move}    ${loss}
    Set Suite Variable    ${downstream-before-move}    ${down}
    Activate Member And Time The Move    ${up2}    ${CURDIR}/config/cp/active-up2.json    2

Switchover To up2 Activates The New Member First
    [Documentation]    SRG-16 (4.5.47.2): up2 reports ACTIVE before up1
    ...    is told BACKUP; the core's path moved with the activation
    ...    and both members' rendered files match what FRR runs.
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    50
    Core Route Should Be Via    ${core}    ${pool}    10.100.2.1
    FOR    ${prefix}    IN    ${slaac-pool}    ${pd-pool}
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up2}
    END
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

Every Session's Forwarding Member Moves With The Switchover
    [Documentation]    OS-28 (ADR 0044 point 6): forwarding-member moves
    ...    to up-lab-2 on the entry, the watch opened before the move
    ...    carries that one update, and the pppoe block is untouched.
    Wait For Subscriber Leaf    ${cp}    ${subscriber-id}    forwarding-member    up-lab-2    30s
    ${state} =    Subscriber State    ${cp}    ${subscriber-id}
    Should Be Equal    ${state}[status]    ESTABLISHED
    ${pppoe} =    Subscriber Block    ${state}    pppoe
    Should Be Equal As Integers    ${pppoe}[peer-mru]    1492
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    ppp    forwarding-member    up-lab-2    1

The Members' Operational State Moves With The Switchover
    [Documentation]    OS-27 (ADR 0044 points 3 and 6) for the PPPoE
    ...    group: each member's operational-state is what it last
    ...    reported, the requested state what the CP placed, and the
    ...    watch opened on the groups before the move carries each
    ...    member's update in the 4.5.47.2 order, up2 ACTIVE before up1
    ...    BACKUP.
    Wait For Member State    ${cp}    up-lab-2    ACTIVE
    Wait For Member State    ${cp}    up-lab-1    BACKUP
    Member Leaf Should Be    ${cp}    up-lab-2    requested-state    ACTIVE
    Member Leaf Should Be    ${cp}    up-lab-1    requested-state    BACKUP
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-2
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    members    operational-state    ACTIVE    2
    ${up2-active} =    Watch First Update Of    members    member[user-plane=up-lab-2]    operational-state    ACTIVE
    ${up1-backup} =    Watch First Update Of    members    member[user-plane=up-lab-1]    operational-state    BACKUP
    Should Be True    ${up2-active} >= 0 and ${up1-backup} >= 0    the watch missed a member's move (${up2-active}, ${up1-backup})
    Should Be True    ${up2-active} < ${up1-backup}    up1 reported BACKUP before up2 reported ACTIVE (4.5.47.2)

The Gateway Answers A Ping From up2 Only
    Gateway Pings Are Answered By The Active Alone    ${up2}    ${up1}    up-lab-1    pacc-up2

Echoes Stop On The Backup And Start On The New Active
    [Documentation]    PP-85 (R-108, 4.4.1), ADR 0032 point 8 as ADR
    ...    0035 amends it, ADR 0034 point 4: the gate moves with the
    ...    group's state; the new active starts from zero with its
    ...    activation echo as the stint's first request and nothing
    ...    missed; the old active's count freezes and it answers
    ...    nothing while backup. The client sees the same session
    ...    throughout.
    Wait For PPPoE Backup Gate    ${up1}    srg-1 backup
    PPPoE Backup Gate Should Be    ${up2}    no group marked backup
    ${sent-up1} =    PPPoE Echo Requests Sent    ${up1}
    ${answered-up1} =    PPPoE Echo Requests Answered    ${cp}    up-lab-1
    Wait Until Keyword Succeeds    15s    1s
    ...    PPPoE Echo Requests Sent Exceed    ${up2}    0
    Wait Until Keyword Succeeds    20s    1s
    ...    PPPoE Echoes Flow In VPP    ${up2}
    Sleep    10s    ten seconds in which the backup member must generate no Echo-Request
    ${after} =    PPPoE Echo Requests Sent    ${up1}
    Should Be Equal As Integers    ${after}    ${sent-up1}    up1 generated Echo-Requests while backup
    ${answered} =    PPPoE Echo Requests Answered    ${cp}    up-lab-1
    Should Be Equal As Integers    ${answered}    ${answered-up1}    up1 answered Echo-Requests while backup
    Verify No Session Flaps    ${subscribers}

Traffic Crosses up2 While It Is Active
    [Documentation]    The plugin on up2 decapsulates the session's
    ...    upstream (10 pps for 10 s) once the bridge moved the virtual
    ...    MAC on the announce.
    ${before} =    PPPoE Session RX Packets    ${up2}
    Sleep    10s    the 10 s up2's session frames are counted over
    ${after} =    PPPoE Session RX Packets    ${up2}
    ${delta} =    Evaluate    ${after} - ${before}
    Log    up2 decapsulated ${delta} packets while active    console=yes
    Should Be True    ${delta} >= 50    traffic did not move to up2 (${delta} packets)
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

A Circuit Joining And Leaving The Active Group Keeps Its Virtual MAC
    [Documentation]    ADR 0047 (rule 12): a spare circuit on the
    ...    group's port, added and then removed while up2 carries the
    ...    session, changes the group in place on both members; the
    ...    virtual MAC never leaves up2's port, the echo gate stays
    ...    where it was, and the session loses no more than it did
    ...    across the move.
    ${answered} =    PPPoE Echo Requests Answered    ${cp}    up-lab-1
    A Circuit Joins And Leaves The Group In Place    ${cp}    up-lab-2    up-lab-1
    ...    ${CURDIR}/config/cp/spare-circuit.json    /access/circuits/circuit[id=ac-spare]
    ${after} =    PPPoE Echo Requests Answered    ${cp}    up-lab-1
    Should Be Equal As Integers    ${after}    ${answered}    the backup answered Echo-Requests across the change
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

The Clamp Follows The Move To up2
    [Documentation]    ADR 0043 point 6: the new active rewrites the next
    ...    SYN with the same values, both directions, nothing
    ...    reprogrammed for it; up2's nodes count the rewrite.
    ${before} =    VPP Node Error Count    ${cp}    up-lab-2    bng-pppoe-input    mss_clamped
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up2}
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}    extra=--syn-ack
    ${after} =    VPP Node Error Count    ${cp}    up-lab-2    bng-pppoe-input    mss_clamped
    Should Be True    ${after} > ${before}    up2 did not count the rewrite (${before} before, ${after} after)

# --- Switchover back to up1 ---

Switchover Back To up1 Announces The Session At Once
    [Documentation]    ADR 0035 in the other direction (rule 10): up1's
    ...    port leaves backup, its activation echo moves the virtual MAC
    ...    back, the upstream is decapsulated on up1 within a second and
    ...    the core's best path follows within the budget.
    ${loss} =    Session Upstream Loss    ${subscribers}
    ${down} =    Session Downstream Loss    ${subscribers}
    Set Suite Variable    ${loss-before-move}    ${loss}
    Set Suite Variable    ${downstream-before-move}    ${down}
    Activate Member And Time The Move    ${up1}    ${CURDIR}/config/cp/active-up1.json    1

Switchover Back To up1 Moves The Echoes Back
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    FOR    ${prefix}    IN    ${slaac-pool}    ${pd-pool}
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
    END
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    PPPoE Backup Gate Should Be    ${up1}    no group marked backup
    Gateway Pings Are Answered By The Active Alone    ${up1}    ${up2}    up-lab-2    pacc-up1
    ${sent-up1} =    PPPoE Echo Requests Sent    ${up1}
    ${sent-up2} =    PPPoE Echo Requests Sent    ${up2}
    Wait Until Keyword Succeeds    15s    1s
    ...    PPPoE Echo Requests Sent Exceed    ${up1}    ${sent-up1}
    Sleep    10s    ten seconds in which the backup member must generate no Echo-Request
    ${after} =    PPPoE Echo Requests Sent    ${up2}
    Should Be Equal As Integers    ${after}    ${sent-up2}    up2 generated Echo-Requests while backup
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

Every Session's Forwarding Member Moves Back
    [Documentation]    OS-28, OS-40 in the other direction (rule 10): the
    ...    leaf names up-lab-1 again and the watch saw both moves (the
    ...    initial updates named up-lab-1 once already).
    Wait For Subscriber Leaf    ${cp}    ${subscriber-id}    forwarding-member    up-lab-1    30s
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    ppp    forwarding-member    up-lab-1    2
    ${lines} =    Stop gNMI Watch    ppp    ${watch}
    Log Many    @{lines}

The Members' Operational State Moves Back
    [Documentation]    OS-27 in the other direction (rule 10): up1
    ...    ACTIVE and up2 BACKUP again on the members, the watch saw
    ...    both moves in order.
    Wait For Member State    ${cp}    up-lab-1    ACTIVE
    Wait For Member State    ${cp}    up-lab-2    BACKUP
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-1
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    members    operational-state    BACKUP    2
    ${lines} =    Stop gNMI Watch    members    ${members-watch}
    Log Many    @{lines}
    ${up1-active} =    Evaluate    max(i for i, l in enumerate($lines) if 'member[user-plane=up-lab-1]' in l and '/operational-state ' in l and l.endswith(' "ACTIVE"'))
    ${up2-backup} =    Evaluate    max(i for i, l in enumerate($lines) if 'member[user-plane=up-lab-2]' in l and '/operational-state ' in l and l.endswith(' "BACKUP"'))
    Should Be True    ${up1-active} < ${up2-backup}    up2 reported BACKUP before up1 reported ACTIVE on the way back (4.5.47.2)

The Clamp Follows The Move Back To up1
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up1}
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}    extra=--syn-ack

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Verify Traffic Flowing    ${subscribers}    1    flows=6
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1    flows=6
    Should Be Equal As Integers    ${flapped}    0    the session renegotiated across the moves
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}

# --- The keepalive timeout through the routine ---

Ignored Echoes End The Session With A PADT
    [Documentation]    ADR 0032 points 4 and 7, ADR 0034 point 3, PP-88:
    ...    a fresh session from a client that sends no Echo-Requests of
    ...    its own (any valid echo from the peer is liveness under ADR
    ...    0032 point 7, so a client still probing would never time
    ...    out), then the client ignores ours. The active member counts
    ...    echo-misses misses and raises the keepalive event; the CP
    ...    ends the session with Lost Carrier through the one routine
    ...    and the PADT alone reaches the client (rfc2516 5.5), whose
    ...    session is Terminated. The backup reported nothing and no
    ...    event was dropped as non-active.
    Start BNG Blaster In Background    ${subscribers}    /config/config-silent.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Sessions In VPP    ${up2}    1
    ${timeouts} =    Count Log Lines    ${cp}    "msg":"session ended on the up
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    lcp-echo-request-ignore session-id 1
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait For New Log Line    ${cp}    "msg":"session ended on the up    ${timeouts}    60s
    Wait For Log Line    ${cp}    "msg":"session ended on the up    10s    "logical_up":"up-lab-1"
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    10s    "cause":2
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}
    ${events-up1} =    PPPoE Keepalive Events Sent    ${up1}
    Should Be True    ${events-up1} >= 1    up1 reported no keepalive timeout
    ${events-up2} =    PPPoE Keepalive Events Sent    ${up2}
    Should Be Equal As Integers    ${events-up2}    0    the backup reported a keepalive timeout
    ${dropped} =    Count Log Lines    ${cp}    "msg":"keepalive timeout dropped
    Should Be Equal As Integers    ${dropped}    0    an event was dropped as non-active
    Wait Until Keyword Succeeds    15s    1s
    ...    Sessions Established Should Be    ${subscribers}    0
    ${rc}    ${info} =    BNG Blaster CLI Command    ${subscribers}    session-info session-id 1
    Should Be Equal As Integers    ${rc}    0    ${info}
    ${state} =    Evaluate    json.loads($info)["session-info"]["session-state"]    modules=json
    Should Be Equal    ${state}    Terminated    the client did not take the PADT (${state})

# --- Admission with a member away (#366) ---

Subscribers Are Admitted With The Backup Stopped
    [Documentation]    ADR 0032 point 5 and ADR 0040 point 11 as amended
    ...    2026-11-10 (SGA-1 to SGA-3; TR-459 4.5.47.1, R-174): the
    ...    group is active on up1 and up2 is its backup. up2 is stopped
    ...    dead and the CP declares its association down; the dual-stack
    ...    subscriber then comes online through up1 alone, its PADI and
    ...    its IPv6CP admitted with the absent member logged by name and
    ...    nothing refused, and forwards both families.
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    ${refused} =    Count Log Lines    ${cp}    "msg":"pppoe padi refused
    Set Suite Variable    ${refused-before}    ${refused}
    ${declared} =    Count Log Lines    ${cp}    "msg":"association declared down, heartbeats missed"
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    Set Suite Variable    ${epochs-before-boot}    ${epochs}
    Stop Member    ${up2}
    Wait For New Log Line    ${cp}    "msg":"association declared down, heartbeats missed"    ${declared}    30s
    Log Line Present    ${cp}    "msg":"association declared down, heartbeats missed"    "logical_up":"up-lab-2"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Log Line Present    ${cp}    "msg":"pppoe padi with a member absent"    "logical_up":"up-lab-2"
    ${refused} =    Count Log Lines    ${cp}    "msg":"pppoe padi refused
    Should Be Equal As Integers    ${refused}    ${refused-before}    a PADI was refused with the backup away
    ${v6-refused} =    Count Log Lines    ${cp}    "msg":"pppoe ipv6 half refused"
    Should Be Equal As Integers    ${v6-refused}    0    the IPv6 half was refused with the backup away

The Booted Backup Holds The Sessions Admitted While It Was Away
    [Documentation]    SGA-4 (TR-459 4.4.1): up2 boots from its disk,
    ...    associates and takes the session, both halves, from its full
    ...    sync; its audit comes back clean and it reports the group
    ...    BACKUP with its gate closed.
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Boot Stopped Member    ${up2}
    Wait For New Dataplane Epoch    ${up2}    ${epochs-before-boot}
    Wait For PPPoE Sessions In VPP    ${up2}    1
    Wait For PPPoE Session Holding IPv6    ${up2}    2001:db8:3    2001:db8:3
    Wait For New Audit Clean    ${cp}    ${audits}
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Verify No Session Flaps    ${subscribers}

Switchover To The Returned Backup Carries Them
    [Documentation]    SGA-4, rule 10: the member that caught up serves
    ...    the session admitted while it was away. The group moves to
    ...    up2, its gate opens, the core's best path follows and every
    ...    flow runs on with no session renegotiated.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For PPPoE Backup Gate    ${up1}    srg-1 backup
    PPPoE Backup Gate Should Be    ${up2}    no group marked backup
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1    flows=6
    Should Be Equal As Integers    ${flapped}    0    the session renegotiated across the return

*** Keywords ***
Gateway Pings Are Answered By The Active Alone
    [Documentation]    As in 03 for the one PPPoE session: ten requests
    ...    toward the gateway while the bridge forgets the virtual MAC
    ...    on the active's port every half second; one reply per
    ...    request and no error at the client, the backup's
    ...    ethernet-input refusing what the flood brought it ("l3 mac
    ...    mismatch" moves), the active still decapsulating the upstream.
    [Arguments]    ${active}    ${backup}    ${backup-logical}    ${active-port}
    ${refused0} =    VPP Node Error Count    ${cp}    ${backup-logical}    ethernet-input    l3 mac mismatch
    ${rx0} =    PPPoE Session RX Packets    ${active}
    ICMP Clients Start    ${subscribers}
    FOR    ${i}    IN RANGE    10
        Forget MAC On Bridge    ${active-port}    ${virtual-mac}
        Sleep    0.5s    the pace of ten forgets over the five seconds the clients send in
    END
    Wait Until Keyword Succeeds    15s    1s
    ...    ICMP Clients Sent At Least    ${subscribers}    1    10
    Sleep    1s    the replies to the last requests arrive
    ICMP Clients Should Have Every Reply    ${subscribers}
    ${refused} =    VPP Node Error Count    ${cp}    ${backup-logical}    ethernet-input    l3 mac mismatch
    Log    ${backup} refused ${refused} frames for a MAC that is not its while backup (was ${refused0})    console=yes
    Should Be True    ${refused} > ${refused0}    no flooded gateway echo reached ${backup} (${refused})
    PPPoE Session RX Packets Exceed    ${active}    ${rx0}
    Verify No Session Flaps    ${subscribers}

Activate Member And Time The Move
    [Documentation]    Commits the group's new active and measures, from
    ...    the plugin's gate on that member reading active, how long the
    ...    subscriber's upstream takes to be decapsulated there (the
    ...    activation echo of ADR 0035 moves the virtual MAC on the
    ...    bridge, so the bound is one second, the plugin's tick, plus
    ...    the 10 pps flow's gap), how long the core's best path takes to
    ...    move to the member's loopback and how long until the
    ...    downstream is encapsulated there (ADR 0038 point 6, within the
    ...    move budget). Until the core moves, the old member's downstream
    ...    frames re-teach the bridge its port at 10 pps, and the echo
    ...    alone holds the MAC only until the next one.
    [Arguments]    ${up}    ${config}    ${member}
    ${rx0} =    PPPoE Session RX Packets    ${up}
    ${rx60} =    PPPoE Session RX6 Packets    ${up}
    ${tx0} =    PPPoE Session TX Packets    ${up}
    ${announced0} =    PPPoE Activation Echoes Sent    ${up}
    # The Set runs in the background while the gate is polled: the
    # activation is observed from the plugin, and gnmic's own docker
    # run has taken seconds to start on a loaded box (tests/03).
    ${set} =    Start Process    ${CONFIGURE_CP}    ${cp}    ${config}    stderr=STDOUT
    Wait Until Keyword Succeeds    30s    0.2s
    ...    PPPoE Backup Gate Should Be    ${up}    no group marked backup
    ${t0} =    Evaluate    time.time()    modules=time
    ${result} =    Wait For Process    ${set}    timeout=60s
    Should Be Equal As Integers    ${result.rc}    0    gNMI Set refused: ${result.stdout}
    Wait Until Keyword Succeeds    10s    0.1s
    ...    PPPoE Session RX Packets Exceed    ${up}    ${rx0}
    ${elapsed} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    PPPoE Session RX6 Packets Exceed    ${up}    ${rx60}
    ${elapsed6} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    10.254.0.${member}
    ${converged} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    PPPoE Session TX Packets Exceed    ${up}    ${tx0}
    ${downstream} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    ${announced} =    PPPoE Activation Echoes Sent    ${up}
    Log    ${up} decapsulated the upstream ${elapsed}s (IPv6 ${elapsed6}s) after its gate opened, the core's best path moved after ${converged}s, the downstream was encapsulated after ${downstream}s    console=yes
    Should Be True    ${elapsed6} <= 1.0    the IPv6 upstream reached ${up} ${elapsed6}s after activation
    Should Be True    ${announced} > ${announced0}    ${up} sent no activation echo
    Should Be True    ${elapsed} <= 1.0    the upstream reached ${up} ${elapsed}s after activation
    Should Be True    ${converged} <= ${move-budget}    the core's best path moved to ${up} ${converged}s after activation
    Should Be True    ${downstream} <= ${move-budget}    the downstream reached ${up} ${downstream}s after activation

Loss Since The Move Should Be Within A Second
    [Documentation]    bngblaster's flows run at 10 pps each way; the
    ...    sequence gaps counted since the baseline bound the outage the
    ...    subscriber saw across the move, upstream (the bridge's MAC
    ...    move) and downstream (the core's path move).
    [Arguments]    ${upstream}    ${downstream}
    ${loss} =    Session Upstream Loss    ${subscribers}
    ${delta-up} =    Evaluate    ${loss} - ${upstream}
    ${loss} =    Session Downstream Loss    ${subscribers}
    ${delta-down} =    Evaluate    ${loss} - ${downstream}
    Log    the subscriber lost ${delta-up} upstream and ${delta-down} downstream packets across the move    console=yes
    Should Be True    ${delta-up} <= 10    the upstream was down for more than a second (${delta-up} packets lost)
    Should Be True    ${delta-down} <= 10    the downstream was down for more than a second (${delta-down} packets lost)

Deploy Switchover Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Switchover Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    10-pppoe-switchover    ${cover-nodes}
