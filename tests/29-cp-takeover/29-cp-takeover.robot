# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The CP takeover, the exit of ADR 0055 (point 9; research/cp-takeover.md
CPT-1, CPT-14 to CPT-16, CPT-20, CPT-25, CPT-26; design/cp-takeover.md
"The lab"), with tests/20 as the yardstick for the flap and accounting
assertions: v0 had no CP failover suite.

Two CP replicas, cp and cp2, elect the shard's leader through a Lease
on the k3s node and keep their configuration in its Secrets; the UPs
dial both and reach the one that serves. The follower is fed the
leader's journal and serves nothing else. On tests/20's sessions (an
IPoE and a PPPoE dual-stack subscriber on the group of up1 and up2,
RADIUS accounted, and a subscriber of a group of one on up2) the leader is
killed with records its follower had not taken, cut from the API, and
stopped gracefully, and the group is switched over under the new
leader. After every case the sessions held: no flap, every flow
forwarding, both members holding both sessions under the virtual MAC,
no second Start and no Accounting-On, no counter going backwards, and
the old leader back as a follower with zero lag. At the end each Stop
counts what the subscriber sent through every member and every leader,
and the storm suite's 4000 sessions measure the takeover's restore time
(CPT-25).

The RADIUS source address of tests/20's configuration is one replica's
and has no place in a configuration two replicas share: it is unset,
the platform chooses and NAS-Identifier names the NAS (rfc2865 4.1).
The dynamic authorization listener is enabled with no address (ADR
0056): the leader binds the unspecified address and replies from the
address the DAC sent to, so radclient reaches whichever replica leads
at its own address and the follower answers nothing. A CoA moves the
IPoE session's profile on both members before the first takeover, the
change holds across it and a CoA to the new leader lands, and a
Disconnect on the replica that leads at the end ends the solo
session (tests/18's cases on two replicas).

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
Resource            ../k3s.robot

Suite Setup         Deploy Takeover Lab
Suite Teardown      Destroy Takeover Lab

*** Variables ***
${lab-name}         osvbng-cp-takeover
${lab-file}         ${CURDIR}/29-cp-takeover.clab.yml
${repo}             ${CURDIR}/../..
${cp}               clab-${lab-name}-cp
${cp2}              clab-${lab-name}-cp2
${cp-addr}          172.31.100.10
${cp2-addr}         172.31.100.11
# The DAS is the leader's address on 3799 (Roles Are keeps ${das} and
# ${follower-das} with the roles); the client's secret in config.json.
${das}              ${EMPTY}
${follower-das}     ${EMPTY}
${coa-secret}       coasecret
${k3s}              clab-${lab-name}-k3s
${k3s-addr}         172.31.100.240
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${solo}             clab-${lab-name}-solo
${storm}            clab-${lab-name}-storm
${bridge}           osvbng-acc-cpt
${cover-nodes}      cp cp2 up1 up2
${cp-ns}            osvbng-cp
${lease}            osvbng-cp-shard-0
${sa-dir}           /tmp/vbng-lab/sa
${cp2-data}         /tmp/vbng-lab/cp2-data
# The reference Lease timings the CPs run with (ADR 0055 point 1).
${LEASE_DURATION}   15
${RENEW_DEADLINE}   10
${RETRY_PERIOD}     2
# A candidate reads the Lease every retry period stretched by up to a
# fifth (the reference's jitter, internal/cp/replica): the longest it
# goes between two reads.
${RETRY_JITTERED}   2.4
# Both replicas' accounting in one file, in the order the server
# received it (config/freeradius/detail).
${RADIUS_DETAIL}    /var/log/freeradius/radacct/detail-*
${vmac}             02:00:5e:00:01:01
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# Paired with config/subscribers/config.json: one IPoE (session 1)
# and one PPPoE (session 2), six flows each; config/storm/config.json
# holds the storm's count.
${sessions}         2
${flows}            6
${storm-sessions}   4000
# What the accounting may lose for good, summed over the cases so far
# (A Member's Forwarding Since Its Last Report Is Lost).
${LOSS_ALLOWED}     0
# How long before its Event-Timestamp an interim's counters can have
# been taken (tests/20).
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

One CP Leads And The Other Follows With Zero Lag
    [Documentation]    CPT-1, CPT-2, CPT-8, CPT-21, CPT-24 (ADR 0055
    ...    points 1 to 3 and 8): both replicas are candidates for the
    ...    shard's Lease through the service account; one acquires it
    ...    and serves, the other follows, serving its metrics alone,
    ...    dials the holder by name, is fed the leader's journal to
    ...    zero lag and is listed under the leader's replica state.
    Wait Until Keyword Succeeds    120s    2s    Roles From The Lease
    Wait For Log Line    ${LEADER}    "msg":"lease acquired","lease":"${lease}"    30s
    Wait For Log Line    ${LEADER}    "msg":"osvbng-cp serving"    60s
    Wait For Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    30s
    Wait For Log Line    ${FOLLOWER}    "msg":"shipping from"    30s    "holder":"${LEADER_NAME}"
    Wait For Log Line    ${LEADER}    "msg":"follower caught up"    30s    "follower":"${FOLLOWER_NAME}"
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    ${out} =    Run CLI    ${LEADER}    show    replica
    Should Contain    ${out}    role: LEADER
    Should Contain    ${out}    holder: ${LEADER_NAME}
    Should Contain    ${out}    follower[name=${FOLLOWER_NAME}]
    Follower Serves Only Its Metrics    ${FOLLOWER}
    ${metrics} =    Scrape CP Metrics    ${FOLLOWER}
    Should Contain    ${metrics}    osvbng_cp_leader 0
    ${metrics} =    Scrape CP Metrics    ${LEADER}
    Should Contain    ${metrics}    osvbng_cp_leader 1

Configuration Commits Over gNMI To The Leader
    [Documentation]    CPT-18, CPT-23 (ADR 0050, ADR 0055 point 5): the
    ...    configuration is committed on the leader and persists as a
    ...    generation Secret in the namespace through the chart's Role,
    ...    where the follower loads it at a takeover.
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/config.json
    ${type} =    Kubectl Should Succeed    get    secret    -n    ${cp-ns}    osvbng-cp-gen-1    -o    jsonpath={.type}
    Should Be Equal    ${type}    veesix.net/config-generation

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${LEADER}    up-lab-1
    Wait For Audit Clean    ${LEADER}    up-lab-2
    Wait For SRG State    ${LEADER}    up-lab-1    ACTIVE
    Wait For SRG State    ${LEADER}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    # The CP state epoch the UPs were welcomed under, which every
    # takeover must keep (CPT-12).
    ${welcome} =    Last Log Line    ${up1}    "msg":"welcome"
    ${epoch} =    Get Regexp Matches    ${welcome}    "cp_state_epoch":[^,}]+
    Set Suite Variable    ${STATE_EPOCH}    ${epoch}[0]

The Grouped Subscribers Come Online On Both Members With One Start Each
    [Documentation]    CPT-26's sessions, as tests/20: the IPoE and the
    ...    PPPoE session are on both members under the group's virtual
    ...    MAC, every flow verified; one Start each and the one
    ...    Accounting-On of the fresh journal (ADR 0033 point 8) are
    ...    the counts every case holds to. The follower is level with
    ...    their records before the first case (CPT-8).
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    2
    ${table} =    Session Table    ${LEADER}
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
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero

The Subscriber Of A Group Of One Comes Online On up2 Alone
    [Documentation]    access1 is a port of up2 only, in a group of that one member
    ...    (tests/20): its session is on up2 and nowhere else, and it
    ...    survives every takeover below as the grouped ones do.
    Start BNG Blaster In Background    ${solo}
    Wait For Sessions Established    ${solo}    1
    Wait For Sessions In VPP    ${up2}    1    prefix=10.1.9
    ${n} =    Sessions In VPP    ${up1}    10.1.9
    Should Be Equal As Integers    ${n}    0    up1 holds the session of the group of one
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    3
    ${table} =    Session Table    ${LEADER}
    ${row} =    Evaluate    next(s for s in $table if s['acct'].startswith('sess-ac-solo-'))
    Set Suite Variable    ${SOLO_SESSION}    ${row}
    ${since} =    Get Time    epoch
    Wait Until Keyword Succeeds    60s    2s    Audit Clean Since    up-lab-1    ${since}
    Wait Until Keyword Succeeds    60s    2s    Audit Clean Since    up-lab-2    ${since}

A CoA To The Leader Changes The IPoE Session On Both Members
    [Documentation]    ADR 0056, DA-1, DA-33, DA-36 (rfc5176 2.3; ADR
    ...    0045 points 6 and 10): the listener is enabled with no
    ...    address, so the leader binds 0.0.0.0:3799 and answers from
    ...    the address the DAC sent to (radclient verifies the reply's
    ...    authenticators and matches it by its socket); a CoA by
    ...    Acct-Session-Id to the replica that leads moves the IPoE
    ...    session to gold on both members and in the tree. The
    ...    follower holds no socket: the same request to it gets no
    ...    reply.
    Wait For Log Line    ${LEADER}    "msg":"radius dynamic authorization server listening"    30s    "listen":"0.0.0.0:3799"
    IPoE Session Clamp Should Be    ${up1}    ${IPOE}[ip]    1460    1440
    ${out} =    Radclient    coa    Acct-Session-Id = "${IPOE}[acct]"\nVeesix-Service-Profile = "gold"
    Should Contain    ${out}    Received CoA-ACK
    Should Not Contain    ${out}    Error-Cause
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${IPOE}[ip]    1300    1280
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${IPOE}[ip]    1300    1280
    Subscriber Leaf Should Be    ${LEADER}    ${IPOE}[id]    service-profile    gold
    ${out} =    Radclient    coa    Acct-Session-Id = "${IPOE}[acct]"\nVeesix-Service-Profile = "gold"    tries=1    to=${follower-das}
    Should Contain    ${out}    No reply from server
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero

# --- The cases ---

Killing The Leader Moves The Lease Inside Its Duration
    [Documentation]    CPT-1, CPT-16, CPT-17 (ADR 0055 points 1 to 3
    ...    and 7): the leader's shipping stream to its follower is cut
    ...    and the leader writes on (its stats folds), so the follower's
    ...    copy ends short of the leader's log; then the leader is
    ...    killed where it stands. The follower acquires the Lease
    ...    within its duration of the kill, restores the three sessions
    ...    from the shipped journal alone, and both UPs re-associate
    ...    with it through their address lists, well inside the fault
    ...    window.
    ${since} =    Get Time    epoch
    ${restores} =    Count Log Lines    ${FOLLOWER}    "msg":"sessions restored"
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    Netns Exec Should Succeed    ${LEADER}    iptables -I OUTPUT -p tcp --sport 9503 -j DROP
    Wait Until Keyword Succeeds    60s    2s    Follower Lag Should Exceed    0
    Kill CP    ${LEADER}
    ${killed-at} =    Evaluate    time.time()    modules=time
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    40s
    ${acquired} =    Last Log Line    ${FOLLOWER}    "msg":"lease acquired"
    ${acquired-at} =    Log Line Time    ${acquired}
    ${took} =    Evaluate    round(${acquired-at} - ${killed-at}, 2)
    Log    the Lease moved ${took} s after the kill    console=yes
    # The follower sees the leader's last renewal at its next read, up
    # to a jittered retry period after it was made; the Lease is free
    # its duration after that read; and the follower finds it free at
    # the read after, up to a period later again. A second for the
    # API's own calls. The bound had one period and no jitter, and
    # passed whenever the reads fell well (osvbng #1009).
    Should Be True    ${took} <= ${LEASE_DURATION} + 2 * ${RETRY_JITTERED} + 1    the Lease moved ${took} s after the kill, its duration ${LEASE_DURATION} s and two reads of ${RETRY_JITTERED} s
    Wait For New Log Line    ${FOLLOWER}    "msg":"sessions restored"    ${restores}    60s
    ${restored} =    Last Log Line    ${FOLLOWER}    "msg":"sessions restored"
    Should Contain    ${restored}    "count":3    the takeover restored: ${restored}
    ${restored-at} =    Log Line Time    ${restored}
    ${restore} =    Evaluate    round(${restored-at} - ${acquired-at}, 3)
    Log    the takeover restored 3 sessions ${restore} s after the acquisition    console=yes
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    60s
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    60s
    ${associated-at} =    Evaluate    time.time()    modules=time
    ${gap} =    Evaluate    round(${associated-at} - ${killed-at}, 2)
    Log    both UPs re-associated ${gap} s after the kill, the fault window 600 s    console=yes
    Should Be True    ${gap} < 120    the UPs re-associated ${gap} s after the kill
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    Set Suite Variable    ${SINCE}    ${since}

No Session Flapped Across The Takeover
    [Documentation]    CPT-12, CPT-13, CPT-15, CPT-16, CPT-20 (ADR 0055
    ...    point 5; ADR 0026, 0033 and 0046 as they stand for a
    ...    restart): the UPs' welcome from the new leader carries the
    ...    state epoch they hold, so neither ran R-173 and deleted
    ...    anything; the group held with both members holding both
    ...    sessions, every flow forwarding, no flap, no second Start,
    ...    no Accounting-On, and the interims monotonic on their
    ...    cadence, as the server's detail reads.
    FOR    ${up}    IN    ${up1}    ${up2}
        ${welcome} =    Last Log Line    ${up}    "msg":"welcome"
        Should Contain    ${welcome}    ${STATE_EPOCH}    ${up} was welcomed under another state epoch: ${welcome}
        ${lost} =    Count Log Lines    ${up}    "msg":"cp state lost, sessions deleted"
        Should Be Equal As Integers    ${lost}    0    ${up} deleted its sessions for a new state epoch
    END
    The Group Held    1    2    ${SINCE}

A Renewal During The Takeover Is Answered From The Shipped Lease
    [Documentation]    CPT-14 (ADR 0055 point 5; rfc2131 4.4.5): the
    ...    IPoE subscriber renews every 30 s, so a renewal falls in the
    ...    takeover and is retried until the new leader answers. The
    ...    profile's lease is 60 s with T1 at 30: bngblaster takes T1
    ...    from the ACK of its first REQUEST and half the lease from the
    ...    ACK of every renewal after it (bbl_dhcp.c), so only a T1 of
    ...    half the lease keeps it renewing every 30 s. With the lease
    ...    at 240 s it renewed once at 30 s and then every 120 s, and
    ...    the case failed whenever the leader was killed after that
    ...    first renewal. The first ACK the new leader sends that
    ...    subscriber is that renewal, for the address the shipped lease
    ...    holds and within one renewal interval of the restore, and it
    ...    admitted nothing anew: every session it serves came from the
    ...    shipped journal alone.
    Wait For Log Line    ${LEADER}    "msg":"dhcp reply","type":5    60s    "ip":"${IPOE}[ip]"
    ${first} =    Log Line Number    ${LEADER}    "msg":"dhcp reply","type":5    1    "ip":"${IPOE}[ip]"
    ${restored} =    Last Log Line    ${LEADER}    "msg":"sessions restored"
    ${first-at} =    Log Line Time    ${first}
    ${restored-at} =    Log Line Time    ${restored}
    ${gap} =    Evaluate    round(${first-at} - ${restored-at}, 2)
    Log    the IPoE renewal answered ${gap} s after the restore    console=yes
    Should Be True    ${gap} <= 45    the first renewal was answered ${gap} s after the restore, the renewal interval 30 s
    ${committed} =    Count Log Lines    ${LEADER}    "msg":"session committed"
    Should Be Equal As Integers    ${committed}    0    the new leader admitted ${committed} sessions anew
    ${table} =    Session Table    ${LEADER}
    ${accts} =    Evaluate    sorted(s['acct'] for s in $table)
    ${expected} =    Evaluate    sorted([$IPOE['acct'], $PPPOE['acct'], $SOLO_SESSION['acct']])
    Should Be Equal    ${accts}    ${expected}    the sessions on the new leader

The Old Leader Returns As A Follower By Snapshot
    [Documentation]    CPT-10 (ADR 0055 points 2 to 4): started again,
    ...    the killed replica finds the Lease held and follows; its tail
    ...    was written under a term the new leader did not lead (the
    ...    records the cut stream never carried), so the log cannot feed
    ...    it and the leader sends a snapshot; it applies it, is caught
    ...    up with zero lag, and serves nothing.
    ${feeds} =    Count Log Lines    ${LEADER}    "msg":"feeding a snapshot"
    ${applied} =    Count Log Lines    ${FOLLOWER}    "msg":"snapshot applied"
    ${followings} =    Count Log Lines    ${FOLLOWER}    "msg":"osvbng-cp following"
    Start CP    ${FOLLOWER}
    Wait For New Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    ${followings}    60s
    Wait For New Log Line    ${LEADER}    "msg":"feeding a snapshot"    ${feeds}    60s
    ${feed} =    Last Log Line    ${LEADER}    "msg":"feeding a snapshot"
    Should Contain    ${feed}    "follower":"${FOLLOWER_NAME}"    the snapshot went elsewhere: ${feed}
    Should Contain    ${feed}    "reason":"stale term"    the old leader was fed a snapshot for another reason: ${feed}
    Wait For New Log Line    ${FOLLOWER}    "msg":"snapshot applied"    ${applied}    60s
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    Follower Serves Only Its Metrics    ${FOLLOWER}

The CoA's Change Holds Across The Takeover And A CoA To The New Leader Lands
    [Documentation]    ADR 0056 point 4, ADR 0045 point 10 (rule 10):
    ...    the CoA's profile was journaled and shipped, so the new
    ...    leader restored it and both members still hold gold; the
    ...    new leader binds the listener on its own pod and a CoA to
    ...    it moves the session back to basic on both members; the old
    ...    leader, a follower now, answers nothing.
    IPoE Session Clamp Should Be    ${up1}    ${IPOE}[ip]    1300    1280
    IPoE Session Clamp Should Be    ${up2}    ${IPOE}[ip]    1300    1280
    Subscriber Leaf Should Be    ${LEADER}    ${IPOE}[id]    service-profile    gold
    Wait For Log Line    ${LEADER}    "msg":"radius dynamic authorization server listening"    30s    "listen":"0.0.0.0:3799"
    ${out} =    Radclient    coa    Acct-Session-Id = "${IPOE}[acct]"\nVeesix-Service-Profile = "basic"
    Should Contain    ${out}    Received CoA-ACK
    Should Not Contain    ${out}    Error-Cause
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${IPOE}[ip]    1460    1440
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${IPOE}[ip]    1460    1440
    Subscriber Leaf Should Be    ${LEADER}    ${IPOE}[id]    service-profile    basic
    ${out} =    Radclient    coa    Acct-Session-Id = "${IPOE}[acct]"\nVeesix-Service-Profile = "basic"    tries=1    to=${follower-das}
    Should Contain    ${out}    No reply from server
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero

A Leader Cut From The API Ends Its Associations Within The Renew Deadline
    [Documentation]    CPT-4, CPT-5 (ADR 0055 point 6): the leader can
    ...    no longer reach the API (its packets to the node dropped), so
    ...    it cannot renew, gives up at the renew deadline, ends every
    ...    association and exits non-zero. The follower acquires the
    ...    Lease once its duration has passed without a renewal and the
    ...    UPs re-associate with it under a higher epoch; the sessions
    ...    held course throughout. The exited replica is started again
    ...    by its supervisor (the lab's restart policy, the kubelet's
    ...    in the chart) and follows the new leader.
    ${since} =    Get Time    epoch
    ${epoch1} =    State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-1]/state/association-epoch
    ${epoch2} =    State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-2]/state/association-epoch
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${losses} =    Count Log Lines    ${LEADER}    "msg":"lease lost"
    ${followings} =    Count Log Lines    ${LEADER}    "msg":"osvbng-cp following"
    ${caught} =    Count Log Lines    ${FOLLOWER}    "msg":"follower caught up"
    ${restarts} =    Container Restarts    ${LEADER}
    Netns Exec Should Succeed    ${LEADER}    iptables -I OUTPUT -d ${k3s-addr} -j DROP
    ${cut-at} =    Evaluate    time.time()    modules=time
    Wait For New Log Line    ${LEADER}    "msg":"lease lost"    ${losses}    30s
    ${lost} =    Last Log Line    ${LEADER}    "msg":"lease lost"
    ${lost-at} =    Log Line Time    ${lost}
    ${took} =    Evaluate    round(${lost-at} - ${cut-at}, 2)
    Log    the leader gave the Lease up ${took} s after the cut    console=yes
    Should Be True    ${took} <= ${RENEW_DEADLINE} + ${RETRY_PERIOD} + 1    the leader gave up ${took} s after the cut, the renew deadline ${RENEW_DEADLINE} s
    Wait For Log Line    ${LEADER}    "msg":"osvbng-cp stopping","lease_lost":true    10s
    # The exit is non-zero, so the supervisor starts the replica again:
    # one more container restart, a new following life.
    Wait Until Keyword Succeeds    30s    1s    Container Restarts Should Exceed    ${LEADER}    ${restarts}
    Wait For New Log Line    ${LEADER}    "msg":"osvbng-cp following"    ${followings}    60s
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    40s
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    60s
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    60s
    ${new1} =    State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/association-epoch
    ${new2} =    State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-2]/state/association-epoch
    Should Be True    int('${new1}') > int('${epoch1}')    up-lab-1's epoch ${new1} is not above ${epoch1}
    Should Be True    int('${new2}') > int('${epoch2}')    up-lab-2's epoch ${new2} is not above ${epoch2}
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    Wait For New Log Line    ${LEADER}    "msg":"follower caught up"    ${caught}    60s
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    The Group Held    1    2    ${since}

A Graceful Stop Releases The Lease At Once
    [Documentation]    CPT-6 (ADR 0055 point 6): a SIGTERM ends the
    ...    leader's associations, stops its components and then empties
    ...    the Lease's holder, so the follower acquires at its next
    ...    retry, not after the Lease's duration; the sessions held, and
    ...    the stopped replica follows again.
    ${since} =    Get Time    epoch
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${releases} =    Count Log Lines    ${LEADER}    "msg":"lease released"
    Stop CP    ${LEADER}
    Wait For New Log Line    ${LEADER}    "msg":"lease released"    ${releases}    30s
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    15s
    ${released} =    Last Log Line    ${LEADER}    "msg":"lease released"
    ${acquired} =    Last Log Line    ${FOLLOWER}    "msg":"lease acquired"
    ${released-at} =    Log Line Time    ${released}
    ${acquired-at} =    Log Line Time    ${acquired}
    ${took} =    Evaluate    round(${acquired-at} - ${released-at}, 2)
    Log    the follower acquired ${took} s after the release    console=yes
    # One read of the follower's, jittered, and a second for the API.
    Should Be True    ${took} <= ${RETRY_JITTERED} + 1    the follower acquired ${took} s after the release, a read every ${RETRY_JITTERED} s at most
    Container Should Have Exited With    ${LEADER}    0
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    The Old Leader Follows Again
    The Group Held    1    2    ${since}

A Switchover Under The New Leader Moves The Group
    [Documentation]    CPT-19 and rule 10 (ADR 0055 consequences): the
    ...    group's active member is changed on the replica that leads
    ...    now; the switchover runs as on a CP that never changed, the
    ...    core's best path moves and the group holds on up2, and the
    ...    new generation is in the store both replicas read.
    ${since} =    Get Time    epoch
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/active-up2.json
    The Group Held    2    1    ${since}
    ${gens} =    Kubectl Should Succeed    get    secret    -n    ${cp-ns}    -l    osvbng.veesix.net/config-instance\=osvbng-cp    -o    name
    Should Contain    ${gens}    secret/osvbng-cp-gen-2

# --- After every case ---

The Interims Continue After The Takeovers
    [Documentation]    CPT-15: each grouped session's next interim
    ...    follows the last case under the replica that leads now, and
    ...    the accounting invariants hold over every leader's records.
    ${records} =    Radius Records    ${freeradius}
    ${counts} =    Evaluate    {i: sum(1 for r in $records if r['id'] == i and r['status'] == 'Interim-Update') for i in $GROUPED}
    Wait Until Keyword Succeeds    90s    5s    Every Session Has A New Interim    ${counts}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}

Each Stop Counts What The Subscriber Sent Through Every Member
    [Documentation]    CPT-15, RSV-16, RAD-54 (rfc2866 5.5, rfc2869 2.1,
    ...    ADR 0033 point 7, ADR 0046 point 4): the session's one Stop
    ...    reports, in Acct-Input-Packets, what bngblaster sent upstream
    ...    less what it saw lost, through up1 and up2 and under every
    ...    leader, within the slack below; never more than it sent.
    ${sent-ipoe}    ${lost-ipoe} =    Session Upstream Sent And Lost    ${subscribers}    1
    ${sent-pppoe}    ${lost-pppoe} =    Session Upstream Sent And Lost    ${subscribers}    2
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${sessions}    max_violated=12    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    a grouped session renegotiated across the cases
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Stop    2
    Stop Should Count    ${IPOE}[acct]    ${sent-ipoe}    ${lost-ipoe}
    Stop Should Count    ${PPPOE}[acct]    ${sent-pppoe}    ${lost-pppoe}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}
    Wait For Sessions Gone From VPP    ${up1}
    Wait For Sessions Gone From VPP    ${up2}
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For PPPoE Sessions Gone From VPP    ${up2}

# --- The restore time (CPT-25) ---

The Takeover Restores The Storm's Sessions
    [Documentation]    CPT-25 (TR-459 5.6 R-127): the storm suite's 4000
    ...    dual-stack IPoE sessions come up on the group under the
    ...    leader and the follower is level with them; the leader is
    ...    killed. The time from the follower's acquisition to its
    ...    sessions restored, with the session of the group of one among them, is
    ...    the number hot standby waits for, recorded in
    ...    design/cp-performance-and-logging.md.
    ${restores} =    Count Log Lines    ${FOLLOWER}    "msg":"sessions restored"
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    Start BNG Blaster In Background    ${storm}
    Wait For Sessions Established    ${storm}    ${storm-sessions}    timeout=300s
    Wait Until Keyword Succeeds    120s    2s    Follower Lag Should Be Zero
    Kill CP    ${LEADER}
    ${killed-at} =    Evaluate    time.time()    modules=time
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    40s
    Wait For New Log Line    ${FOLLOWER}    "msg":"sessions restored"    ${restores}    300s
    ${acquired} =    Last Log Line    ${FOLLOWER}    "msg":"lease acquired"
    ${restored} =    Last Log Line    ${FOLLOWER}    "msg":"sessions restored"
    ${count} =    Evaluate    ${storm-sessions} + 1
    Should Contain    ${restored}    "count":${count}    the takeover restored: ${restored}
    ${acquired-at} =    Log Line Time    ${acquired}
    ${restored-at} =    Log Line Time    ${restored}
    ${restore} =    Evaluate    round(${restored-at} - ${acquired-at}, 3)
    ${from-kill} =    Evaluate    round(${restored-at} - ${killed-at}, 2)
    Log    the takeover restored ${count} sessions ${restore} s after the acquisition, ${from-kill} s after the kill    console=yes
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    120s
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    120s
    ${associated-at} =    Evaluate    time.time()    modules=time
    ${gap} =    Evaluate    round(${associated-at} - ${killed-at}, 2)
    Log    both UPs re-associated ${gap} s after the kill with ${count} sessions    console=yes
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    The Old Leader Follows Again    120s
    Stop BNG Blaster    ${storm}

A Disconnect To The Replica That Leads Ends The Session Of The Group Of One
    [Documentation]    DA-1, DA-23, DA-35 (rfc5176 2.1, 2.3; TR-459
    ...    4.5.45) on the replica that leads after the last takeover:
    ...    the Disconnect-Request to its address is ACKed with
    ...    Admin-Reset from that address and port, the solo
    ...    session leaves up2 through the one routine and its Stop
    ...    carries Admin-Reset.
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${SOLO_SESSION}[acct]"
    Should Contain    ${out}    Received Disconnect-ACK
    Should Contain    ${out}    Acct-Terminate-Cause = Admin-Reset
    Should Not Contain    ${out}    Error-Cause
    Wait For Sessions Gone From VPP    ${up2}    prefix=10.1.9
    Wait For Log Line    ${LEADER}    "msg":"accounting stop acknowledged"    120s    "acct_session_id":"${SOLO_SESSION}[acct]"
    ${cause} =    Radius Detail Last For    ${freeradius}    ${SOLO_SESSION}[acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Admin-Reset
    Stop BNG Blaster    ${solo}

*** Keywords ***
Deploy Takeover Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Create Directory    ${TEST_LOG_DIR}
    # The second replica's journal and the service account directory
    # beside the CP data of common.robot; the directory is the suite's
    # to write.
    Run And Return Rc And Output    sudo rm -rf ${CP_DATA} ${cp2-data} ${sa-dir}
    Run And Return Rc And Output    sudo mkdir -p ${CP_DATA} ${cp2-data} ${sa-dir}
    Run And Return Rc And Output    sudo chown $(id -u):$(id -g) ${sa-dir}
    # The deploy blocks on the CPs, which wait for the node's token
    # (the topology's stages), so it runs in the background while the
    # service account is made on the node as soon as its API answers.
    ${deploy} =    Start Process
    ...    ${CLAB_DEPLOY} -t ${lab-file} --reconfigure
    ...    shell=True    stdout=${TEST_LOG_DIR}/${lab-name}-deploy.log    stderr=STDOUT
    TRY
        Wait Until Keyword Succeeds    180s    2s    Kubectl Should Succeed    get    --raw    /readyz
        Make The Service Account
    EXCEPT    AS    ${error}
        # The deploy runs on in the background and holds the deploy
        # lock while the CPs wait for a token that never comes: on the
        # first nightly (2026-11-25) a failed service account left it
        # holding the lock and every later suite's deploy waited out
        # the lock's 300 s and failed.
        Stop A Background Deploy    ${deploy}    ${lab-file}
        Fail    ${error}
    END
    ${result} =    Wait For Process    ${deploy}    timeout=300s    on_timeout=kill
    Log    ${result.stdout}
    Should Be Equal As Integers    ${result.rc}    0    containerlab deploy failed: ${result.stdout}

Make The Service Account
    [Documentation]    What the operator's namespace holds in the chart
    ...    (deploy/helm/osvbng-cp/templates/rbac.yaml): the ServiceAccount,
    ...    the Role on Secrets and Leases and its binding, rendered by
    ...    helm from the tree; then the node's server CA, the namespace
    ...    and a token of that account, in the directory both CPs mount
    ...    at the service account path. The token is written last: its
    ...    presence is the node's health, which the CPs wait for.
    Kubectl Should Succeed    create    namespace    ${cp-ns}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    helm template osvbng-cp ${repo}/deploy/helm/osvbng-cp -n ${cp-ns} -s templates/rbac.yaml | docker exec -i ${k3s} kubectl apply -n ${cp-ns} -f -
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${ca} =    Docker Exec Should Succeed    ${k3s}    cat /var/lib/rancher/k3s/server/tls/server-ca.crt
    Create File    ${sa-dir}/ca.crt    ${ca}\n
    Create File    ${sa-dir}/namespace    ${cp-ns}
    ${token} =    Kubectl Should Succeed    create    token    osvbng-cp    -n    ${cp-ns}    --duration\=24h
    Create File    ${sa-dir}/token    ${token}

Destroy Takeover Lab
    FOR    ${blaster}    IN    ${subscribers}    ${solo}    ${storm}
        Run Keyword And Ignore Error    Stop BNG Blaster    ${blaster}
    END
    Run Process    docker    exec    ${k3s}    kubectl    get    lease    -n    ${cp-ns}    -o    yaml
    ...    stdout=${TEST_LOG_DIR}/${lab-name}-lease.yaml    stderr=STDOUT
    Destroy Topology    ${lab-file}    ${cp}    ${cp2}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    29-cp-takeover    ${cover-nodes}

Lease Holder
    ${holder} =    Kubectl Should Succeed    get    lease    -n    ${cp-ns}    ${lease}    -o    jsonpath={.spec.holderIdentity}
    RETURN    ${holder}

Roles From The Lease
    [Documentation]    Whichever replica holds the Lease leads; the
    ...    suite follows the roles from there.
    ${holder} =    Lease Holder
    Should Be True    $holder in ('cp', 'cp2')    the Lease names "${holder}"
    ${other} =    Set Variable If    '${holder}' == 'cp'    cp2    cp
    Roles Are    ${holder}    ${other}

Roles Are
    [Arguments]    ${leader}    ${follower}
    # Before the suite variables below: Robot's variable names are
    # case-insensitive, so ${leader} reads ${LEADER} once that is set.
    ${leader-addr} =    Set Variable If    '${leader}' == 'cp'    ${cp-addr}    ${cp2-addr}
    ${follower-addr} =    Set Variable If    '${leader}' == 'cp'    ${cp2-addr}    ${cp-addr}
    Set Suite Variable    ${das}    ${leader-addr}:3799
    Set Suite Variable    ${follower-das}    ${follower-addr}:3799
    Set Suite Variable    ${LEADER_NAME}    ${leader}
    Set Suite Variable    ${FOLLOWER_NAME}    ${follower}
    Set Suite Variable    ${LEADER}    clab-${lab-name}-${leader}
    Set Suite Variable    ${FOLLOWER}    clab-${lab-name}-${follower}

Follower Lag
    ${lag} =    State Leaf    ${LEADER}    /system/state/replica/followers/follower[name=${FOLLOWER_NAME}]/state/lag
    RETURN    ${lag}

Follower Lag Should Be Zero
    ${lag} =    Follower Lag
    Should Be Equal As Strings    ${lag}    0    ${FOLLOWER_NAME} lags ${lag} generations

Follower Lag Should Exceed
    [Arguments]    ${generations}
    ${lag} =    Follower Lag
    Should Be True    int('${lag}') > ${generations}    ${FOLLOWER_NAME} lags ${lag} generations

Follower Serves Only Its Metrics
    [Documentation]    CPT-2: no SCi, CPRi, gNMI, ship or dynamic
    ...    authorization listener on a follower; the metrics listener
    ...    alone.
    [Arguments]    ${replica}
    ${listening} =    Netns Exec Should Succeed    ${replica}    ss -ltnH
    Should Contain    ${listening}    :9502    no metrics listener on ${replica}: ${listening}
    FOR    ${port}    IN    9500    9501    9339    9503
        Should Not Contain    ${listening}    :${port}    ${replica} listens on ${port}: ${listening}
    END
    ${udp} =    Netns Exec Should Succeed    ${replica}    ss -lunH
    Should Not Contain    ${udp}    :3799    ${replica} listens on 3799: ${udp}

The Old Leader Follows Again
    [Documentation]    The replica that led is started again, follows
    ...    the new leader and is caught up with zero lag.
    [Arguments]    ${timeout}=60s
    ${followings} =    Count Log Lines    ${FOLLOWER}    "msg":"osvbng-cp following"
    ${caught} =    Count Log Lines    ${LEADER}    "msg":"follower caught up"
    Start CP    ${FOLLOWER}
    Wait For New Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    ${followings}    60s
    Wait For New Log Line    ${LEADER}    "msg":"follower caught up"    ${caught}    ${timeout}
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero

Kill CP
    [Documentation]    The replica dies where it stands: no release, no
    ...    goodbye to the UPs.
    [Arguments]    ${cp}
    ${rc}    ${out} =    Run And Return Rc And Output    docker kill -s KILL ${cp}
    Should Be Equal As Integers    ${rc}    0    ${out}

Container Should Have Exited With
    [Arguments]    ${container}    ${code}
    ${rc}    ${out} =    Run And Return Rc And Output    docker inspect -f '{{.State.Running}} {{.State.ExitCode}}' ${container}
    Should Be Equal    ${out}    false ${code}    ${container}: running and exit code are ${out}

Container Restarts
    [Documentation]    How many times the supervisor started the
    ...    container again after its process exited on its own; a stop
    ...    or a kill from outside never counts.
    [Arguments]    ${container}
    ${rc}    ${out} =    Run And Return Rc And Output    docker inspect -f '{{.RestartCount}}' ${container}
    Should Be Equal As Integers    ${rc}    0    ${out}
    RETURN    ${out}

Container Restarts Should Exceed
    [Arguments]    ${container}    ${previous}
    ${n} =    Container Restarts    ${container}
    Should Be True    ${n} > ${previous}    ${container} was not started again (still ${n} restarts)

The Group Held
    [Documentation]    What every case leaves (tests/20, ADR 0046 point
    ...    8): the group active on the named member and backup on the
    ...    other in the tree and in bng_srg, the core's best path from
    ...    the active, both members holding both grouped sessions under
    ...    the virtual MAC with the backup's PPPoE port gated, both
    ...    audits clean on the leader since the case began, every flow
    ...    forwarding, no flap, and the accounting invariants.
    [Arguments]    ${active}    ${backup}    ${since}
    Wait For SRG State    ${LEADER}    up-lab-${active}    ACTIVE    60s
    Wait For SRG State    ${LEADER}    up-lab-${backup}    BACKUP    60s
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
    The Next Interims Count The Forwarding

The Next Interims Count The Forwarding
    [Documentation]    RSV-16 at every case (tests/20): an interim of
    ...    each grouped session after it counts what bngblaster sent
    ...    upstream less what it saw lost, through every member and
    ...    every leader so far, less what the cases so far may lose for
    ...    good, and never more than was sent; compared at the interim's
    ...    own instant from samples taken while the suite waits.
    ${records} =    Radius Records    ${freeradius}
    ${counts} =    Evaluate    {i: sum(1 for r in $records if r['id'] == i and r['status'] == 'Interim-Update') for i in $GROUPED}
    ${samples} =    Create List
    Wait Until Keyword Succeeds    150s    2s    Sample Until Every Session Has A Settled Interim    ${counts}    ${samples}
    Interim Should Count    ${IPOE}[acct]    1    ${counts}    ${samples}
    Interim Should Count    ${PPPOE}[acct]    2    ${counts}    ${samples}
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}

Sample Until Every Session Has A Settled Interim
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

Members Hold The Grouped Sessions
    [Documentation]    Both grouped sessions on the member under the
    ...    group's virtual MAC (TR-459 4.4.6), whichever replica leads.
    [Arguments]    ${up}
    ${macs} =    Session Local MACs In VPP    ${up}
    ${ipoe} =    Set Variable    ${IPOE}[ip]
    ${pppoe} =    Set Variable    ${PPPOE}[ip]
    ${a} =    Evaluate    $macs.get($ipoe)
    ${b} =    Evaluate    $macs.get($pppoe)
    Should Be Equal    ${a}    ${vmac}    the IPoE session on ${up}: ${macs}
    Should Be Equal    ${b}    ${vmac}    the PPPoE session on ${up}: ${macs}

Audit Clean Since
    [Documentation]    The UP's latest audit verdict on the leader is
    ...    clean and was reached after the epoch given.
    [Arguments]    ${logical_up}    ${since}
    ${line} =    Last Log Line    ${LEADER}    "msg":"audit    "logical_up":"${logical_up}"
    Should Contain    ${line}    "msg":"audit clean"    ${logical_up}'s last audit: ${line}
    ${at} =    Log Line Time    ${line}
    Should Be True    ${at} > ${since}    no audit of ${logical_up} since the case began

Every Session Has A New Interim
    [Arguments]    ${counts}
    ${records} =    Radius Records    ${freeradius}
    FOR    ${id}    IN    @{GROUPED}
        ${n} =    Evaluate    sum(1 for r in $records if r['id'] == '${id}' and r['status'] == 'Interim-Update')
        Should Be True    ${n} > ${counts}[${id}]    no interim for ${id} since the last case
    END

Stop Should Count
    [Documentation]    The Stop's upstream packets against what blaster
    ...    sent and lost (tests/20): above, the control packets the
    ...    plugin counts, 2 percent; below, what the cases may lose for
    ...    good and a second of traffic between the read and the stop.
    [Arguments]    ${acct}    ${sent}    ${lost}
    ${stop} =    Radius Detail Last For    ${freeradius}    ${acct}    Stop    Acct-Input-Packets
    ${floor} =    Evaluate    ${sent} - ${lost} - ${LOSS_ALLOWED} - 30
    ${ceiling} =    Evaluate    int(${sent} * 1.02)
    Log    ${acct}: Stop ${stop} packets, sent ${sent}, lost ${lost}, floor ${floor}, ceiling ${ceiling}    console=yes
    Should Be True    ${stop} >= ${floor}    the Stop counted ${stop} of the ${sent} sent and ${lost} lost: a member's forwarding is missing
    Should Be True    ${stop} <= ${ceiling}    the Stop counted ${stop} for ${sent} sent: a member's forwarding was counted twice
