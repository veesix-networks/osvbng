# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Restart survival on the two-UP group, the exit of phase 1 (ADR 0046
point 8, research/restart-survival.md, RSV-10, RSV-12 to RSV-14,
RSV-18, RSV-23, RSV-25), with v0 15-ha-failover-pppoe and
32-ipoe-opdb-restore as the yardstick and every gap they left closed:
v0 asserted no flap count, no accounting, nothing after a failover's
IPv6, and ran PPP with a 300 s echo tolerance that hid unanswered
echoes.

One IPoE and one PPPoE subscriber, both dual stack, authenticated and
accounted by RADIUS, sit on the group of up1 and up2; the IPoE one is
changed by a CoA (the gold service profile and a new Class) before the
first case. bngblaster's LCP keepalive is a real CPE's patience, an
echo every 10 s and the session given up after 3 unanswered, so a gap
in the offloaded echo is a flap here. A third subscriber, on up2's
access1 in a group of one member, is the non-resilient half of R-174.

The group is `placement BALANCED` with the operator's active-member
(ADR 0065 point 6, vbng #486): a balanced group under a fault behaves
as a pinned one, so every promotion and every return below is the
Promoter's on a group whose active member the CP may also write, and
the CP writes none of its own here (the group always has a member as
its active).

Eight cases, one after the other on the same sessions: a CP restart,
an agent kill and a VPP kill on the active member, a VPP kill on the
backup, the backup's mirror wiped, the active's mirror wiped (the
group moves to up2), the active member stopped dead (the group moves
back to up1 on the missed heartbeats, and the member returns backup),
and the CP down while VPP is killed on the active. After every case
the grouped sessions held: no flap, every flow forwarding, both members
holding both sessions under the group's virtual MAC with the group
where it should be, the audit clean, no second Start and no
Accounting-On in the server's detail, no counter going backwards, and
the CoA's service on both members. At the end the next interims carry
the CoA's Class and each Stop counts what the subscriber sent through
every member across every restart.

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

Suite Setup         Deploy Restart Lab
Suite Teardown      Destroy Restart Lab

*** Variables ***
${lab-name}         osvbng-restart-survival
${lab-file}         ${CURDIR}/20-restart-survival.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${solo}             clab-${lab-name}-solo
${bridge}           osvbng-acc-rsv
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${coa-class}        0x636f612d636c617373
${vmac}             02:00:5e:00:01:01
${gateway}          10.1.1.1
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# Paired with config/subscribers/config.json: one IPoE (session 1)
# and one PPPoE (session 2), six flows each.
${sessions}         2
${flows}            6
# What the accounting may lose for good, summed over the cases so far
# (A Member's Forwarding Since Its Last Report Is Lost).
${LOSS_ALLOWED}     0
# How long before its Event-Timestamp an interim's counters can have
# been taken: the active member's report is at most half the 10 s push
# period old when the interim goes (ADR 0033 point 6, #299), the plugin
# dumps its counters once a second, and the timestamp is whole seconds.
${REPORT_AGE}       7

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
    [Documentation]    The group clears promote-on-isolation (ADR 0067
    ...    point 2, Brandon 2026-11-27): this suite proves a member's
    ...    return to the role it held, and after a VPP kill the lab
    ...    core's nine second BGP hold expires from the outage, a real
    ...    loss of the returned member's BGP that the trigger would
    ...    move the group on. tests/43 proves the trigger.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}

The Grouped Subscribers Come Online On Both Members With One Start Each
    [Documentation]    Hot standby (RSV-9): the IPoE and the PPPoE
    ...    session are on both members under the group's virtual MAC,
    ...    every flow verified; one Start each, and the one
    ...    Accounting-On of the fresh journal (ADR 0033 point 8) is the
    ...    count every case holds to.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    2
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    2
    ${ipoe} =    Evaluate    next(s for s in $table if s['acct'].startswith('sess-ac-ipoe-'))
    ${pppoe} =    Evaluate    next(s for s in $table if s['acct'].startswith('sess-ac-pppoe-'))
    Set Suite Variable    ${IPOE}    ${ipoe}
    Set Suite Variable    ${PPPOE}    ${pppoe}
    Set Suite Variable    @{GROUPED}    ${ipoe}[acct]    ${pppoe}[acct]
    ${on} =    Radius Event Count    ${freeradius}    Accounting-On
    Should Be Equal As Integers    ${on}    1    the fresh journal sent ${on} Accounting-On
    Set Suite Variable    ${ACCOUNTING_ON}    ${on}
    Members Hold The Grouped Sessions    ${up1}
    Members Hold The Grouped Sessions    ${up2}

The Subscriber Of A Group Of One Comes Online On up2 Alone
    [Documentation]    access1 is a port of up2 only, in a group of that one member:
    ...    its circuit and its session are on up2 and nowhere else, and
    ...    up1, which never holds the circuit, is not sent the session
    ...    (its audit stays clean).
    Start BNG Blaster In Background    ${solo}
    Wait For Sessions Established    ${solo}    1
    Wait For Sessions In VPP    ${up2}    1    prefix=10.1.9
    ${n} =    Sessions In VPP    ${up1}    10.1.9
    Should Be Equal As Integers    ${n}    0    up1 holds the solo session
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    3
    ${table} =    Session Table    ${cp}
    ${row} =    Evaluate    next(s for s in $table if s['acct'].startswith('sess-ac-solo-'))
    Set Suite Variable    ${SOLO_SESSION}    ${row}
    ${since} =    Get Time    epoch
    Wait Until Keyword Succeeds    60s    2s    Audit Clean Since    up-lab-1    ${since}
    Wait Until Keyword Succeeds    60s    2s    Audit Clean Since    up-lab-2    ${since}

The Single-Tagged Circuit's NAS-Port-Id Has No Trailing Separator
    [Documentation]    #295 (rfc2869 5.17): the default template
    ...    $circuit$:$svlan$.$cvlan$ on ac-solo, dot1q 300 and no inner
    ...    tag, renders "ac-solo:300", not "ac-solo:300.", in the Start
    ...    the server recorded.
    ${id} =    Radius Detail Last For    ${freeradius}    ${SOLO_SESSION}[acct]    Start    NAS-Port-Id
    Should Be Equal    ${id}    "ac-solo:300"

One Session Is Changed By CoA Before The First Case
    [Documentation]    RSV-24's lab half (ADR 0045, rfc5176 2.3): the
    ...    IPoE session takes the gold profile (its MSS clamp on both
    ...    members) and a new Class, which every later Accounting-Request
    ...    repeats; each case asserts the clamp and the profile held.
    ${out} =    Radclient    coa    Acct-Session-Id = "${IPOE}[acct]"\nVeesix-Service-Profile = "gold"\nClass = ${coa-class}
    Should Contain    ${out}    Received CoA-ACK
    CoA'd Service Holds

# --- The cases ---

A CP Restart Keeps Every Session Without A Second Start
    [Documentation]    RSV-7, RSV-18 (R-123, ADR 0046 point 6): the CP
    ...    replays its journal, re-associates both members and changes
    ...    nothing on either; the server hears no Start and no
    ...    Accounting-On.
    ${since} =    Get Time    epoch
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    Log Line Present    ${cp}    "msg":"sessions restored","count":3
    The Group Held    1    2    ${since}

A Later Release Reads A Field Of Every Session's Request Without A Renewal
    [Documentation]    ADR 0128 point 5: the CP restarts as a build that
    ...    reads what no release has read, the option codes of each
    ...    IPoE session's DHCPREQUEST, its DHCPv6 Option Request option
    ...    and the PPPoE session's PADR tags, from the requests the
    ...    sessions were admitted on, with no renewal between (BNG
    ...    Blaster's DHCPREQUEST carries no parameter request list,
    ...    so the codes stand for a field); then the release under test
    ...    comes back. Neither restart costs a session or a Start.
    ${since} =    Get Time    epoch
    ${before} =    Restart CP As A Later Release That Reads The Kept Requests    ${cp}
    Log Line Present    ${cp}    "msg":"sessions restored","count":3
    The Probe Read From Every Session    ${cp}    ${before}    2    dhcpv4_options    [53${SPACE}
    The Probe Read From Every Session    ${cp}    ${before}    1    dhcpv6_oro    [23]
    The Probe Read From Every Session    ${cp}    ${before}    1    pppoe_tags    0x0101
    Restart CP As The Release Under Test    ${cp}
    Log Line Present    ${cp}    "msg":"sessions restored","count":3
    The Group Held    1    2    ${since}
    [Teardown]    Run Keyword If Test Failed    Restart CP As The Release Under Test    ${cp}

An Agent Kill On The Active Member Adopts The Dataplane
    [Documentation]    ADR 0022 point 2: VPP keeps its PID, the new
    ...    agent adopts the live dataplane and its group, and the
    ...    sessions never leave it.
    ${since} =    Get Time    epoch
    ${pid} =    VPP PID    ${up1}
    ${adoptions} =    Count Log Lines    ${up1}    "msg":"dataplane adopted"
    Kill Agent    ${up1}
    Wait For New Log Line    ${up1}    "msg":"dataplane adopted"    ${adoptions}    30s
    ${new} =    VPP PID    ${up1}
    Should Be Equal    ${new}    ${pid}    VPP restarted across the agent kill
    The Group Held    1    2    ${since}

A VPP Kill On The Active Member Comes Back Active And Announces Once Its Sessions Are Back
    [Documentation]    RSV-14, RSV-23 (ADR 0022, ADR 0037): the new VPP
    ...    life is reprogrammed from the mirror with the group active,
    ...    the sessions back under the virtual MAC, and once the restore
    ...    has put them back the gateway's ARP Announcement is on the
    ...    access bridge again. The PPPoE session rides it inside the
    ...    CPE's echo tolerance; the reset is folded by the dataplane
    ...    epoch (RSV-16).
    ${since} =    Get Time    epoch
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${announces} =    Count Log Lines    ${up1}    "msg":"srg announced after the dataplane restart"
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${capture-file} =    Set Variable    ${out-dir}/${lab-name}-vpp-kill-active.pcap.txt
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${vmac} and ether dst ff:ff:ff:ff:ff:ff    ${capture-file}
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For New Log Line    ${up1}    "msg":"srg announced after the dataplane restart"    ${announces}    30s
    Sleep    2s    tcpdump hands on what the bridge carried within its buffer's second, and the capture is read after it
    ${frames} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    ${restored} =    Last Log Line    ${up1}    dataplane epoch started, reprogrammed from mirror
    ${restored-at} =    Log Line Time    ${restored}
    ${times} =    ARP Announcement Times In Capture    ${frames}    ${vmac}    ${gateway}
    ${after} =    Evaluate    [t for t in $times if float(t) >= ${restored-at}]
    Should Not Be Empty    ${after}    no ARP Announcement of the gateway after the restore at ${restored-at}: ${times}
    A Member's Forwarding Since Its Last Report Is Lost    10
    The Group Held    1    2    ${since}

A VPP Kill On The Backup Comes Back Backup With The Echo Gate Held
    [Documentation]    RSV-13 (TR-459 4.4.1, R-108): the backup's new
    ...    VPP life holds both sessions and the group backup from its
    ...    mirror, its PPPoE port gated: it generates no Echo-Request
    ...    and announces nothing. The solo session is back on it
    ...    from the mirror too (no new UP state epoch).
    ${since} =    Get Time    epoch
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    Kill VPP    ${up2}
    Wait For New Dataplane Epoch    ${up2}    ${epochs}    60s
    Wait For PPPoE Backup Gate    ${up2}    srg-1 backup
    Wait For Sessions In VPP    ${up2}    1    prefix=10.1.9
    Sleep    15s    three echo intervals in which the backup must generate no Echo-Request
    ${sent} =    PPPoE Echo Requests Sent    ${up2}
    Should Be Equal As Integers    ${sent}    0    the backup generated ${sent} Echo-Requests in three echo intervals
    ${announced} =    SRG Announced In VPP    ${up2}
    Should Be Equal As Integers    ${announced}    0    the backup announced the group
    SRG State In VPP Should Be    ${up2}    backup
    The Group Held    1    2    ${since}

A Wiped Mirror On The Backup Rebuilds It And Ends Only The Session Of The Group Of One
    [Documentation]    RSV-10, RSV-12 (R-124, R-174, R-166; ADR 0046
    ...    point 1): up2 returns with a new UP state epoch and an empty
    ...    dataplane. The CP deletes the one session on a circuit in no
    ...    group with a Lost Service Stop and keeps the group's; the full
    ...    sync gives the rejoining member both grouped sessions before
    ...    it could be promoted.
    ${since} =    Get Time    epoch
    ${drops} =    Count Log Lines    ${cp}    "msg":"up sessions dropped"
    Wipe UP State    ${up2}
    Wait For New Log Line    ${cp}    "msg":"up sessions dropped"    ${drops}    60s
    ${line} =    Last Log Line    ${cp}    "msg":"up sessions dropped"
    Should Contain    ${line}    "logical_up":"up-lab-2"
    Should Contain    ${line}    "deleted":1
    Wait Until Keyword Succeeds    30s    1s    Solo Session Has Ended With Lost Service
    Wait For Sessions In VPP    ${up2}    1    timeout=90s
    Wait For PPPoE Sessions In VPP    ${up2}    1    90s
    ${n} =    Sessions In VPP    ${up2}    10.1.9
    Should Be Equal As Integers    ${n}    0    the rebuilt up2 holds the dropped solo session
    The Group Held    1    2    ${since}

The Subscriber Of A Group Of One Re-Establishes On The Rebuilt Member
    [Documentation]    RSV-10: a non-resilient subscriber comes back by
    ...    establishing again, under a new Acct-Session-Id with its own
    ...    Start.
    # Its blaster still holds the lease the CP deleted, and its release
    # goes unanswered: a CPE power cycle, not a clean stop.
    Docker Exec    ${solo}    kill -9 $(pidof bngblaster)
    Start BNG Blaster In Background    ${solo}
    Wait For Sessions Established    ${solo}    1
    Wait For Sessions In VPP    ${up2}    1    prefix=10.1.9
    ${table} =    Session Table    ${cp}
    ${row} =    Evaluate    next(s for s in $table if s['acct'].startswith('sess-ac-solo-'))
    Should Not Be Equal    ${row}[acct]    ${SOLO_SESSION}[acct]
    Wait Until Keyword Succeeds    30s    2s
    ...    Radius Detail Should Have    ${freeradius}    Acct-Session-Id = "${row}[acct]"
    Set Suite Variable    ${SOLO_SESSION}    ${row}

A Wiped Mirror On The Active Member Switches The Group To up2
    [Documentation]    RSV-5, RSV-12 (R-174, ADR 0046 point 2): the
    ...    active member's new UP state epoch promotes up2 whatever the
    ...    leaf says, the core's best path moves with it, and up1 rejoins
    ...    backup with both sessions from the full sync; nothing is
    ...    dropped, up1 holding no solo session.
    ${since} =    Get Time    epoch
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    Wipe UP State    ${up1}
    Wait For New Log Line    ${cp}    "msg":"promoted on member loss"    ${promotions}    30s
    Log Line Present    ${cp}    "msg":"promoted on member loss"    "active_member":"up-lab-2","was":"up-lab-1"
    Wait For Sessions In VPP    ${up1}    1    timeout=90s
    Wait For PPPoE Sessions In VPP    ${up1}    1    90s
    A Member's Forwarding Since Its Last Report Is Lost    10
    The Group Held    2    1    ${since}

The Active Member Stopped Dead Promotes up1 And Returns Backup
    [Documentation]    RSV-6, RSV-23 (4.4.5 trigger 2, ADR 0046 point 2):
    ...    up2 stops where it stands, its heartbeats with it; three
    ...    missed and the CP promotes up1, the core's path moves, and
    ...    every flow forwards through up1 with the PPPoE session never
    ...    renegotiated. up2 boots with its disk and comes back backup
    ...    with both sessions, deleting nothing the CP's sync asserted
    ...    while its VPP was still starting: the promotion is never
    ...    reverted. RSV-26: the sync that reached up2 before its VPP
    ...    was up is what its restore takes the group from, so up2
    ...    never reports the group active and never announces it.
    ${since} =    Get Time    epoch
    ${promotions} =    Count Log Lines    ${cp}    "msg":"promoted on member loss"
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    ${deletes} =    Count Log Lines    ${up2}    "msg":"delete"
    Stop Member    ${up2}
    ${reports}    ${announces} =    Group Claims    ${cp}    ${up2}    up-lab-2    srg-1
    TRY
        Wait For New Log Line    ${cp}    "msg":"promoted on member loss"    ${promotions}    30s
        Log Line Present    ${cp}    "msg":"promoted on member loss"    "active_member":"up-lab-1","was":"up-lab-2"
        Wait For SRG State    ${cp}    up-lab-1    ACTIVE
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${sessions}
        Verify No Session Flaps    ${subscribers}
    FINALLY
        Boot Stopped Member    ${up2}
    END
    Wait For New Dataplane Epoch    ${up2}    ${epochs}    90s
    ${active} =    State Leaf    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/state/active-member
    Should Be Equal    ${active}    up-lab-1    the promotion was reverted
    ${after} =    Count Log Lines    ${up2}    "msg":"delete"
    Should Be Equal As Integers    ${after}    ${deletes}    up2 deleted entities at its boot
    Member Returned Without Claiming The Group    ${cp}    ${up2}    up-lab-2    srg-1    ${reports}    ${announces}
    A Member's Forwarding Since Its Last Report Is Lost    10
    The Group Held    1    2    ${since}

A VPP Kill On The Active Member With The CP Down Keeps Every Session
    [Documentation]    ADR 0003, ADR 0022 point 1, RSV-14, RSV-16: with
    ...    the CP stopped, up1's new VPP life restores the group active
    ...    and the sessions from its mirror and announces them, and
    ...    every flow forwards before the CP is back. The CP returns,
    ...    re-associates and folds the reset it never saw from the
    ...    record's last interim (ADR 0046 point 4).
    ${since} =    Get Time    epoch
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${announces} =    Count Log Lines    ${up1}    "msg":"srg announced after the dataplane restart"
    Stop CP    ${cp}
    TRY
        Kill VPP    ${up1}
        Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
        Wait For New Log Line    ${up1}    "msg":"srg announced after the dataplane restart"    ${announces}    30s
        Wait Until Keyword Succeeds    30s    2s
        ...    Every Session Flow Moves    ${subscribers}    ${sessions}
        Members Hold The Grouped Sessions    ${up1}
    FINALLY
        Start CP    ${cp}
    END
    # What up1 forwarded between the last acknowledged interim and the
    # kill is lost with the CP away (ADR 0046 point 4): up to the
    # interim interval.
    A Member's Forwarding Since Its Last Report Is Lost    60
    The Group Held    1    2    ${since}

# --- After every case ---

The Interims Continue With The CoA's Class
    [Documentation]    RSV-17, RSV-24: each grouped session's next
    ...    interim follows the last case, and the CoA'd session's
    ...    carries the CoA's Class over the Accept's.
    ${records} =    Radius Records    ${freeradius}
    ${counts} =    Evaluate    {i: sum(1 for r in $records if r['id'] == i and r['status'] == 'Interim-Update') for i in $GROUPED}
    Wait Until Keyword Succeeds    90s    5s    Every Session Has A New Interim    ${counts}
    ${class} =    Radius Detail Last For    ${freeradius}    ${IPOE}[acct]    Interim-Update    Class
    Should Be Equal    ${class}    ${coa-class}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}

Each Stop Counts What The Subscriber Sent Through Every Member
    [Documentation]    RSV-16, RAD-54 (rfc2866 5.5, rfc2869 2.1, ADR 0033
    ...    point 7, ADR 0046 point 4): the session's one Stop reports, in
    ...    Acct-Input-Packets, what bngblaster sent upstream less what
    ...    it saw lost, through up1, up2 and every VPP life of each,
    ...    within the slack below; never more than it sent. The CoA'd
    ...    Stop carries the CoA's Class.
    ${sent-ipoe}    ${lost-ipoe} =    Session Upstream Sent And Lost    ${subscribers}    1
    ${sent-pppoe}    ${lost-pppoe} =    Session Upstream Sent And Lost    ${subscribers}    2
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${sessions}    max_violated=12    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    a grouped session renegotiated across the cases
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Stop    3
    Stop Should Count    ${IPOE}[acct]    ${sent-ipoe}    ${lost-ipoe}
    Stop Should Count    ${PPPOE}[acct]    ${sent-pppoe}    ${lost-pppoe}
    ${class} =    Radius Detail Last For    ${freeradius}    ${IPOE}[acct]    Stop    Class
    Should Be Equal    ${class}    ${coa-class}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}
    Wait For Sessions Gone From VPP    ${up1}
    Wait For Sessions Gone From VPP    ${up2}
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}

*** Keywords ***
Deploy Restart Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Restart Lab
    # A member left stopped by a failed case cannot be stopped for its
    # coverage; continue it first.
    Run And Return Rc And Output    for p in $(docker top ${up2} -eo pid | tail -n +2); do sudo kill -CONT $p 2>/dev/null; done
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Keyword And Ignore Error    Stop BNG Blaster    ${solo}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    20-restart-survival    ${cover-nodes}

The Group Held
    [Documentation]    What every case leaves (ADR 0046 point 8): the
    ...    group active on the named member and backup on the other in
    ...    the tree and in bng_srg, the core's best path from the
    ...    active, both members holding both grouped sessions under the
    ...    virtual MAC with the backup's PPPoE port gated, both audits
    ...    clean since the case began, every flow forwarding, no flap,
    ...    the accounting invariants and the CoA's service.
    [Arguments]    ${active}    ${backup}    ${since}
    Wait For SRG State    ${cp}    up-lab-${active}    ACTIVE    60s
    Wait For SRG State    ${cp}    up-lab-${backup}    BACKUP    60s
    SRG State In VPP Should Be    ${up${active}}    active
    SRG State In VPP Should Be    ${up${backup}}    backup
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up${active}}
    Wait For Sessions In VPP    ${up${active}}    1
    Wait For Sessions In VPP    ${up${backup}}    1
    Wait For PPPoE Sessions In VPP    ${up${active}}    1
    Wait For PPPoE Sessions In VPP    ${up${backup}}    1
    Members Hold The Grouped Sessions    ${up${active}}
    Members Hold The Grouped Sessions    ${up${backup}}
    Wait For PPPoE Backup Gate    ${up${backup}}    srg-1 backup
    PPPoE Backup Gate Should Be    ${up${active}}    no group marked backup
    Wait Until Keyword Succeeds    90s    2s    Audit Clean Since    up-lab-1    ${since}
    Wait Until Keyword Succeeds    90s    2s    Audit Clean Since    up-lab-2    ${since}
    Wait Until Keyword Succeeds    60s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}
    CoA'd Service Holds
    The Next Interims Count The Forwarding

The Next Interims Count The Forwarding
    [Documentation]    RSV-16 at every case: an interim of each grouped
    ...    session after it counts what bngblaster sent upstream less
    ...    what it saw lost, through every member and every VPP life so
    ...    far, less what the cases so far may lose for good, and never
    ...    more than was sent. The interim and blaster's counters are
    ...    compared at the interim's own instant, not at whenever the
    ...    suite reads them (#299: the read lagged the interim by the
    ...    poll and the docker execs, which load stretched past any
    ...    fixed slack): blaster is sampled while the suite waits, and
    ...    the floor is the last sample read before the counters the
    ...    interim carries were taken, ${REPORT_AGE} s before its
    ...    Event-Timestamp. The ceiling is a read after the interim.
    ${records} =    Radius Records    ${freeradius}
    ${counts} =    Evaluate    {i: sum(1 for r in $records if r['id'] == i and r['status'] == 'Interim-Update') for i in $GROUPED}
    ${samples} =    Create List
    Wait Until Keyword Succeeds    150s    2s    Sample Until Every Session Has A Settled Interim    ${counts}    ${samples}
    Interim Should Count    ${IPOE}[acct]    1    ${counts}    ${samples}
    Interim Should Count    ${PPPOE}[acct]    2    ${counts}    ${samples}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}

Sample Until Every Session Has A Settled Interim
    [Documentation]    One sample of both sessions' upstream counters,
    ...    stamped once the reads have returned (so the counters are at
    ...    most the stamp's), then the check that each grouped session
    ...    has an interim since ${counts} whose counters were taken
    ...    after the first sample: the first interim may come too soon
    ...    after the case for any sample to precede it, and the next one
    ...    is an interval later.
    [Arguments]    ${counts}    ${samples}
    ${s1}    ${l1} =    Session Upstream Sent And Lost    ${subscribers}    1
    ${s2}    ${l2} =    Session Upstream Sent And Lost    ${subscribers}    2
    ${t} =    Evaluate    time.time()    modules=time
    Append To List    ${samples}    ${{ {'t': $t, '1': ($s1, $l1), '2': ($s2, $l2)} }}
    FOR    ${id}    IN    @{GROUPED}
        ${interim} =    Settled Interim    ${id}    ${counts}    ${samples}
        Should Not Be Equal    ${interim}    ${None}    no interim for ${id} since the last case taken after the first sample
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
    ${before} =    Evaluate    [s for s in $samples if s['t'] <= ${taken}][-1]['${blaster-id}'][0]
    ${sent}    ${lost} =    Session Upstream Sent And Lost    ${subscribers}    ${blaster-id}
    ${floor} =    Evaluate    ${before} - ${lost} - ${LOSS_ALLOWED}
    ${ceiling} =    Evaluate    int(${sent} * 1.02) + 50
    Log    ${acct}: interim ${interim}[in_packets] packets at ${interim}[event], sent ${before} by ${REPORT_AGE} s before it and ${sent} after, lost ${lost}, floor ${floor}, ceiling ${ceiling}    console=yes
    Should Be True    ${interim}[in_packets] >= ${floor}    the interim counted ${interim}[in_packets] of the ${before} sent before it and ${lost} lost: forwarding is missing
    Should Be True    ${interim}[in_packets] <= ${ceiling}    the interim counted ${interim}[in_packets] for ${sent} sent: forwarding was counted twice

A Member's Forwarding Since Its Last Report Is Lost
    [Documentation]    A member that dies takes with it what it forwarded
    ...    after its last report, which no fold can recover (ADR 0046
    ...    point 4): up to the stats interval (10 s), or with the CP away
    ...    up to the interim interval since the last acknowledged
    ...    interim, at the session's 30 upstream packets a second.
    [Arguments]    ${seconds}
    ${allowed} =    Evaluate    ${LOSS_ALLOWED} + ${seconds} * 30
    Set Suite Variable    ${LOSS_ALLOWED}    ${allowed}

Members Hold The Grouped Sessions
    [Documentation]    Both grouped sessions on the member under the
    ...    group's virtual MAC (TR-459 4.4.6): the same identity on
    ...    every member, whatever restarted.
    [Arguments]    ${up}
    ${macs} =    Session Local MACs In VPP    ${up}
    ${ipoe} =    Set Variable    ${IPOE}[ip]
    ${pppoe} =    Set Variable    ${PPPOE}[ip]
    ${a} =    Evaluate    $macs.get($ipoe)
    ${b} =    Evaluate    $macs.get($pppoe)
    Should Be Equal    ${a}    ${vmac}    the IPoE session on ${up}: ${macs}
    Should Be Equal    ${b}    ${vmac}    the PPPoE session on ${up}: ${macs}

CoA'd Service Holds
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${IPOE}[ip]    1300    1280
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${IPOE}[ip]    1300    1280
    Subscriber Leaf Should Be    ${cp}    ${IPOE}[id]    service-profile    gold

Audit Clean Since
    [Documentation]    The UP's latest audit verdict is clean and was
    ...    reached after the epoch given.
    [Arguments]    ${logical_up}    ${since}
    ${line} =    Last Log Line    ${cp}    "msg":"audit    "logical_up":"${logical_up}"
    Should Contain    ${line}    "msg":"audit clean"    ${logical_up}'s last audit: ${line}
    ${at} =    Log Line Time    ${line}
    Should Be True    ${at} > ${since}    no audit of ${logical_up} since the case began

Solo Session Has Ended With Lost Service
    ${cause} =    Radius Detail Last For    ${freeradius}    ${SOLO_SESSION}[acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Lost-Service
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Should Not Contain    ${ids}    ${SOLO_SESSION}[id]

Every Session Has A New Interim
    [Arguments]    ${counts}
    ${records} =    Radius Records    ${freeradius}
    FOR    ${id}    IN    @{GROUPED}
        ${n} =    Evaluate    sum(1 for r in $records if r['id'] == '${id}' and r['status'] == 'Interim-Update')
        Should Be True    ${n} > ${counts}[${id}]    no interim for ${id} since the last case
    END

Stop Should Count
    [Documentation]    The Stop's upstream packets against what blaster
    ...    sent and lost. Above: the session's control packets the
    ...    plugin counts and blaster's traffic counters leave out (its
    ...    renewals, the PPPoE echo answers), 2 percent. Below: what the
    ...    cases may lose for good, and a second of traffic between
    ...    the read and the stop.
    [Arguments]    ${acct}    ${sent}    ${lost}
    ${stop} =    Radius Detail Last For    ${freeradius}    ${acct}    Stop    Acct-Input-Packets
    ${floor} =    Evaluate    ${sent} - ${lost} - ${LOSS_ALLOWED} - 30
    ${ceiling} =    Evaluate    int(${sent} * 1.02)
    Log    ${acct}: Stop ${stop} packets, sent ${sent}, lost ${lost}, floor ${floor}, ceiling ${ceiling}    console=yes
    Should Be True    ${stop} >= ${floor}    the Stop counted ${stop} of the ${sent} sent and ${lost} lost: a member's forwarding is missing
    Should Be True    ${stop} <= ${ceiling}    the Stop counted ${stop} for ${sent} sent: a member's forwarding was counted twice
