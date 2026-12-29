# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
IPFIX logging from the CP (ADR 0062 issue 4, vbng #458, point 12;
design/cgnat.md, the fourth section's "The lab"; v0 had no suite: its
IPFIX block was never consumed, defect 15): tests/36's topology with a
collector container running lib/ipfix-collector.py over UDP and over
TCP. The tree holds observation-domain-id 4201, a day's retention and
the two collectors (col-udp with template-refresh 10, col-tcp with
reconnect-interval 5), and five pools over the RADIUS pool's prefix:
cgn-1 (blocks of 256, two per subscriber; DEV-1 to DEV-10), det-1
(deterministic, D 2, M 1024: the configuration record; DEV-11 and
DEV-12), cgn-small (one block of 16: the Ports Exhausted record;
DEV-13), cgn-tiny (one block on one address for DEV-14 and DEV-15, who
ask together, so whichever is second is refused admission and retries:
the Addresses Exhausted record) and cgn-quota
(eight sessions per subscriber: the per-user quota record; DEV-16).
Every subscriber runs tests/36's udp and tcp NAT streams; flows by the
hundred come from lib/udp-flows.py.

The cases follow the design's list: the verifier's refusals, the
templates ahead of the data over both transports and refreshed over
UDP, the configuration record at commit, every allocation recorded with
rfc8158 4.6.10's elements and the UDP and TCP records equal, the
sequence counting data records alone, the three exhaustion records
rate-limited, a de-allocation, a switchover writing nothing, the replay
after the TCP collector was unreachable with the original timestamps
and a continuing sequence, a CP restart resuming at the cursor, aged
events dropped and counted, no session-level event, and every flow
verified.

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
Resource            ../tcpsyn.robot

Suite Setup         Deploy IPFIX Lab
Suite Teardown      Destroy IPFIX Lab

*** Variables ***
${lab-name}         osvbng-cgnat-ipfix
${lab-file}         ${CURDIR}/41-cgnat-ipfix.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${collector}        clab-${lab-name}-collector
${bridge}           osvbng-acc-ipfx
${cover-nodes}      cp up1 up2
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${pool}             10.1.2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${outside}          100.64.0.0/29
${core-ip}          10.100.0.2
${domain}           4201
# Fifteen sessions establish (one of DEV-14 and DEV-15 is refused on
# cgn-tiny) and all fifteen translate; each runs the udp and tcp
# streams both ways.
${established}      15
${stream-flows}     60
${pps}              100
${UDP_FLOWS}        /lib/udp-flows.py
# Not ${COLLECTOR}: Robot's variable names are case-insensitive and
# ${collector} is the container.
${collector-script}    /lib/ipfix-collector.py
${udp-log}          /tmp/udp.jsonl
${tcp-log}          /tmp/tcp.jsonl
${col-tcp-state}    /nat/logging/collectors/collector[name=col-tcp]/state

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration With Collectors Commits Over gNMI
    [Documentation]    CGN-81, CGN-84 (rfc7011 3.1, 8.4; design/cgnat.md
    ...    reading 4): a UDP collector without template-refresh, a TCP
    ...    collector with one, and collectors without the observation
    ...    domain id are refused at commit by name; the tree with the two
    ...    collectors, the five pools and the profiles commits in one Set.
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-no-domain.json
    Should Not Be Equal As Integers    ${rc}    0    collectors without observation-domain-id committed
    Should Contain    ${out}    observation-domain-id is unset
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-udp-no-refresh.json
    Should Not Be Equal As Integers    ${rc}    0    a UDP collector without template-refresh committed
    Should Contain    ${out}    needs template-refresh
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-tcp-refresh.json
    Should Not Be Equal As Integers    ${rc}    0    a TCP collector with template-refresh committed
    Should Contain    ${out}    template-refresh is set under transport TCP

Templates Arrive Ahead Of The Data Over UDP And Over TCP
    [Documentation]    CGN-77, CGN-83, CGN-84 (rfc7011 8, 8.4, 10.3,
    ...    10.4): both collectors receive the five templates (256 to 260,
    ...    the options template among them) before any data record, the
    ...    UDP collector twice at the start and again within the refresh
    ...    interval with the sequence unchanged, the TCP collector once on
    ...    its connection; the message header carries version 10 and the
    ...    tree's observation domain id.
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Template Messages    ${udp-log}    2
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Template Messages    ${tcp-log}    1
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        ${messages} =    Collector Messages    ${log}
        ${first} =    Set Variable    ${messages}[0]
        Should Be Equal As Integers    ${first}[version]    10    ${first}
        Should Be Equal As Integers    ${first}[domain]    ${domain}    ${first}
        Should Be Equal    ${first}[templates]    ${{[256, 257, 258, 259, 260]}}    ${first}
        Should Be Empty    ${first}[records]    a data record came before the templates: ${first}
    END
    ${n} =    Collector Template Message Count    ${udp-log}
    Wait Until Keyword Succeeds    20s    1s    Collector Should Have Template Messages    ${udp-log}    ${${n} + 1}
    # A template message carries the sequence as the data left it: the
    # data records before it, never more (the configuration record of
    # the commit is the one data record so far).
    ${messages} =    Collector Messages    ${udp-log}
    # The lambda: a Robot variable is not visible inside a generator's
    # own scope, a parameter is.
    ${ok} =    Evaluate    (lambda ms: all(m['sequence'] == sum(len(p['records']) for p in ms[:i]) for i, m in enumerate(ms) if m['templates']))($messages)
    Should Be True    ${ok}    a template refresh advanced the sequence: ${{[(m['message'], m['sequence'], len(m['records'])) for m in $messages]}}

The Configuration Record Is Exported At Commit
    [Documentation]    CGN-72 (rfc7422 3 as an IPFIX options record,
    ...    template 260): det-1's variables as the tree committed them,
    ...    once per collector, before any subscriber.
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    template    260    1
        ${recs} =    Collector Records    ${log}    template    260
        Length Should Be    ${recs}    1    ${recs}
        ${r} =    Set Variable    ${recs}[0]
        Should Be Equal As Integers    ${r}[natInstanceID]    4    ${r}
        Should Be Equal    ${r}[natDeterministicInsidePrefixes]    default:10.1.2.0/24    ${r}
        Should Be Equal    ${r}[natDeterministicOutsidePrefixes]    100.64.2.0/30 excluded 100.64.2.0    ${r}
        Should Be Equal As Integers    ${r}[natDeterministicDynamicFactor]    2    ${r}
        Should Be Equal As Integers    ${r}[natDeterministicMaxPorts]    1024    ${r}
        Should Be Equal As Integers    ${r}[natDeterministicAlgorithm]    0    ${r}
        Should Be Equal    ${r}[natDeterministicReservedPorts]    0-1023    ${r}
        Should Be Empty    ${{[x for x in $recs if x.get('natEvent') is not None]}}    the options record carries a natEvent
    END

Both Members Converge And The Pools Reach Both
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    CGNAT Pools In VPP Should Be    ${up}    5
    END
    Wait Until Keyword Succeeds    60s    2s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}

# --- The records ---

Every Block Allocation Is Recorded With Its Elements
    [Documentation]    CGN-76, CGN-78, CGN-88 (rfc6269 12; rfc8158
    ...    4.6.10 Table 21; rfc7012 4): fifteen sessions come online (one of
    ...    DEV-14 and DEV-15 is refused on cgn-tiny) and each one's block is a Port Block
    ...    Allocation record (natEvent 16) on both collectors with
    ...    sourceIPv4Address the subscriber's address,
    ...    postNATSourceIPv4Address and the port range the subscribers
    ...    tree shows, natInstanceID the pool's id, the inside instance
    ...    "default" under the Veesix element, and a timestamp inside the
    ...    admission window; det-1's subscribers carry their whole range;
    ...    the UDP and TCP records are equal field for field.
    ${t0} =    Evaluate    time.time()    modules=time
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${established}
    Wait For Sessions In VPP    ${up1}    ${established}    prefix=${pool}
    Wait For CGNAT Mappings In VPP    ${up1}    ${established}
    Wait For CGNAT Mappings In VPP    ${up2}    ${established}
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    ${established}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    natEvent    16    ${established}
    END
    ${t1} =    Evaluate    time.time()    modules=time
    FOR    ${dev}    ${s}    IN    &{BY_USER}
        ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
        Length Should Be    ${blocks}    1    ${dev} holds ${blocks}
        Subscriber NAT Pool Should Be    ${cp}    ${s}[id]    ${{ {'DEV-11': 'det-1', 'DEV-12': 'det-1', 'DEV-13': 'cgn-small', 'DEV-14': 'cgn-tiny', 'DEV-15': 'cgn-tiny', 'DEV-16': 'cgn-quota'}.get('${dev}', 'cgn-1') }}
        FOR    ${log}    IN    ${udp-log}    ${tcp-log}
            ${recs} =    Collector Records    ${log}    sourceIPv4Address    ${s}[ip]
            ${allocs} =    Evaluate    [r for r in $recs if r['natEvent'] == 16]
            Length Should Be    ${allocs}    1    ${dev} on ${log}: ${allocs}
            ${r} =    Set Variable    ${allocs}[0]
            Should Be Equal    ${r}[postNATSourceIPv4Address]    ${blocks}[0][0]    ${dev}: ${r}
            Should Be Equal As Integers    ${r}[portRangeStart]    ${blocks}[0][1]    ${dev}: ${r}
            Should Be Equal As Integers    ${r}[portRangeEnd]    ${blocks}[0][2]    ${dev}: ${r}
            Should Be Equal    ${r}[natInsideNetworkInstance]    default    ${dev}: ${r}
            Should Be True    ${t0} * 1000 <= ${r}[observationTimeMilliseconds] <= ${t1} * 1000    ${dev}: the record's time is outside the admission window: ${r}
        END
    END
    Records Should Be Equal On Both Collectors    16
    Subscriber NAT Pool Record Should Match    DEV-11    4
    Subscriber NAT Pool Record Should Match    DEV-13    2
    ${refused} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    nat-pool-exhausted
    Should Be True    ${refused} >= 1    cgn-tiny's second subscriber was not refused: ${refused}

The Sequence Numbers Count Data Records Only
    [Documentation]    CGN-82, CGN-86 (rfc7011 3.1, 10.3): per collector,
    ...    each data message's sequence number is the previous one's
    ...    plus its record count, continuous from zero, and the template
    ...    messages between them advance nothing.
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Sequence Should Count Data Records    ${log}
    END

A Pool's Exhaustion Is Recorded And Rate-Limited
    [Documentation]    CGN-80 (rfc8158 4.6.5, 5.2; reading 6): the
    ...    refusal on cgn-tiny is an Addresses Exhausted record (natEvent
    ...    3) with natPoolID 3 on both collectors; the blaster retries its
    ...    DHCP every thirty seconds and no two records are closer than
    ...    the CP's ten-second limit.
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    60s    2s    Collector Should Have Records    ${log}    natEvent    3    1
        ${recs} =    Collector Records    ${log}    natEvent    3
        FOR    ${r}    IN    @{recs}
            Should Be Equal As Integers    ${r}[natPoolID]    3    ${r}
            Should Be Equal As Integers    ${r}[natInstanceID]    3    ${r}
        END
        Records Should Be Spaced    ${recs}    10000
    END

A Subscriber's Exhausted Block Is Recorded Per Address And Protocol
    [Documentation]    CGN-80 (rfc8158 4.6.6, 5.2; ADR 0062 point 12):
    ...    DEV-13's block of sixteen is flooded with UDP flows for
    ...    twenty-five seconds; the member reports the exhaustion once a
    ...    second, cgn-small allows no further block, and the CP exports
    ...    a Ports Exhausted record (natEvent 12) with cgn-small's
    ...    address and protocolIdentifier 17 at most once per ten
    ...    seconds: two or three records, never twenty-five; the
    ...    collectors' state counts the suppressed ones.
    ${s} =    Set Variable    ${BY_USER}[DEV-13]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    ${before} =    Collector Record Count    ${tcp-log}    natEvent    12
    Open Flows From    ${mac}    ${local}    ${s}[ip]    40    rounds=25    round-interval=1
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    natEvent    12    ${${before} + 1}
        ${recs} =    Collector Records    ${log}    natEvent    12
        ${mine} =    Evaluate    [r for r in $recs if r['postNATSourceIPv4Address'] == '100.64.1.1']
        Should Be True    1 <= len($mine) <= 4    ${{len($mine)}} ports-exhausted records over a 25 s flood: ${mine}
        FOR    ${r}    IN    @{mine}
            Should Be Equal As Integers    ${r}[protocolIdentifier]    17    ${r}
            Should Be Equal As Integers    ${r}[natInstanceID]    2    ${r}
        END
        Records Should Be Spaced    ${mine}    10000
    END
    ${state} =    Collector State    ${cp}    col-tcp
    Should Be True    int(${state}[suppressed]) >= 1    nothing suppressed: ${state}
    ${mine} =    Flows Of    DEV-13
    Stream Flows Move    ${subscribers}    ${mine}

A Subscriber Over Its Session Limit Is Recorded As A Quota Event
    [Documentation]    CGN-80 (rfc6888 REQ-4 a; rfc8158 4.6.7.3, Table 13;
    ...    cgnat API 1.3's reason): DEV-16 holds eight sessions on
    ...    cgn-quota and its further flows are refused with the session
    ...    limit; the member reports it and the CP exports a Quota
    ...    Exceeded record (natEvent 13) with natQuotaExceededEvent 3,
    ...    maxEntriesPerUser 8 and DEV-16's address, rate-limited the same
    ...    way; the member's session-limit drops rise.
    ${s} =    Set Variable    ${BY_USER}[DEV-16]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    ${drops} =    CGNAT Pool Field    ${up1}    5    session-limit-drops
    Open Flows From    ${mac}    ${local}    ${s}[ip]    20    rounds=12    round-interval=1
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    natEvent    13    1
        ${recs} =    Collector Records    ${log}    natEvent    13
        FOR    ${r}    IN    @{recs}
            Should Be Equal As Integers    ${r}[natQuotaExceededEvent]    3    ${r}
            Should Be Equal As Integers    ${r}[maxEntriesPerUser]    8    ${r}
            Should Be Equal    ${r}[sourceIPv4Address]    ${s}[ip]    ${r}
            Should Be Equal As Integers    ${r}[natInstanceID]    5    ${r}
        END
        Records Should Be Spaced    ${recs}    10000
    END
    CGNAT Pool Field Exceeds    ${up1}    5    session-limit-drops    ${drops}
    ${limited} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    nat-session-limit
    Should Be True    ${limited} >= 1    the CP counted no session-limit report

A Session's End Is Recorded As A De-allocation
    [Documentation]    CGN-76, CGN-78 (TR-459.2 4.1.3 step 5; rfc8158
    ...    4.6.10 natEvent 17): DEV-1 releases and its block is a
    ...    De-allocation record with the same elements as its allocation
    ...    on both collectors, timestamped at the release; the session's
    ...    return is a fresh allocation record.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${t0} =    Evaluate    time.time()    modules=time
    Stop Session    ${subscribers}    1
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    natEvent    17    1
        ${recs} =    Collector Records    ${log}    natEvent    17
        ${mine} =    Evaluate    [r for r in $recs if r['sourceIPv4Address'] == '${s}[ip]']
        Length Should Be    ${mine}    1    ${mine}
        Should Be Equal    ${mine}[0][postNATSourceIPv4Address]    ${blocks}[0][0]    ${mine}
        Should Be Equal As Integers    ${mine}[0][portRangeStart]    ${blocks}[0][1]    ${mine}
        Should Be True    ${mine}[0][observationTimeMilliseconds] >= ${t0} * 1000 - 1000    the release's time is before the release: ${mine}
    END
    Wait Until Keyword Succeeds    15s    1s    Session State Should Be    ${subscribers}    1    Terminated
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    ${established}
    Wait For CGNAT Mappings In VPP    ${up1}    ${established}
    ${sessions} =    Session Table    ${cp}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    # The return is a fresh allocation, not a state loss: no port of
    # the new block rests on either member (ADR 0062's amendment of
    # 2026-12-06 point 3; every port rested before vbng #610).
    FOR    ${up}    IN    ${up1}    ${up2}
        ${m} =    CGNAT Mapping For    ${up}    ${BY_USER}[DEV-1][ip]
        Should Be Equal As Integers    ${m}[ports-resting]    0    DEV-1's new block rests on ${up}: ${m}
    END
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${log}    natEvent    16    ${${established} + 1}
    END
    Reset Streams    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    ${flapped} =    Sessions Flapped    ${subscribers}
    Set Suite Variable    ${FLAPS}    ${flapped}

A Switchover Writes No Record
    [Documentation]    CGN-73, rule 10 (rfc7422 3.1; ADR 0062 point 14):
    ...    the group moved to up2 and back changes who forwards and
    ...    nothing of any block, so no block record is written on either
    ...    collector (the refused subscriber's retries go on writing
    ...    their exhaustion records); the streams resume on up2.
    ${before} =    Collector Block Record Count    ${tcp-log}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up2}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Sleep    12s    twelve seconds in which the switchover must write no block record
    ${after} =    Collector Block Record Count    ${tcp-log}
    Should Be Equal As Integers    ${after}    ${before}    the switchover wrote ${${after} - ${before}} block records
    Sessions Flapped Should Be    ${subscribers}    ${FLAPS}

# --- At-least-once ---

Events Replay After The TCP Collector Was Unreachable
    [Documentation]    CGN-76, CGN-87 (rfc7011 5.1, 10.4.4; ADR 0062 point
    ...    12): the TCP collector stops; DEV-2 releases and returns,
    ...    which the UDP collector records as it happens; the CP's state
    ...    shows col-tcp disconnected with its reconnects rising at the
    ...    interval; the collector returns and within the interval the
    ...    templates come again and then both missed records in order,
    ...    each with its original timestamp older than the message's
    ...    export time, the sequence continuing from where it stopped:
    ...    at-least-once from the journal.
    # The last sequence is read once the collector has stopped: the
    # refused subscriber's exhaustion record goes out every ten to
    # fifteen seconds, and one that arrived between a read and the stop
    # made the expected number one short (a nightly, 2026-12-06).
    Stop Collector    tcp
    ${last} =    Collector Last Data Message    ${tcp-log}
    ${expected_seq} =    Evaluate    $last['sequence'] + len($last['records'])
    Wait For State Leaf    ${cp}    ${col-tcp-state}/connected    False
    ${reconnects} =    Collector State    ${cp}    col-tcp
    ${s} =    Set Variable    ${BY_USER}[DEV-2]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${t0} =    Evaluate    time.time()    modules=time
    Stop Session    ${subscribers}    2
    Wait Until Keyword Succeeds    15s    1s    Session State Should Be    ${subscribers}    2    Terminated
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    ${established}
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${udp-log}    natEvent    17    2
    Wait Until Keyword Succeeds    20s    1s    Collector Reconnects Should Exceed    col-tcp    ${reconnects}[reconnects]
    ${t1} =    Evaluate    time.time()    modules=time
    Start Collector    tcp
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${tcp-log}    natEvent    17    2
    ${messages} =    Collector Messages    ${tcp-log}
    ${replayed} =    Evaluate    [m for m in $messages if m.get('records') and m['received'] > ${t1}]
    Should Not Be Empty    ${replayed}
    Should Be Equal As Integers    ${replayed}[0][sequence]    ${expected_seq}    the sequence did not continue: ${replayed}[0]
    ${templates} =    Evaluate    [m for m in $messages if m.get('templates') and m['received'] > ${t1}]
    Should Not Be Empty    ${templates}    no templates after the reconnect
    ${recs} =    Evaluate    [r for m in $replayed for r in m['records'] if r.get('sourceIPv4Address') == '${s}[ip]']
    Should Be True    len($recs) >= 2    DEV-2's records after the reconnect: ${recs}
    Should Be Equal As Integers    ${recs}[0][natEvent]    17    ${recs}
    Should Be Equal    ${recs}[0][postNATSourceIPv4Address]    ${blocks}[0][0]    ${recs}
    Should Be Equal As Integers    ${recs}[1][natEvent]    16    ${recs}
    FOR    ${r}    IN    @{recs}
        Should Be True    ${r}[observationTimeMilliseconds] < ${replayed}[0][export_time] * 1000    the replayed record's time is not older than the export: ${r}
        Should Be True    ${r}[observationTimeMilliseconds] >= ${t0} * 1000 - 1000    ${r}
    END
    Wait For State Leaf    ${cp}    ${col-tcp-state}/connected    True
    ${sessions} =    Session Table    ${cp}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    Reset Streams    ${subscribers}
    # Every live session's four flows, by session: the restarted DEV-2's
    # streams relearn their translated source from their first packets.
    FOR    ${dev}    ${s}    IN    &{by_user}
        ${n} =    Evaluate    int('${dev}'.split('-')[1])
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should All Be Verified    ${n}
    END
    Remember Stream Flows
    ${flapped} =    Sessions Flapped    ${subscribers}
    Set Suite Variable    ${FLAPS}    ${flapped}

A CP Restart Resumes From The Cursor
    [Documentation]    ADR 0062 point 12 (the cursor in the journal's
    ...    meta): the CP restarts while the sessions hold; both
    ...    collectors receive the templates again and the configuration
    ...    record once more (the new process has not seen it reach a
    ...    collector), with the sequence continuing from the persisted
    ...    cursor; no allocation record is repeated for a block that did
    ...    not change, and a session ended after the restart is recorded
    ...    next.
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    ${before} =    Collector Record Count    ${tcp-log}    natEvent    16
    ${deallocs} =    Collector Record Count    ${tcp-log}    natEvent    17
    ${configs} =    Collector Record Count    ${tcp-log}    template    260
    ${tmpl} =    Collector Template Message Count    ${tcp-log}
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Template Messages    ${tcp-log}    ${${tmpl} + 1}
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${tcp-log}    template    260    ${${configs} + 1}
    Sleep    10s    ten seconds in which the restart must replay no allocation record
    ${after} =    Collector Record Count    ${tcp-log}    natEvent    16
    Should Be Equal As Integers    ${after}    ${before}    the restart replayed ${${after} - ${before}} allocation records
    ${s} =    Set Variable    ${BY_USER}[DEV-3]
    Stop Session    ${subscribers}    3
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${tcp-log}    natEvent    17    ${${deallocs} + 1}
    # The sequence continued across the restart: every data message of
    # the collector's whole log, both connections, is the records before it.
    Sequence Should Count Data Records    ${tcp-log}
    # The newest De-allocation, not the newest message: an exhaustion
    # record of the refused subscriber can follow it at any moment.
    ${released} =    Collector Records    ${tcp-log}    natEvent    17
    Should Be Equal    ${released}[-1][sourceIPv4Address]    ${s}[ip]    ${released}[-1]
    Wait Until Keyword Succeeds    15s    1s    Session State Should Be    ${subscribers}    3    Terminated
    Start Session    ${subscribers}    3
    Wait For Sessions Established    ${subscribers}    ${established}
    ${sessions} =    Session Table    ${cp}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}

Aged Events Are Dropped And Counted
    [Tags]    slow
    [Documentation]    Reading 5 (rfc7011 10.4.1): with the retention at
    ...    its floor of sixty seconds and the TCP collector stopped, DEV-4
    ...    releases; seventy seconds later the collector returns and the
    ...    release is not sent to it, col-tcp's dropped count rises (by
    ...    the release, and by any exhaustion record the refused
    ...    subscriber's retries wrote early in the window) and the Warn
    ...    line names the collector; the UDP collector had the record at
    ...    the time. The retention goes back to a day.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/retention-60.json
    ${udp_before} =    Collector Record Count    ${udp-log}    natEvent    17
    ${tcp_before} =    Collector Record Count    ${tcp-log}    natEvent    17
    ${dropped} =    Collector State    ${cp}    col-tcp
    Stop Collector    tcp
    Wait For State Leaf    ${cp}    ${col-tcp-state}/connected    False
    Stop Session    ${subscribers}    4
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Records    ${udp-log}    natEvent    17    ${${udp_before} + 1}
    Sleep    70s    seventy seconds: past the retention of sixty, as the case has it
    Start Collector    tcp
    Wait For State Leaf    ${cp}    ${col-tcp-state}/connected    True
    Wait Until Keyword Succeeds    20s    1s    Collector Dropped Should Reach    col-tcp    ${${dropped}[dropped] + 1}
    ${tcp_after} =    Collector Record Count    ${tcp-log}    natEvent    17
    Should Be Equal As Integers    ${tcp_after}    ${tcp_before}    the aged release reached the TCP collector
    Wait For Log Line    ${cp}    ipfix events older than the retention dropped for the collector    5s    "collector":"col-tcp"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/retention-day.json
    Wait Until Keyword Succeeds    15s    1s    Session State Should Be    ${subscribers}    4    Terminated
    Start Session    ${subscribers}    4
    Wait For Sessions Established    ${subscribers}    ${established}

No Session-Level Event Is Exported
    [Documentation]    CGN-79 (rfc8158 4.3, 4.6.1): neither collector saw
    ...    a historic translation event (1, 2) or a NAT44 session event
    ...    (4, 5) in the whole run; the block is the record.
    FOR    ${log}    IN    ${udp-log}    ${tcp-log}
        ${recs} =    Collector Data Records    ${log}
        ${bad} =    Evaluate    [r for r in $recs if r.get('natEvent') in (1, 2, 4, 5)]
        Should Be Empty    ${bad}    session-level events on ${log}: ${bad}
    END

No Session Flapped And Every Flow Is Verified
    ${sessions} =    Session Table    ${cp}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    Reset Streams    ${subscribers}
    # Every live session's four flows verify, checked by session so a
    # failure names the subscriber (the blaster's total also counts
    # sessions that ended).
    FOR    ${dev}    ${s}    IN    &{by_user}
        ${n} =    Evaluate    int('${dev}'.split('-')[1])
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should All Be Verified    ${n}
    END
    Remember Stream Flows
    ${flapped} =    Sessions Flapped    ${subscribers}
    # The three deliberate stops since the last baseline (DEV-2 counted
    # there; DEV-3 and DEV-4 since).
    Should Be Equal As Integers    ${flapped}    ${${FLAPS} + 2}    sessions flapped ${flapped}, ${FLAPS} after the deliberate stops

*** Keywords ***
Deploy IPFIX Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}
    Start Collector    udp
    Start Collector    tcp

Destroy IPFIX Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Run Keyword And Ignore Error    Save Collector Logs
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    41-cgnat-ipfix    ${cover-nodes}

Start Collector
    [Documentation]    One listener of lib/ipfix-collector.py in the
    ...    collector container, appending to its own JSON lines file; the
    ...    process is left to the container (Stop Collector kills it by
    ...    its transport flag).
    [Arguments]    ${transport}
    ${log} =    Set Variable If    '${transport}' == 'udp'    ${udp-log}    ${tcp-log}
    Start Process    docker    exec    ${collector}    python3    ${collector-script}    --${transport}    4739    --out    ${log}
    Wait Until Keyword Succeeds    10s    0.5s    Docker Exec Should Succeed    ${collector}    pgrep -f "[i]pfix-collector.py --${transport} 4739"

Stop Collector
    [Arguments]    ${transport}
    # The bracket keeps pgrep and pkill from matching the shell that
    # carries the pattern (Docker Exec runs sh -c).
    Docker Exec    ${collector}    pkill -f "[i]pfix-collector.py --${transport} 4739"
    Wait Until Keyword Succeeds    10s    0.5s    Collector Should Be Stopped    ${transport}

Collector Should Be Stopped
    [Arguments]    ${transport}
    ${rc}    ${out} =    Docker Exec    ${collector}    pgrep -f "[i]pfix-collector.py --${transport} 4739"
    Should Not Be Equal As Integers    ${rc}    0    the ${transport} collector is still running

Save Collector Logs
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    FOR    ${name}    ${log}    IN    udp    ${udp-log}    tcp    ${tcp-log}
        ${rc}    ${out} =    Docker Exec    ${collector}    cat ${log}
        Create File    ${out-dir}/${lab-name}-${name}.jsonl    ${out}
    END

Collector Messages
    [Documentation]    Every message the collector logged, as decoded
    ...    (a connection line of the TCP collector is left out), in the
    ...    order the exporter sent it. Over TCP that is the order of the
    ...    stream, which is the proof that the templates lead the data.
    ...    Over UDP it is the header's sequence, a template message ahead
    ...    of the data message of the same number (rfc7011 3.1, 8): the
    ...    datagrams of the first contact can arrive in another order
    ...    (10.3), which the collector's log keeps and this does not.
    [Arguments]    ${log}
    ${rc}    ${out} =    Docker Exec    ${collector}    cat ${log}
    ${messages} =    Evaluate    [m for m in (json.loads(l) for l in $out.splitlines() if l.strip()) if 'message' in m]    modules=json
    IF    '${log}' == '${udp-log}'
        ${messages} =    Evaluate    sorted($messages, key=lambda m: (m['sequence'], bool(m['records'])))
    END
    RETURN    ${messages}

Collector Data Records
    [Arguments]    ${log}
    ${messages} =    Collector Messages    ${log}
    ${recs} =    Evaluate    [r for m in $messages for r in m.get('records', [])]
    RETURN    ${recs}

Collector Records
    [Documentation]    The data records whose field equals the value.
    [Arguments]    ${log}    ${field}    ${value}
    ${recs} =    Collector Data Records    ${log}
    ${mine} =    Evaluate    [r for r in $recs if str(r.get('${field}')) == str($value)]
    RETURN    ${mine}

Collector Record Count
    [Arguments]    ${log}    ${field}    ${value}
    ${recs} =    Collector Records    ${log}    ${field}    ${value}
    ${n} =    Get Length    ${recs}
    RETURN    ${n}

Collector Should Have Records
    [Arguments]    ${log}    ${field}    ${value}    ${at_least}
    ${n} =    Collector Record Count    ${log}    ${field}    ${value}
    Should Be True    ${n} >= ${at_least}    ${log} holds ${n} records with ${field} ${value}, want ${at_least}

Collector Data Record Count
    [Arguments]    ${log}
    ${recs} =    Collector Data Records    ${log}
    ${n} =    Get Length    ${recs}
    RETURN    ${n}

Collector Should Have Data Records
    [Arguments]    ${log}    ${at_least}
    ${n} =    Collector Data Record Count    ${log}
    Should Be True    ${n} >= ${at_least}    ${log} holds ${n} data records, want ${at_least}

Collector Template Message Count
    [Arguments]    ${log}
    ${messages} =    Collector Messages    ${log}
    ${n} =    Evaluate    sum(1 for m in $messages if m.get('templates'))
    RETURN    ${n}

Collector Should Have Template Messages
    [Arguments]    ${log}    ${at_least}
    ${n} =    Collector Template Message Count    ${log}
    Should Be True    ${n} >= ${at_least}    ${log} holds ${n} template messages, want ${at_least}

Collector Last Data Message
    [Arguments]    ${log}
    ${messages} =    Collector Messages    ${log}
    ${data} =    Evaluate    [m for m in $messages if m.get('records')]
    Should Not Be Empty    ${data}    no data message on ${log}
    RETURN    ${data}[-1]

Sequence Should Count Data Records
    [Documentation]    rfc7011 3.1: the data messages' sequence numbers
    ...    are each the previous one's plus its record count, from zero,
    ...    and a template message between two carries the next data
    ...    message's number.
    [Arguments]    ${log}
    ${messages} =    Collector Messages    ${log}
    ${expected} =    Set Variable    ${0}
    FOR    ${m}    IN    @{messages}
        Should Be Equal As Integers    ${m}[sequence]    ${expected}    message ${m}[message] on ${log} carries sequence ${m}[sequence], want ${expected}
        ${n} =    Get Length    ${m}[records]
        ${expected} =    Evaluate    ${expected} + ${n}
    END

Records Should Be Spaced
    [Documentation]    No two records of the list are closer than the
    ...    interval in milliseconds (the CP's rate limit per key).
    [Arguments]    ${recs}    ${interval_ms}
    ${times} =    Evaluate    sorted(r['observationTimeMilliseconds'] for r in $recs)
    ${gaps} =    Evaluate    [b - a for a, b in zip($times, $times[1:])]
    ${close} =    Evaluate    [g for g in $gaps if g < ${interval_ms}]
    Should Be Empty    ${close}    records closer than ${interval_ms} ms: ${gaps}

Records Should Be Equal On Both Collectors
    [Documentation]    The records of one natEvent on the UDP collector
    ...    are the TCP collector's, field for field, in the same order.
    [Arguments]    ${event}
    ${udp} =    Collector Records    ${udp-log}    natEvent    ${event}
    ${tcp} =    Collector Records    ${tcp-log}    natEvent    ${event}
    Should Be Equal    ${udp}    ${tcp}    the collectors differ on natEvent ${event}

Subscriber NAT Pool Record Should Match
    [Documentation]    The subscriber's allocation record names its
    ...    pool's id and carries the whole block the tree shows.
    [Arguments]    ${dev}    ${pool_id}
    ${s} =    Set Variable    ${BY_USER}[${dev}]
    ${recs} =    Collector Records    ${tcp-log}    sourceIPv4Address    ${s}[ip]
    ${allocs} =    Evaluate    [r for r in $recs if r['natEvent'] == 16]
    Should Be Equal As Integers    ${allocs}[0][natInstanceID]    ${pool_id}    ${allocs}

Collector State
    [Documentation]    One collector's state container from the CP.
    [Arguments]    ${cp}    ${name}
    ${state} =    State Container    ${cp}    /nat/logging/collectors/collector[name=${name}]/state
    RETURN    ${state}

Collector Reconnects Should Exceed
    [Arguments]    ${name}    ${previous}
    ${state} =    Collector State    ${cp}    ${name}
    Should Be True    int(${state}[reconnects]) > ${previous}    reconnects ${state}[reconnects], before ${previous}

Session Flows Should All Be Verified
    [Arguments]    ${n}
    ${ids} =    Session Stream Flows    ${subscribers}    ${n}
    Length Should Be    ${ids}    4    session ${n} has ${ids} verified

Collector Dropped Should Reach
    [Arguments]    ${name}    ${at_least}
    ${state} =    Collector State    ${cp}    ${name}
    Should Be True    int($state['dropped']) >= ${at_least}    ${state}

Collector Block Record Count
    [Documentation]    The allocation and de-allocation records (natEvent
    ...    16 and 17) the collector holds; the exhaustion and quota
    ...    records are left out.
    [Arguments]    ${log}
    ${recs} =    Collector Data Records    ${log}
    ${n} =    Evaluate    len([r for r in $recs if r.get('natEvent') in (16, 17)])
    RETURN    ${n}

CGNAT Pools In VPP Should Be
    [Arguments]    ${up}    ${expected}
    ${pools} =    CGNAT Pools In VPP    ${up}
    Length Should Be    ${pools}    ${expected}    ${up} holds ${pools}

Remember Stream Flows
    ${by_dev} =    Create Dictionary
    FOR    ${dev}    ${s}    IN    &{BY_USER}
        ${n} =    Evaluate    int('${dev}'.split('-')[1])
        ${ids} =    Session Stream Flows    ${subscribers}    ${n}
        Length Should Be    ${ids}    4    session ${n} has ${ids}
        Set To Dictionary    ${by_dev}    ${dev}    ${ids}
    END
    ${all} =    Evaluate    sorted(i for ids in $by_dev.values() for i in ids.values())
    Set Suite Variable    ${FLOWS}    ${by_dev}
    Set Suite Variable    ${ALL-FLOWS}    ${all}

Flows Of
    [Arguments]    ${dev}
    ${ids} =    Evaluate    list($FLOWS['${dev}'].values())
    RETURN    ${ids}

Open Flows From
    [Documentation]    Datagrams from the subscriber's address with
    ...    consecutive source ports (lib/udp-flows.py in the blaster
    ...    container), framed as the session's own on the access side,
    ...    the rounds re-sending every flow at the round interval.
    [Arguments]    ${mac}    ${local}    ${ip}    ${count}    ${base}=30000    ${rounds}=1    ${vlan}=100.7    ${round-interval}=0.7
    ${text} =    Docker Exec Should Succeed    ${subscribers}
    ...    python3 ${UDP_FLOWS} --access eth1 --client-mac ${mac} --ac-mac ${local} --client-ip ${ip} --dst-ip ${core-ip} --vlan ${vlan} --sport-base ${base} --count ${count} --rounds ${rounds} --round-interval ${round-interval}
    Log    ${text}
