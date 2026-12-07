# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The pair's CP failover without Kubernetes, the exit of ADR 0090
(point 10; research/cp-pair-lock.md CPP-1 to CPP-3, CPP-8, CPP-10,
CPP-11, CPP-13, CPP-15; design/cp-takeover.md "The pair without
Kubernetes").

Two CP replicas, cp and cp2, and a witness are the three voters of
the shard's lease; a replica leads while two of the three granted it.
tests/29's group of up1 and up2 carries an IPoE and a PPPoE
dual-stack subscriber, RADIUS accounted, and an ungrouped subscriber
on up2. The cases take the voters away one way at a time: the witness
stopped, the link between the two replicas cut, the leader killed,
the leader cut from both other voters, a graceful stop, and both
replicas started together. Every case ends with the group held and no
session flapped. The configuration is committed once, to the first
leader, and every later leader runs it from its own journal.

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

Suite Setup         Deploy Pair Lab
Suite Teardown      Destroy Pair Lab

*** Variables ***
${lab-name}         osvbng-cp-pair
${lab-file}         ${CURDIR}/50-cp-pair.clab.yml
${cp}               clab-${lab-name}-cp
${cp2}              clab-${lab-name}-cp2
${witness}          clab-${lab-name}-witness
${cp-addr}          172.31.100.10
${cp2-addr}         172.31.100.11
${witness-addr}     172.31.100.12
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${solo}             clab-${lab-name}-solo
${bridge}           osvbng-acc-cpp
${cover-nodes}      cp cp2 up1 up2
${lease}            osvbng-cp-shard-0
${cp2-data}         /tmp/osvbng-lab/cp2-data
${witness-data}     /tmp/osvbng-lab/witness-data
# The reference timings the CPs run with (ADR 0090 point 1).
${LEASE_DURATION}   ${15}
${RENEW_DEADLINE}   ${10}
${RETRY_PERIOD}     ${2}
${RADIUS_DETAIL}    /var/log/freeradius/radacct/detail-*
${vmac}             02:00:5e:00:01:01
${pool}             10.1.1.0/24
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${sessions}         2
${flows}            6
${LOSS_ALLOWED}     0

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

The Witness Serves Its Vote And Nothing Else
    [Documentation]    CPP-9 (ADR 0090 point 5): the witness is osvbng-cp
    ...    in witness mode, listening on its vote port alone, with its
    ...    terms file and nothing else in its data directory.
    Wait For Log Line    ${witness}    "msg":"osvbng-cp witness"    30s
    ${listening} =    Netns Exec Should Succeed    ${witness}    ss -ltnH
    Should Contain    ${listening}    :9504    the witness does not serve its vote: ${listening}
    FOR    ${port}    IN    9500    9501    9339    9502    9503
        Should Not Contain    ${listening}    :${port}    the witness listens on ${port}: ${listening}
    END
    ${rc}    ${files} =    Run And Return Rc And Output    sudo ls -A ${witness-data}
    Should Not Contain    ${files}    journal    the witness opened a journal: ${files}

One CP Leads And The Other Follows With Zero Lag
    [Documentation]    CPP-13 (ADR 0090 points 1 and 3; ADR 0055 points
    ...    2 and 3): both replicas are candidates; one wins two of the
    ...    three votes and serves, the other follows, serving its
    ...    metrics and its vote alone, dials the holder its voters
    ...    named and is fed the leader's journal to zero lag.
    Wait Until Keyword Succeeds    120s    2s    Roles From The Metrics
    Wait For Log Line    ${LEADER}    "msg":"lease acquired","lease":"${lease}"    30s    "backend":"pair"
    Wait For Log Line    ${LEADER}    "msg":"osvbng-cp serving"    60s
    Wait For Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    30s
    Wait For Log Line    ${FOLLOWER}    "msg":"shipping from"    60s    "holder":"${LEADER_NAME}"
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    ${out} =    Run CLI    ${LEADER}    show    replica
    Should Contain    ${out}    role: LEADER
    Should Contain    ${out}    follower[name=${FOLLOWER_NAME}]
    Follower Serves Only Its Metrics And Its Vote    ${FOLLOWER}
    Votes Should Be    ${LEADER}    3

Configuration Commits Over gNMI To The Leader
    [Documentation]    CPP-10 (ADR 0090 point 6): the configuration is
    ...    committed once, on the leader, where -config-store journal
    ...    keeps it as a journal record the follower receives.
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/../29-cp-takeover/config/cp/config.json
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${LEADER}    up-lab-1
    Wait For Audit Clean    ${LEADER}    up-lab-2
    Wait For SRG State    ${LEADER}    up-lab-1    ACTIVE
    Wait For SRG State    ${LEADER}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    ${welcome} =    Last Log Line    ${up1}    "msg":"welcome"
    ${epoch} =    Get Regexp Matches    ${welcome}    "cp_state_epoch":[^,}]+
    Set Suite Variable    ${STATE_EPOCH}    ${epoch}[0]

The Subscribers Come Online With One Start Each
    [Documentation]    tests/29's sessions: the IPoE and the PPPoE session
    ...    on both members under the virtual MAC, every flow verified,
    ...    one Start each and the fresh journal's one Accounting-On;
    ...    the ungrouped session on up2 alone.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Start BNG Blaster In Background    ${solo}
    Wait For Sessions Established    ${solo}    1
    Wait For Sessions In VPP    ${up2}    1    prefix=10.1.9
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    3
    ${table} =    Session Table    ${LEADER}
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

# --- The cases ---

The Witness Stopped Changes Nothing
    [Documentation]    CPP-2 (ADR 0090 point 1): with the witness gone
    ...    the leader renews on its own vote and its follower's, past
    ...    the lease's duration and more; nobody acquires and nothing
    ...    flaps. The witness started again is silent for the lease's
    ...    duration (CPP-5), then votes for the leader again.
    ${since} =    Get Time    epoch
    ${acquired} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${lost} =    Count Log Lines    ${LEADER}    "msg":"lease lost"
    Docker Should Succeed    stop    ${witness}
    TRY
        Sleep    ${LEASE_DURATION + 5}s    past a lease's duration without the witness
        Votes Should Be    ${LEADER}    2
        Log Count Should Be    ${FOLLOWER}    "msg":"lease acquired"    ${acquired}
        Log Count Should Be    ${LEADER}    "msg":"lease lost"    ${lost}
    FINALLY
        Docker Should Succeed    start    ${witness}
    END
    Wait Until Keyword Succeeds    ${LEASE_DURATION + 15}s    1s    Votes Should Be    ${LEADER}    3
    The Group Held    1    2    ${since}

A Cut Between The Boxes Keeps The Leader
    [Documentation]    CPP-1 (ADR 0090 point 1, research/cp-pair-lock.md
    ...    "The lock", the cut link): the two replicas cannot reach each
    ...    other and both reach the witness. The witness granted the
    ...    leader, so the follower wins one vote, its own, and stays a
    ...    follower; the leader renews on its own vote and the witness's.
    ...    No second leader, no loss, nothing flaps; once the cut heals
    ...    the follower is fed to zero lag again.
    ${since} =    Get Time    epoch
    ${acquired} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${lost} =    Count Log Lines    ${LEADER}    "msg":"lease lost"
    ${peer} =    Set Variable If    '${LEADER_NAME}' == 'cp'    ${cp2-addr}    ${cp-addr}
    Cut    ${LEADER}    ${peer}
    TRY
        Sleep    ${LEASE_DURATION + 10}s    past a lease's duration with the boxes apart
        Votes Should Be    ${LEADER}    2
        Log Count Should Be    ${FOLLOWER}    "msg":"lease acquired"    ${acquired}
        Log Count Should Be    ${LEADER}    "msg":"lease lost"    ${lost}
        ${metrics} =    Scrape CP Metrics    ${FOLLOWER}
        ${lines} =    Evaluate    $metrics.splitlines()
        List Should Contain Value    ${lines}    osvbng_cp_leader 0
        Votes Should Be    ${FOLLOWER}    1
    FINALLY
        Heal    ${LEADER}    ${peer}
    END
    Wait Until Keyword Succeeds    60s    1s    Follower Lag Should Be Zero
    The Group Held    1    2    ${since}

Killing The Leader Moves The Lead Inside Its Duration
    [Documentation]    CPP-2, CPP-15 (ADR 0090 point 3; ADR 0055 point
    ...    5): the leader dies where it stands. Its grants run out on the
    ...    follower's voter and the witness a lease's duration after its
    ...    last renewal, and the follower acquires on those two, restores
    ...    the sessions from its shipped journal, runs the configuration
    ...    its journal holds, and both UPs re-associate with it.
    ${since} =    Get Time    epoch
    ${restores} =    Count Log Lines    ${FOLLOWER}    "msg":"sessions restored"
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    Kill CP    ${LEADER}
    ${killed-at} =    Evaluate    time.time()    modules=time
    Set Suite Variable    ${SINCE}    ${since}
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    40s
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    ${line} =    Last Log Line    ${LEADER}    "msg":"lease acquired"
    ${acquired-at} =    Log Line Time    ${line}
    ${took} =    Evaluate    round(${acquired-at} - ${killed-at}, 2)
    Log    the lead moved ${took} s after the kill    console=yes
    Should Be True    ${took} <= ${LEASE_DURATION} + 2 * ${RETRY_PERIOD} + 2    the lead moved ${took} s after the kill, the lease ${LEASE_DURATION} s
    Wait For New Log Line    ${LEADER}    "msg":"sessions restored"    ${restores}    60s
    ${restored} =    Last Log Line    ${LEADER}    "msg":"sessions restored"
    Should Contain    ${restored}    "count":3    the takeover restored: ${restored}
    Wait For State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    60s
    Wait For State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    60s

No Session Flapped Across The Takeover
    [Documentation]    CPP-10, CPP-11, CPP-15 (ADR 0055 point 5 as it
    ...    stands for a restart): the new leader welcomes the UPs under
    ...    the state epoch they hold, so neither deleted anything; it
    ...    runs the generation the first leader committed, read from its
    ...    own journal, since the group it reports was only ever
    ...    committed there; it talks to the Redis on its own box; the
    ...    group held with no flap, no second Start and no
    ...    Accounting-On.
    FOR    ${up}    IN    ${up1}    ${up2}
        ${welcome} =    Last Log Line    ${up}    "msg":"welcome"
        Should Contain    ${welcome}    ${STATE_EPOCH}    ${up} was welcomed under another state epoch: ${welcome}
        ${deleted} =    Count Log Lines    ${up}    "msg":"cp state lost, sessions deleted"
        Should Be Equal As Integers    ${deleted}    0    ${up} deleted its sessions for a new state epoch
    END
    The Group Held    1    2    ${SINCE}

The Old Leader Returns As A Follower
    [Documentation]    CPP-13 (ADR 0055 points 2 to 4): started again, the
    ...    killed replica's voter is silent for a lease's duration
    ...    (CPP-5), it finds the lead held and follows, fed to zero lag.
    The Old Leader Follows Again    90s
    Follower Serves Only Its Metrics And Its Vote    ${FOLLOWER}

A Leader Cut From Both Voters Exits And The Follower Leads
    [Documentation]    CPP-3 (ADR 0090 point 3, ADR 0055 point 6): the
    ...    leader reaches neither its peer nor the witness, so its renew
    ...    rounds win one vote; it gives up at the renew deadline, ends
    ...    its associations and exits non-zero, before the other voters'
    ...    grants run out. The follower acquires once they have, the UPs
    ...    re-associate with it under a higher epoch, and the exited
    ...    replica, started again by its supervisor, follows once the cut
    ...    heals.
    ${since} =    Get Time    epoch
    ${epoch1} =    State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-1]/state/association-epoch
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${losses} =    Count Log Lines    ${LEADER}    "msg":"lease lost"
    ${followings} =    Count Log Lines    ${LEADER}    "msg":"osvbng-cp following"
    ${restarts} =    Container Restarts    ${LEADER}
    # The cut sits on the two other voters, so it holds while the old
    # leader's container restarts in a fresh namespace: its box stays
    # isolated, as a real one would.
    ${leader-addr} =    Set Variable If    '${LEADER_NAME}' == 'cp'    ${cp-addr}    ${cp2-addr}
    ${old} =    Set Variable    ${LEADER}
    ${peer} =    Set Variable    ${FOLLOWER}
    Cut    ${peer}    ${leader-addr}
    Cut    ${witness}    ${leader-addr}
    TRY
        ${cut-at} =    Evaluate    time.time()    modules=time
        Wait For New Log Line    ${old}    "msg":"lease lost"    ${losses}    30s
        ${lost} =    Last Log Line    ${old}    "msg":"lease lost"
        ${lost-at} =    Log Line Time    ${lost}
        ${took} =    Evaluate    round(${lost-at} - ${cut-at}, 2)
        Log    the leader gave the lead up ${took} s after the cut    console=yes
        Should Be True    ${took} <= ${RENEW_DEADLINE} + ${RETRY_PERIOD} + 1    the leader gave up ${took} s after the cut, the renew deadline ${RENEW_DEADLINE} s
        Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    40s
        ${acquired} =    Last Log Line    ${FOLLOWER}    "msg":"lease acquired"
        ${acquired-at} =    Log Line Time    ${acquired}
        Should Be True    ${acquired-at} > ${lost-at}    the follower led at ${acquired-at}, before the old leader gave up at ${lost-at}
        Wait Until Keyword Succeeds    30s    1s    Container Restarts Should Exceed    ${old}    ${restarts}
    FINALLY
        Run Keyword And Ignore Error    Heal    ${peer}    ${leader-addr}
        Run Keyword And Ignore Error    Heal    ${witness}    ${leader-addr}
    END
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    60s
    Wait For State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    60s
    ${new1} =    State Leaf    ${FOLLOWER}    /user-planes/user-plane[name=up-lab-1]/state/association-epoch
    Should Be True    int('${new1}') > int('${epoch1}')    up-lab-1's epoch ${new1} is not above ${epoch1}
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    Wait For New Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    ${followings}    60s
    Wait Until Keyword Succeeds    90s    1s    Follower Lag Should Be Zero
    The Group Held    1    2    ${since}

A Graceful Stop Hands Over At Once
    [Documentation]    CPP-8 (ADR 0090 point 3, ADR 0055 point 6): a
    ...    SIGTERM ends the leader's associations, then releases its
    ...    grants on every voter, so the follower acquires at its next
    ...    attempt, well inside a lease's duration.
    ${since} =    Get Time    epoch
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    Docker Should Succeed    stop    ${LEADER}
    ${stopped-at} =    Evaluate    time.time()    modules=time
    Wait For Log Line    ${LEADER}    "msg":"lease released"    10s
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    20s
    ${line} =    Last Log Line    ${FOLLOWER}    "msg":"lease acquired"
    ${acquired-at} =    Log Line Time    ${line}
    ${took} =    Evaluate    round(${acquired-at} - ${stopped-at}, 2)
    Log    the lead moved ${took} s after the stop    console=yes
    Should Be True    ${took} < ${LEASE_DURATION}    the lead moved ${took} s after a graceful stop
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    The Old Leader Follows Again    90s
    The Group Held    1    2    ${since}

Started Together Exactly One Leads
    [Documentation]    CPP-13 (ADR 0090 points 2 and 3): both replicas
    ...    stopped and started at once. Their own voters are silent for a
    ...    lease's duration, so neither leads until two votes can be
    ...    won, then exactly one does and the other follows; the UPs
    ...    forwarded throughout on the fault window.
    ${since} =    Get Time    epoch
    ${a} =    Count Log Lines    ${cp}    "msg":"lease acquired"
    ${b} =    Count Log Lines    ${cp2}    "msg":"lease acquired"
    Docker Should Succeed    stop    ${cp}    ${cp2}
    Docker Should Succeed    start    ${cp}    ${cp2}
    Wait Until Keyword Succeeds    90s    2s    Roles From The Metrics
    Sleep    ${LEASE_DURATION}s    a lease's duration in which the other might also lead
    ${a2} =    Count Log Lines    ${cp}    "msg":"lease acquired"
    ${b2} =    Count Log Lines    ${cp2}    "msg":"lease acquired"
    ${new} =    Evaluate    (${a2} - ${a}) + (${b2} - ${b})
    Should Be Equal As Integers    ${new}    1    ${new} acquisitions after the joint start
    Roles From The Metrics
    Wait For State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-1]/state/associated    True    60s
    Wait For State Leaf    ${LEADER}    /user-planes/user-plane[name=up-lab-2]/state/associated    True    60s
    Wait Until Keyword Succeeds    90s    1s    Follower Lag Should Be Zero
    The Group Held    1    2    ${since}

*** Keywords ***
Deploy Pair Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Run And Return Rc And Output    sudo rm -rf ${cp2-data} ${witness-data}
    Run And Return Rc And Output    sudo mkdir -p ${cp2-data} ${witness-data}
    Deploy Topology    ${lab-file}

Destroy Pair Lab
    FOR    ${blaster}    IN    ${subscribers}    ${solo}
        Run Keyword And Ignore Error    Stop BNG Blaster    ${blaster}
    END
    Destroy Topology    ${lab-file}    ${cp}    ${cp2}    ${witness}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    50-cp-pair    ${cover-nodes}

Roles From The Metrics
    [Documentation]    Exactly one replica reports itself the leader;
    ...    the suite follows the roles from there.
    ${m1} =    Scrape CP Metrics    ${cp}
    ${m2} =    Scrape CP Metrics    ${cp2}
    # The sample line, not a substring: the metric's HELP text reads
    # "osvbng_cp_leader 1 while this replica holds...".
    ${l1} =    Evaluate    'osvbng_cp_leader 1' in $m1.splitlines()
    ${l2} =    Evaluate    'osvbng_cp_leader 1' in $m2.splitlines()
    Should Be True    ${l1} != ${l2}    cp leads ${l1}, cp2 leads ${l2}
    IF    ${l1}
        Roles Are    cp    cp2
    ELSE
        Roles Are    cp2    cp
    END

Roles Are
    [Arguments]    ${leader}    ${follower}
    Set Suite Variable    ${LEADER_NAME}    ${leader}
    Set Suite Variable    ${FOLLOWER_NAME}    ${follower}
    Set Suite Variable    ${LEADER}    clab-${lab-name}-${leader}
    Set Suite Variable    ${FOLLOWER}    clab-${lab-name}-${follower}

Votes Should Be
    [Documentation]    The grants of the replica's last lease round
    ...    (CPP-12).
    [Arguments]    ${replica}    ${n}
    ${metrics} =    Scrape CP Metrics    ${replica}
    ${lines} =    Evaluate    $metrics.splitlines()
    List Should Contain Value    ${lines}    osvbng_cp_lease_votes ${n}    ${replica}'s last round: ${metrics}

Log Count Should Be
    [Arguments]    ${container}    ${pattern}    ${n}
    ${now} =    Count Log Lines    ${container}    ${pattern}
    Should Be Equal As Integers    ${now}    ${n}    ${container} logged ${pattern} ${now} times, ${n} before

Docker Should Succeed
    [Arguments]    @{args}
    ${rc}    ${out} =    Run And Return Rc And Output    docker ${{' '.join($args)}}
    Should Be Equal As Integers    ${rc}    0    docker ${args}: ${out}

Cut
    [Documentation]    Every packet between the container and the address
    ...    dropped, both ways, in the container's namespace.
    [Arguments]    ${container}    ${addr}
    Netns Exec Should Succeed    ${container}    iptables -I INPUT -s ${addr} -j DROP
    Netns Exec Should Succeed    ${container}    iptables -I OUTPUT -d ${addr} -j DROP

Heal
    [Arguments]    ${container}    ${addr}
    Netns Exec    ${container}    iptables -D INPUT -s ${addr} -j DROP
    Netns Exec    ${container}    iptables -D OUTPUT -d ${addr} -j DROP

Follower Lag
    ${lag} =    State Leaf    ${LEADER}    /system/state/replica/followers/follower[name=${FOLLOWER_NAME}]/state/lag
    RETURN    ${lag}

Follower Lag Should Be Zero
    ${lag} =    Follower Lag
    Should Be Equal As Strings    ${lag}    0    ${FOLLOWER_NAME} lags ${lag} generations

Follower Serves Only Its Metrics And Its Vote
    [Documentation]    CPP-2 of ADR 0055 on a pair: no SCi, CPRi, gNMI or
    ...    ship listener on a follower; its metrics and its vote alone.
    [Arguments]    ${replica}
    ${listening} =    Netns Exec Should Succeed    ${replica}    ss -ltnH
    Should Contain    ${listening}    :9502    no metrics listener on ${replica}: ${listening}
    Should Contain    ${listening}    :9504    no vote listener on ${replica}: ${listening}
    FOR    ${port}    IN    9500    9501    9339    9503
        Should Not Contain    ${listening}    :${port}    ${replica} listens on ${port}: ${listening}
    END

The Old Leader Follows Again
    [Documentation]    The replica that led is started again, follows the
    ...    new leader and is caught up with zero lag.
    [Arguments]    ${timeout}=60s
    ${followings} =    Count Log Lines    ${FOLLOWER}    "msg":"osvbng-cp following"
    Start CP    ${FOLLOWER}
    Wait For New Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    ${followings}    60s
    Wait Until Keyword Succeeds    ${timeout}    1s    Follower Lag Should Be Zero

Kill CP
    [Arguments]    ${container}
    ${rc}    ${out} =    Run And Return Rc And Output    docker kill -s KILL ${container}
    Should Be Equal As Integers    ${rc}    0    ${out}

Container Restarts
    [Arguments]    ${container}
    ${rc}    ${out} =    Run And Return Rc And Output    docker inspect -f '{{.RestartCount}}' ${container}
    Should Be Equal As Integers    ${rc}    0    ${out}
    RETURN    ${out}

Container Restarts Should Exceed
    [Arguments]    ${container}    ${previous}
    ${n} =    Container Restarts    ${container}
    Should Be True    ${n} > ${previous}    ${container} was not started again (still ${n} restarts)

The Group Held
    [Documentation]    tests/29's invariants after a case: the group
    ...    active on the named member and backup on the other, the core's
    ...    best path from the active, both members holding both grouped
    ...    sessions under the virtual MAC with the backup's PPPoE port
    ...    gated, both audits clean on the leader since the case began,
    ...    every flow forwarding, no flap, and the accounting invariants.
    [Arguments]    ${active}    ${backup}    ${since}
    Wait For SRG State    ${LEADER}    up-lab-${active}    ACTIVE    60s
    Wait For SRG State    ${LEADER}    up-lab-${backup}    BACKUP    60s
    SRG State In VPP Should Be    ${up${active}}    active
    SRG State In VPP Should Be    ${up${backup}}    backup
    Wait Until Keyword Succeeds    60s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up${active}}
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
    Sessions Established Should Be    ${solo}    1
    Accounting Should Hold    ${freeradius}    ${ACCOUNTING_ON}    @{GROUPED}

Members Hold The Grouped Sessions
    [Arguments]    ${up}
    ${macs} =    Session Local MACs In VPP    ${up}
    ${ipoe} =    Set Variable    ${IPOE}[ip]
    ${pppoe} =    Set Variable    ${PPPOE}[ip]
    ${a} =    Evaluate    $macs.get($ipoe)
    ${b} =    Evaluate    $macs.get($pppoe)
    Should Be Equal    ${a}    ${vmac}    the IPoE session on ${up}: ${macs}
    Should Be Equal    ${b}    ${vmac}    the PPPoE session on ${up}: ${macs}

Audit Clean Since
    [Arguments]    ${logical_up}    ${since}
    ${line} =    Last Log Line    ${LEADER}    "msg":"audit    "logical_up":"${logical_up}"
    Should Contain    ${line}    "msg":"audit clean"    ${logical_up}'s last audit: ${line}
    ${at} =    Log Line Time    ${line}
    Should Be True    ${at} > ${since}    no audit of ${logical_up} since the case began
