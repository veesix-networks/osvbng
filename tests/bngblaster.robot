# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       bngblaster as the subscriber and core oracle. It
...                 runs for as long as the suite wants with a control
...                 socket for live counters, and writes its JSON
...                 report on SIGINT. "Never pauses" is the report's
...                 violated-flows counters at 0; "hitless" is
...                 sessions-flapped at 0; "forwards" is every
...                 session-traffic flow verified by blaster's own
...                 receive side.
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            common.robot

*** Variables ***
${BLASTER_CONFIG}       /config/config.json
${BLASTER_REPORT}       /tmp/report.json
${BLASTER_SOCKET}       /run/bngblaster.sock

*** Keywords ***
Start BNG Blaster In Background
    [Arguments]    ${container}    ${config}=${BLASTER_CONFIG}
    Docker Exec    ${container}    rm -f ${BLASTER_REPORT} ${BLASTER_SOCKET}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${container} bngblaster -C ${config} -J ${BLASTER_REPORT} -L /tmp/bngblaster.log -S ${BLASTER_SOCKET} -b -f
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait Until Keyword Succeeds    30s    1s
    ...    BNG Blaster Is Running    ${container}

BNG Blaster Is Running
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-counters
    Should Be Equal As Integers    ${rc}    0    control socket not ready

Stop BNG Blaster
    [Documentation]    SIGINT is blaster's clean stop and writes the
    ...    report; the keyword returns once the report exists. From a
    ...    suite teardown on a kept lab it does nothing, so the
    ...    standing lab keeps its subscribers for the next case (ADR
    ...    0063); a case's own stop still stops. The clean stop releases
    ...    every session at the stop rate first, so a large wave names a
    ...    longer timeout.
    [Arguments]    ${container}    ${timeout}=60s
    ${keep} =    Lab Is Kept
    ${in_test} =    In A Test
    IF    ${keep} and not ${in_test}    RETURN
    # The image carries pidof, not pkill.
    Docker Exec    ${container}    kill -INT $(pidof bngblaster)
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    BNG Blaster Report Written    ${container}

BNG Blaster Report Written
    [Arguments]    ${container}
    ${rc}    ${out} =    Docker Exec    ${container}    test -s ${BLASTER_REPORT}
    Should Be Equal As Integers    ${rc}    0    report not written yet

BNG Blaster CLI Command
    [Arguments]    ${container}    ${command}
    ${rc}    ${out} =    Docker Exec    ${container}    bngblaster-cli ${BLASTER_SOCKET} ${command}
    RETURN    ${rc}    ${out}

BNG Blaster Counter
    [Documentation]    One field of the live session-counters, parsed
    ...    here rather than through a shell quoting layer.
    [Arguments]    ${container}    ${field}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-counters
    Should Be Equal As Integers    ${rc}    0    session-counters failed: ${out}
    ${value} =    Evaluate    json.loads($out)["session-counters"].get($field, 0)    modules=json
    RETURN    ${value}

BNG Blaster Stream Stats
    [Documentation]    The live stream-stats dictionary (raw and session
    ...    streams: total-flows, verified-flows and the rest), for the
    ...    cases whose traffic is a configured stream rather than
    ...    session-traffic.
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-stats
    Should Be Equal As Integers    ${rc}    0    stream-stats failed: ${out}
    ${stats} =    Evaluate    json.loads($out)["stream-stats"]    modules=json
    RETURN    ${stats}

Session Upstream Loss
    [Documentation]    Packets of one session's upstream session-traffic
    ...    flow that blaster's receive side saw missing (sequence gaps),
    ...    from session-info; the outage bound of a move.
    [Arguments]    ${container}    ${session_id}=1
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${loss} =    Evaluate    json.loads($out)["session-info"]["session-traffic"]["upstream-ipv4-loss"]    modules=json
    RETURN    ${loss}

Session Downstream Loss
    [Documentation]    The downstream counterpart: packets of the
    ...    session's downstream flow (core to subscriber) missing at
    ...    the access side; the bound of the downstream outage a move
    ...    causes while the core's route converges.
    [Arguments]    ${container}    ${session_id}=1
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${loss} =    Evaluate    json.loads($out)["session-info"]["session-traffic"]["downstream-ipv4-loss"]    modules=json
    RETURN    ${loss}

Session Downstream Received
    [Documentation]    Packets of the session's downstream flow that
    ...    reached the subscriber. The loss above moves only when a later
    ...    packet arrives, so it says nothing of a flow that stopped.
    [Arguments]    ${container}    ${session_id}=1
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${n} =    Evaluate    json.loads($out)["session-info"]["session-traffic"]["downstream-ipv4-rx-packets"]    modules=json
    RETURN    ${n}

ICMP Clients
    [Documentation]    blaster's ICMP clients (one per session when the
    ...    access interface names an icmp-client-group-id), each with
    ...    its send, received and errors counts and state.
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    icmp-clients detail
    Should Be Equal As Integers    ${rc}    0    icmp-clients failed: ${out}
    ${clients} =    Evaluate    json.loads($out)["icmp-clients"]    modules=json
    RETURN    ${clients}

ICMP Clients Start
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    icmp-clients-start
    Should Be Equal As Integers    ${rc}    0    icmp-clients-start failed: ${out}

ICMP Clients Sent At Least
    [Documentation]    Every one of the expected clients has sent the
    ...    given number of requests.
    [Arguments]    ${container}    ${expected}    ${count}
    ${clients} =    ICMP Clients    ${container}
    ${n} =    Get Length    ${clients}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} ICMP clients, want ${expected}
    FOR    ${c}    IN    @{clients}
        Should Be True    ${c}[send] >= ${count}    client ${c}[session-id] sent ${c}[send] of ${count}
    END

ICMP Clients Should Have Every Reply
    [Documentation]    Each client got exactly one reply per request
    ...    and no error: no loss, and no second answerer either.
    [Arguments]    ${container}
    ${clients} =    ICMP Clients    ${container}
    FOR    ${c}    IN    @{clients}
        Log    icmp client ${c}[session-id]: sent ${c}[send] received ${c}[received] errors ${c}[errors] (${c}[result])    console=yes
        Should Be Equal As Integers    ${c}[received]    ${c}[send]    client ${c}[session-id] received ${c}[received] replies for ${c}[send] requests
        Should Be Equal As Integers    ${c}[errors]    0    client ${c}[session-id] saw ${c}[errors] ICMP errors
    END

Sessions Established Should Be
    [Arguments]    ${container}    ${expected}
    ${n} =    BNG Blaster Counter    ${container}    sessions-established
    Should Be Equal As Integers    ${n}    ${expected}    ${n} of ${expected} sessions established

Wait For Sessions Established
    [Arguments]    ${container}    ${expected}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Sessions Established Should Be    ${container}    ${expected}

Verify No Session Flaps
    [Arguments]    ${container}
    ${flapped} =    BNG Blaster Counter    ${container}    sessions-flapped
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated

Verify Traffic Flowing
    [Documentation]    Every session-traffic flow verified by blaster's
    ...    receive side, access to core and back: 2 per session, or 6
    ...    for a dual-stack session (IPv4, the IPv6 address and the
    ...    delegated prefix, each both ways).
    [Arguments]    ${container}    ${sessions}    ${flows}=2
    ${verified} =    BNG Blaster Counter    ${container}    session-traffic-flows-verified
    ${expected} =    Evaluate    ${sessions} * ${flows}
    Should Be True    ${verified} >= ${expected}    ${verified} of ${expected} flows verified

Wait For Traffic Flowing
    [Arguments]    ${container}    ${sessions}    ${timeout}=60s    ${flows}=2
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    Verify Traffic Flowing    ${container}    ${sessions}    ${flows}

Session Info Field
    [Documentation]    One field of a session's session-info (the
    ...    DHCPv6 state, the IA_NA address, the delegated prefix, the
    ...    lifetimes bngblaster reports).
    [Arguments]    ${container}    ${session_id}    ${field}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${value} =    Evaluate    json.loads($out)["session-info"].get($field)    modules=json
    RETURN    ${value}

Session Traffic Field
    [Documentation]    One counter of a session's session-traffic block
    ...    (downstream-ipv4-rx-packets, downstream-ipv6-rx-packets, the
    ...    loss counters): what moves while a flow is alive.
    [Arguments]    ${container}    ${session_id}    ${field}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${value} =    Evaluate    json.loads($out)["session-info"]["session-traffic"][$field]    modules=json
    RETURN    ${value}

Session Traffic Field Exceeds
    [Arguments]    ${container}    ${session_id}    ${field}    ${before}
    ${now} =    Session Traffic Field    ${container}    ${session_id}    ${field}
    Should Be True    ${now} > ${before}    ${field} of session ${session_id} stands at ${now} (was ${before})

Stream Flows Verified
    [Documentation]    Configured streams verified by blaster's receive
    ...    side (a stream with direction both is two flows); the
    ...    session traffic above is counted apart from these.
    [Arguments]    ${container}
    ${verified} =    BNG Blaster Counter    ${container}    stream-traffic-flows-verified
    RETURN    ${verified}

Stream Flows Verified Should Be
    [Arguments]    ${container}    ${expected}
    ${verified} =    Stream Flows Verified    ${container}
    Should Be Equal As Integers    ${verified}    ${expected}    ${verified} stream flows verified, want ${expected}

Stream Flow RX Packets
    [Documentation]    Packets blaster's receive side saw for one
    ...    configured stream flow (flow ids count from 1 in the order
    ...    the streams are configured, per session), from stream-info.
    [Arguments]    ${container}    ${flow_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-info flow-id ${flow_id}
    Should Be Equal As Integers    ${rc}    0    stream-info failed: ${out}
    ${n} =    Evaluate    json.loads($out)["stream-info"]["rx-packets"]    modules=json
    RETURN    ${n}

Every Stream Flow Moves
    [Documentation]    Each configured stream flow received packets
    ...    within the window: forwarding now, which the cumulative
    ...    verified count cannot say after a move.
    [Arguments]    ${container}    ${flows}    ${window}=3s
    ${before} =    Create List
    FOR    ${id}    IN RANGE    1    ${flows} + 1
        ${n} =    Stream Flow RX Packets    ${container}    ${id}
        Append To List    ${before}    ${n}
    END
    ${ids} =    Evaluate    list(range(1, ${flows} + 1))
    Wait Until Keyword Succeeds    ${window}    200ms
    ...    Stream Flows Should Have Moved    ${container}    ${ids}    ${before}    ${window}

Wait For Stream Flows Verified
    [Arguments]    ${container}    ${expected}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    Stream Flows Verified Should Be    ${container}    ${expected}

Report Field
    [Documentation]    A python expression over r, the report object.
    [Arguments]    ${container}    ${expression}
    ${rc}    ${out} =    Docker Exec    ${container}    cat ${BLASTER_REPORT}
    Should Be Equal As Integers    ${rc}    0    report read failed: ${out}
    ${r} =    Evaluate    json.loads($out)["report"]    modules=json
    ${value} =    Evaluate    ${expression}
    RETURN    ${value}

Verify Report
    [Documentation]    After Stop BNG Blaster: flows verified for the
    ...    run and the outage bound. violated-flows counts flows that
    ...    saw loss; 0 is "traffic never paused".
    [Arguments]    ${container}    ${sessions}    ${max_violated}=0    ${flows}=2
    ${verified} =    Report Field    ${container}    $r["session-traffic"].get("verified-flows", 0)
    ${violated} =    Report Field    ${container}    sum(v for k, v in $r["session-traffic"].items() if k.startswith("violated-flows"))
    ${flapped} =    Report Field    ${container}    $r.get("sessions-flapped", 0)
    Log    verified ${verified}, violated ${violated}, flapped ${flapped}    console=yes
    # A violation is a flow whose first packet arrived more than 1, 2
    # or 3 seconds of its rate after it started (bbl_stats.c
    # rx_first_seq); which direction and family says where it waited.
    IF    ${violated} > ${max_violated}
        ${which} =    Report Field    ${container}    {k: v for k, v in $r["session-traffic"].items() if k.startswith("violated-flows") and v}
        Log    violated flows: ${which}    console=yes
    END
    ${expected} =    Evaluate    ${sessions} * ${flows}
    Should Be True    ${verified} >= ${expected}    ${verified} of ${expected} flows verified
    Should Be True    ${violated} <= ${max_violated}    traffic paused: ${violated} violated flows
    RETURN    ${flapped}

Session Info Field Should Match
    [Documentation]    One session-info field equals the value, for a
    ...    wait on a state (the DHCPv6 state reaching Bound).
    [Arguments]    ${container}    ${session_id}    ${field}    ${expected}
    ${value} =    Session Info Field    ${container}    ${session_id}    ${field}
    Should Be Equal As Strings    ${value}    ${expected}    ${field} of session ${session_id} is ${value}

Session Traffic
    [Documentation]    A session's whole session-traffic block.
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-info session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
    ${traffic} =    Evaluate    json.loads($out)["session-info"]["session-traffic"]    modules=json
    RETURN    ${traffic}

Every Session Flow Moves
    [Documentation]    Each flow of each session (IPv4, IPv6 and the
    ...    delegated prefix, both ways) received packets within the
    ...    window: forwarding now, which the cumulative verified count
    ...    cannot say after an outage.
    [Arguments]    ${container}    ${sessions}    ${window}=3s
    ${before} =    Create List
    FOR    ${id}    IN RANGE    1    ${sessions} + 1
        ${t} =    Session Traffic    ${container}    ${id}
        Append To List    ${before}    ${t}
    END
    Wait Until Keyword Succeeds    ${window}    200ms
    ...    Session Flows Should Have Moved    ${container}    ${sessions}    ${before}    ${window}

Session Flows Should Have Moved
    [Documentation]    Every flow of every session has received a packet
    ...    since its count in ${before}; asked until it holds (Stream
    ...    Flows Should Have Moved).
    [Arguments]    ${container}    ${sessions}    ${before}    ${window}
    FOR    ${id}    IN RANGE    1    ${sessions} + 1
        ${t} =    Session Traffic    ${container}    ${id}
        ${was} =    Get From List    ${before}    ${id - 1}
        ${still} =    Evaluate    [k for k in $t if k.endswith('-rx-packets') and $t[k] <= $was[k]]
        Should Be Empty    ${still}    session ${id}: no packets on ${still} for ${window}
    END

Session Upstream Sent And Lost
    [Documentation]    What a session's upstream flows sent from the
    ...    access side and what the network side saw missing, every
    ...    family added: what reached the BNG to be counted is at most
    ...    the sent, and at least the sent less the lost.
    [Arguments]    ${container}    ${session_id}
    ${t} =    Session Traffic    ${container}    ${session_id}
    ${sent} =    Evaluate    sum(v for k, v in $t.items() if k.startswith('upstream-') and k.endswith('-tx-packets'))
    ${lost} =    Evaluate    sum(v for k, v in $t.items() if k.startswith('upstream-') and k.endswith('-loss'))
    RETURN    ${sent}    ${lost}

Stream Flow Rate
    [Documentation]    One configured stream flow's receive rate as
    ...    blaster's receive side measures it: rx-pps and rx-bps-l3 (the
    ...    IP packet bits per second, the length a policer meters) from
    ...    stream-info, the flow by its id.
    [Arguments]    ${container}    ${flow_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-info flow-id ${flow_id}
    Should Be Equal As Integers    ${rc}    0    stream-info failed: ${out}
    ${info} =    Evaluate    json.loads($out)["stream-info"]    modules=json
    RETURN    ${info}

Stream Flow Rate Should Be Within
    [Documentation]    The flow's rx-bps-l3 lies between low and high
    ...    bits per second: a policed rate at the receiver (v0 defect 10:
    ...    never the plugin's own counters alone).
    [Arguments]    ${container}    ${flow_id}    ${low}    ${high}
    ${info} =    Stream Flow Rate    ${container}    ${flow_id}
    ${bps} =    Set Variable    ${info}[rx-bps-l3]
    Should Be True    ${low} <= ${bps} <= ${high}    flow ${flow_id} receives ${bps} bit/s, want ${low} to ${high} (${info})

Wait For Stream Flow Rate Within
    [Arguments]    ${container}    ${flow_id}    ${low}    ${high}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    Stream Flow Rate Should Be Within    ${container}    ${flow_id}    ${low}    ${high}

Stream Flow Loss
    [Documentation]    The packets of one configured stream flow that
    ...    blaster's receive side saw missing so far (rx-loss from
    ...    stream-info), the flow by its id.
    [Arguments]    ${container}    ${flow_id}
    ${info} =    Stream Flow Rate    ${container}    ${flow_id}
    RETURN    ${info}[rx-loss]

Stream Flow Should Lose Nothing Over
    [Documentation]    The flow's rx-loss does not move across the
    ...    window: every packet offered arrives, which is what a class
    ...    served ahead of the others shows while they are cut.
    [Arguments]    ${container}    ${flow_id}    ${window}=5s
    ${before} =    Stream Flow Loss    ${container}    ${flow_id}
    Sleep    ${window}    the window the flow is watched over: nothing lost is a count that stays, and only time shows it
    ${after} =    Stream Flow Loss    ${container}    ${flow_id}
    Should Be Equal As Integers    ${after}    ${before}    flow ${flow_id} lost ${${after} - ${before}} packets over ${window}

Session Stream Flow Ids
    [Documentation]    The flow ids of one session's configured streams
    ...    by stream name, from stream-info of the session (blaster
    ...    numbers flows in configuration order per session, so the
    ...    name is the reliable handle).
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-streams session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-streams failed: ${out}
    ${streams} =    Evaluate    json.loads($out)["session-streams"]["streams"]    modules=json
    ${ids} =    Evaluate    {s["name"]: s["flow-id"] for s in $streams}
    RETURN    ${ids}

Stop Session Streams
    [Documentation]    Every configured stream of one session stops
    ...    sending (stream-stop with session-id; the session's own
    ...    session-traffic keeps going), so another session's share of
    ...    a tier can be read without it.
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-stop session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    stream-stop failed: ${out}

Start Session Streams
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-start session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    stream-start failed: ${out}

Session Stream Flows
    [Documentation]    The flow ids of one session's configured streams
    ...    keyed by "<name>/<direction>" (upstream or downstream): a
    ...    bidirectional stream is two flows under one name, which
    ...    Session Stream Flow Ids cannot tell apart.
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-streams session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-streams failed: ${out}
    ${streams} =    Evaluate    json.loads($out)["session-streams"]["streams"]    modules=json
    ${ids} =    Evaluate    {s["name"] + "/" + s["direction"]: s["flow-id"] for s in $streams}
    RETURN    ${ids}

Stream Flow Resolved Source
    [Documentation]    The source address and port blaster's network side
    ...    received the upstream flow of a NAT stream from (stream-info's
    ...    rx-source-ip and rx-source-port, recorded on the flow's first
    ...    packet and after a stream-reset): the translated source a
    ...    NAT gave it, or the subscriber's own address untranslated.
    ...    Fails while the flow has received nothing.
    [Arguments]    ${container}    ${flow_id}
    ${info} =    Stream Flow Rate    ${container}    ${flow_id}
    Dictionary Should Contain Key    ${info}    rx-source-ip    flow ${flow_id} has not been received at the network side yet: ${info}
    RETURN    ${info}[rx-source-ip]    ${info}[rx-source-port]

Reset Streams
    [Documentation]    stream-reset: every configured stream's counters,
    ...    verified state and learned NAT source start over, and the
    ...    verified count with them, so a NAT stream whose translated
    ...    source moved (a pool CoA) learns the new one from its next
    ...    upstream packet and verifies again.
    ...    The upstream flows are stopped across the reset. blaster
    ...    rebuilds a NAT downstream flow's packet only when a transmit
    ...    tick of that flow finds its upstream flow with no learned
    ...    source (bbl_stream.c, bbl_stream_can_send), and a running
    ...    upstream flow learns its source again within one packet of
    ...    the reset: when that beat the downstream flow's tick, the
    ...    flow went on sending to the port it was built with, the one
    ...    of the block a restarted session no longer holds, and
    ...    received nothing (vbng #610, about one run in ten of
    ...    tests/41). With the upstream flows silent every downstream
    ...    flow sees the cleared source, drops its packet and builds
    ...    the next from what the restarted upstream flow learns.
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-stop direction upstream
    Should Be Equal As Integers    ${rc}    0    stream-stop failed: ${out}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-reset
    Should Be Equal As Integers    ${rc}    0    stream-reset failed: ${out}
    Sleep    1s    a transmit tick of every downstream flow with its upstream silent; blaster says nothing when a flow drops its packet
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    stream-start direction upstream
    Should Be Equal As Integers    ${rc}    0    stream-start failed: ${out}

Stream Flows Move
    [Documentation]    Each of the flows named received packets within
    ...    the window: forwarding now (Every Stream Flow Moves for a
    ...    chosen set of flow ids rather than 1 to N).
    [Arguments]    ${container}    ${flows}    ${window}=3s
    ${before} =    Create List
    FOR    ${id}    IN    @{flows}
        ${n} =    Stream Flow RX Packets    ${container}    ${id}
        Append To List    ${before}    ${n}
    END
    Wait Until Keyword Succeeds    ${window}    200ms
    ...    Stream Flows Should Have Moved    ${container}    ${flows}    ${before}    ${window}

Stream Flows Should Have Moved
    [Documentation]    Every flow named has received a packet since its
    ...    count in ${before}, the counts in the flows' order. Asked
    ...    until it holds, so a window is the longest a flow may stay
    ...    still and not a time every caller waits out.
    [Arguments]    ${container}    ${flows}    ${before}    ${window}
    FOR    ${i}    ${id}    IN ENUMERATE    @{flows}
        ${n} =    Stream Flow RX Packets    ${container}    ${id}
        Should Be True    ${n} > ${before}[${i}]    stream flow ${id}: no packets for ${window} (still ${n})
    END

Stream Flows Loss
    [Documentation]    The rx-loss of each flow named so far, in their
    ...    order: the baseline an outage is measured against.
    [Arguments]    ${container}    ${flows}
    ${losses} =    Create List
    FOR    ${id}    IN    @{flows}
        ${n} =    Stream Flow Loss    ${container}    ${id}
        Append To List    ${losses}    ${n}
    END
    RETURN    ${losses}

Stream Flows Loss Since Should Be Within
    [Documentation]    No flow lost more than the bound since its
    ...    baseline: at the flow's rate in packets per second the bound
    ...    is the outage in seconds the move may have cost it.
    [Arguments]    ${container}    ${flows}    ${before}    ${bound}
    FOR    ${i}    ${id}    IN ENUMERATE    @{flows}
        ${n} =    Stream Flow Loss    ${container}    ${id}
        ${delta} =    Evaluate    ${n} - ${before}[${i}]
        Log    stream flow ${id} lost ${delta} packets across the move    console=yes
        Should Be True    ${delta} <= ${bound}    stream flow ${id} lost ${delta} packets across the move, more than ${bound}
    END

Stop Session
    [Documentation]    session-stop: the one session releases (a DHCPv4
    ...    RELEASE for IPoE, a PADT for PPPoE) and stays down; blaster
    ...    counts the ending as a flap, so a suite that stops a session
    ...    on purpose takes its flap count afterwards as the baseline.
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-stop session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-stop failed: ${out}
    Should Contain    ${out}    "status": "ok"    session-stop refused: ${out}

Start Session
    [Documentation]    session-start: the stopped session establishes
    ...    again with the same MAC and circuit. blaster answers "wrong
    ...    session state" (405) while the stop's release retries are
    ...    still going, so a suite waits for the session to be
    ...    Terminated first (Session State Should Be); the docker rc is
    ...    0 either way, the JSON status is the verdict.
    [Arguments]    ${container}    ${session_id}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    session-start session-id ${session_id}
    Should Be Equal As Integers    ${rc}    0    session-start failed: ${out}
    Should Contain    ${out}    "status": "ok"    session-start refused: ${out}

Session State Should Be
    [Documentation]    blaster's session-state of one session
    ...    (Established, Terminating, Terminated, ...).
    [Arguments]    ${container}    ${session_id}    ${state}
    ${got} =    Session Info Field    ${container}    ${session_id}    session-state
    Should Be Equal    ${got}    ${state}    session ${session_id} is ${got}

Sessions Flapped
    [Documentation]    blaster's sessions-flapped counter: sessions that
    ...    ended outside a teardown, deliberate stops included.
    [Arguments]    ${container}
    ${n} =    BNG Blaster Counter    ${container}    sessions-flapped
    RETURN    ${n}

Sessions Flapped Should Be
    [Arguments]    ${container}    ${expected}
    ${n} =    Sessions Flapped    ${container}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} session(s) renegotiated, want ${expected}

L2TP Tunnels On LNS
    [Documentation]    blaster as an LNS (its only L2TP role,
    ...    research/l2tp.md "bngblaster"): every tunnel of every
    ...    l2tp-server as l2tp-tunnels prints it (state, server-name,
    ...    server-address, tunnel-id, peer-tunnel-id, peer-name,
    ...    peer-address, peer-vendor, secret and the control and data
    ...    packet counters, bbl_l2tp.c bbl_l2tp_ctrl_tunnels), lowest
    ...    tunnel id first. A tunnel that ended stays listed for a
    ...    while as Terminated.
    [Arguments]    ${container}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-tunnels
    Should Be Equal As Integers    ${rc}    0    l2tp-tunnels failed: ${out}
    ${tunnels} =    Evaluate    sorted(json.loads($out)["l2tp-tunnels"], key=lambda t: t["tunnel-id"])    modules=json
    RETURN    ${tunnels}

L2TP Tunnel On LNS
    [Documentation]    The one Established tunnel of the l2tp-server at
    ...    the address; fails on none and on a second.
    [Arguments]    ${container}    ${server_address}
    ${tunnels} =    L2TP Tunnels On LNS    ${container}
    ${found} =    Evaluate    [t for t in $tunnels if t["state"] == "Established" and t["server-address"] == "${server_address}"]
    Length Should Be    ${found}    1    established tunnels at ${server_address}: ${tunnels}
    RETURN    ${found}[0]

Wait For L2TP Tunnel On LNS
    [Arguments]    ${container}    ${server_address}    ${timeout}=30s
    ${tunnel} =    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Tunnel On LNS    ${container}    ${server_address}
    RETURN    ${tunnel}

No L2TP Tunnel On LNS
    [Documentation]    The l2tp-server at the address holds no
    ...    Established tunnel.
    [Arguments]    ${container}    ${server_address}
    ${tunnels} =    L2TP Tunnels On LNS    ${container}
    ${found} =    Evaluate    [t for t in $tunnels if t["state"] == "Established" and t["server-address"] == "${server_address}"]
    Length Should Be    ${found}    0    tunnels still established at ${server_address}: ${found}

L2TP Tunnel Counter On LNS
    [Documentation]    One counter of the Established tunnel at the
    ...    address, read now (control-packets-rx-dup,
    ...    control-packets-tx-retry, data-packets-rx, ...).
    [Arguments]    ${container}    ${server_address}    ${field}
    ${tunnel} =    L2TP Tunnel On LNS    ${container}    ${server_address}
    RETURN    ${tunnel}[${field}]

L2TP Tunnel Counter On LNS Should Exceed
    [Arguments]    ${container}    ${server_address}    ${field}    ${before}
    ${now} =    L2TP Tunnel Counter On LNS    ${container}    ${server_address}    ${field}
    Should Be True    ${now} > ${before}    ${field} of the tunnel at ${server_address} stands at ${now} (was ${before})

L2TP Sessions On LNS
    [Documentation]    The Established L2TP sessions as l2tp-sessions
    ...    prints them (bbl_l2tp.c l2tp_session_json: the ids, what the
    ...    LAC's ICRQ and ICCN carried as peer-proxy-auth-type, -name
    ...    and -response, peer-called-number, peer-calling-number,
    ...    peer-sub-address, peer-tx-bps, peer-rx-bps, peer-ari and
    ...    peer-aci, and the data counters), of one tunnel when its id
    ...    is given, ordered by tunnel id and session id.
    [Arguments]    ${container}    ${tunnel_id}=${EMPTY}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-sessions
    Should Be Equal As Integers    ${rc}    0    l2tp-sessions failed: ${out}
    ${sessions} =    Evaluate    sorted((s for s in json.loads($out)["l2tp-sessions"] if s["state"] == "Established" and ("${tunnel_id}" == "" or str(s["tunnel-id"]) == "${tunnel_id}")), key=lambda s: (s["tunnel-id"], s["session-id"]))    modules=json
    RETURN    ${sessions}

L2TP Sessions On LNS Should Be
    [Arguments]    ${container}    ${expected}    ${tunnel_id}=${EMPTY}
    ${sessions} =    L2TP Sessions On LNS    ${container}    ${tunnel_id}
    Length Should Be    ${sessions}    ${expected}    established L2TP sessions on the LNS: ${sessions}

Wait For L2TP Sessions On LNS
    [Arguments]    ${container}    ${expected}    ${timeout}=30s    ${tunnel_id}=${EMPTY}
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Sessions On LNS Should Be    ${container}    ${expected}    ${tunnel_id}

L2TP Session On LNS By Calling Number
    [Documentation]    The Established L2TP session whose ICRQ carried
    ...    the Calling Number, compared without case.
    [Arguments]    ${container}    ${calling}
    ${sessions} =    L2TP Sessions On LNS    ${container}
    ${found} =    Evaluate    [s for s in $sessions if s["peer-calling-number"].lower() == "${calling}".lower()]
    Length Should Be    ${found}    1    L2TP sessions calling from ${calling}: ${sessions}
    RETURN    ${found}[0]

LNS Terminates Tunnel
    [Documentation]    l2tp-tunnel-terminate: the LNS sends a StopCCN
    ...    on its tunnel id with the Result Code (default 1) and the
    ...    error code and message given.
    [Arguments]    ${container}    ${tunnel_id}    ${arguments}=${EMPTY}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-tunnel-terminate tunnel-id ${tunnel_id} ${arguments}
    Should Be Equal As Integers    ${rc}    0    l2tp-tunnel-terminate failed: ${out}
    Should Contain    ${out}    "status": "ok"    l2tp-tunnel-terminate refused: ${out}

LNS Requests Connect Speed Update
    [Documentation]    l2tp-csurq: the LNS sends a CSURQ (rfc5515's
    ...    Connect-Speed-Update-Request) on its tunnel id for its own
    ...    L2TP session ids, a list as the CLI reads it ("[1,2]").
    [Arguments]    ${container}    ${tunnel_id}    ${sessions}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${container}    l2tp-csurq tunnel-id ${tunnel_id} sessions "${sessions}"
    Should Be Equal As Integers    ${rc}    0    l2tp-csurq failed: ${out}
    Should Contain    ${out}    "status": "ok"    l2tp-csurq refused: ${out}
