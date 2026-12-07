# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Deterministic CGNAT (ADR 0062 issue 3, vbng #457; design/cgnat.md, the
third section; rfc7422 sections 2 and 3; v0 suites 09 and 11's intent,
which never ran there): suite 36's topology with one IPoE and one PPPoE
N:1 circuit behind the bridge that reaches both members of one
resilience group, FreeRADIUS authenticating both and naming the nat
service profile, the FRR core learning the pool's outside prefix from
the group. The tree holds the pool det-1 in mode DETERMINISTIC over the
IPoE pool's prefix 10.1.2.0/24 and the PPPoE pool's 10.1.3.0/24 (512
inside addresses) with seven usable outside addresses of 100.64.0.0/29,
blocks of 64, dynamic-factor 2 and max-ports 1024: the CP derives a
compression ratio of 74, a range of 832 ports per subscriber (floor
of 64512 over 76, rounded down to whole blocks), the dynamic range of
every address from 62592, and three overflow blocks per subscriber.

Every subscriber runs two NAT streams of bngblaster's, UDP and raw TCP,
bidirectional at 100 packets a second, so a stream verified both ways
is the translation proven end to end. The cases follow design/cgnat.md:
the verifier's three refusals, the pool on both members, the record
line at commit, every subscriber's block equal to the one the suite
computes from the pool's variables (rfc7422 2 step 2) with the streams
inside it, the reverse action over gNMI and the CLI naming the
subscriber from an outside address and port (step 2's function 2), an
overflow block from the dynamic range logged DYNAMIC (step 4), a
switchover each way with the translated source kept (rfc7422 3.1), the
record again when D changes, and no session flapping.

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

Suite Setup         Deploy Det Lab
Suite Teardown      Destroy Det Lab

*** Variables ***
${lab-name}         osvbng-cgnat-det
${lab-file}         ${CURDIR}/38-cgnat-deterministic.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-det
${cover-nodes}      cp up1 up2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The pool as the tree commits it (config/cp/config.json) and what the
# CP must derive from it (rfc7422 2 step 2).
${outside}          100.64.0.0/29
@{addresses}        100.64.0.1    100.64.0.2    100.64.0.3    100.64.0.4    100.64.0.5    100.64.0.6    100.64.0.7
@{inside-prefixes}  10.1.2.0/24    10.1.3.0/24
${block}            64
${port-start}       1024
${ratio}            74
${range}            832
${dynamic-start}    62592
${overflow}         3
${capacity}         100000
${core-ip}          10.100.0.2
${sessions}         12
${stream-flows}     48
${pps}              100
${UDP_FLOWS}        /lib/udp-flows.py

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration With A Deterministic Pool Commits Over gNMI
    [Documentation]    CGN-70, CGN-37, v0 defect 14 (rfc7422 2 steps 1
    ...    and 2; ADR 0062 point 2): the deterministic pool commits with
    ...    the rest of the tree; a block size the ratio leaves no whole
    ...    block of, a dynamic factor with no max-ports to draw from the
    ...    range, and a no-translate destination inside an outside
    ...    prefix are refused at commit by name (the verifier); the
    ...    pool's deterministic state shows what the CP derived.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-ratio.json
    Should Not Be Equal As Integers    ${rc}    0    a ratio that leaves no whole block committed
    Should Contain    ${out}    fewer than one block
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-dynamic-factor.json
    Should Not Be Equal As Integers    ${rc}    0    a dynamic factor with no max-ports committed
    Should Contain    ${out}    max-ports is unset
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-destination.json
    Should Not Be Equal As Integers    ${rc}    0    a destination inside the outside prefixes committed
    Should Contain    ${out}    overlaps outside prefix
    ${det} =    State Container    ${cp}    /nat/pools/pool[name=det-1]/deterministic/state
    Should Be Equal As Integers    ${det}[compression-ratio]    ${ratio}    ${det}
    Should Be Equal As Integers    ${det}[ports-per-subscriber]    ${range}    ${det}
    Should Be Equal As Integers    ${det}[dynamic-range-start]    ${dynamic-start}    ${det}
    Should Be Equal As Integers    ${det}[inside-addresses]    512    ${det}

The Configuration Record Was Logged At Commit
    [Documentation]    CGN-72 (rfc7422 3): the commit that brought the
    ...    deterministic pool logged its record once, with I per
    ...    instance, O, D, M, A, R and the derived C and S, so the
    ...    operator reading the log at a disclosure request finds the
    ...    configuration that applied.
    ${lines} =    Count Log Lines    ${cp}    "msg":"nat deterministic configuration"
    Should Be Equal As Integers    ${lines}    1    the record was logged ${lines} times
    ${line} =    Last Log Line    ${cp}    "msg":"nat deterministic configuration"
    FOR    ${part}    IN    pool=det-1 mode=DETERMINISTIC    inside=default:10.1.2.0/24,default:10.1.3.0/24    outside=100.64.0.0/29 excluded=100.64.0.0
    ...    D=2 M=1024 A=SEQUENTIAL R=0-1023 C=74 S=832 inside-addresses=512 outside-addresses=7 dynamic-range=62592-65535 block-size=64    "reason":"changed"
        Should Contain    ${line}    ${part}    the record lacks ${part}: ${line}
    END

Both Members Converge And The Pool Reaches Both
    [Documentation]    CGN-1 to CGN-3, CGN-16 to CGN-18 (ADR 0062 points 2,
    ...    9 and 14): the pool reaches both members as the same entity a
    ...    PBA pool is (the user plane knows no mode), the active member
    ...    advertises the outside prefix to the core, the pool state has
    ...    its key and nothing allocated.
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Pool Should Be In VPP    ${up}    1    ${outside}    ${block}    ${capacity}
    END
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}
    ${state} =    NAT Pool State    ${cp}    det-1
    Should Be Equal    ${state}[port-key-set]    ${True}    ${state}
    Should Be Equal As Integers    ${state}[blocks-allocated]    0    ${state}
    Should Be Equal As Integers    ${state}[subscribers]    0    ${state}

# --- The deterministic block ---

The Subscribers Come Online With Their Computed Blocks
    [Documentation]    CGN-70 step 2, CGN-74 (rfc7422 2, A = SEQUENTIAL;
    ...    ADR 0062 point 2): eight IPoE and four PPPoE sessions come
    ...    online on both members with a mapping each; every mapping's
    ...    one block is the range the suite computes from the pool's
    ...    variables for the inside address (address n div C, slot n
    ...    mod C, 832 ports), the same on both members and in the
    ...    subscribers tree; no two subscribers share a range; the
    ...    streams verify both ways with the resolved source inside the
    ...    subscriber's range.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For CGNAT Mappings In VPP    ${up1}    ${sessions}
    Wait For CGNAT Mappings In VPP    ${up2}    ${sessions}
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    ${sessions}
    # IPoE sessions are DEV-n (the remote-id), PPPoE sessions pppn (the
    # CHAP user): both carry bngblaster's session number.
    ${by_user} =    Evaluate    {s['user']: s for s in $table}
    Set Suite Variable    ${BY_USER}    ${by_user}
    ${seen} =    Create List
    FOR    ${user}    IN    @{by_user}
        ${s} =    Set Variable    ${by_user}[${user}]
        ${expected} =    Computed Block    ${s}[ip]
        ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
        Should Be Equal    ${blocks}    ${{ [$expected] }}    ${user} at ${s}[ip] holds ${blocks}, rfc7422 says ${expected}
        ${vpp1} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
        ${vpp2} =    CGNAT Mapping Blocks    ${up2}    ${s}[ip]
        Should Be Equal    ${vpp1}    ${blocks}    up1 holds ${vpp1} for ${user}
        Should Be Equal    ${vpp2}    ${blocks}    up2 holds ${vpp2} for ${user}
        Append To List    ${seen}    ${expected}
    END
    ${distinct} =    Evaluate    len(set($seen))
    Should Be Equal As Integers    ${distinct}    ${sessions}    two subscribers share a range: ${seen}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    FOR    ${user}    IN    @{by_user}
        Translated Source Should Lie In The Block    ${user}
    END
    ${state} =    NAT Pool State    ${cp}    det-1
    Should Be Equal As Integers    ${state}[subscribers]    ${sessions}    ${state}
    Should Be Equal As Integers    ${state}[blocks-allocated]    0    the ranges are configuration, not allocation: ${state}
    Should Be Equal As Integers    ${state}[blocks-total]    ${7 * 46}    the dynamic range's blocks: ${state}

The Reverse Action Names The Subscriber From An Outside Address And Port
    [Documentation]    CGN-69 (rfc7422 2's function 2; ADR 0062 point 2):
    ...    nat/reverse over gNMI and `osvbng nat reverse` on the CLI answer
    ...    an outside address and port inside a subscriber's range with
    ...    DETERMINISTIC, the instance, the inside address and the live
    ...    session, for an IPoE and a PPPoE subscriber alike; a port of
    ...    the dynamic range nobody holds answers NONE with the log as
    ...    the record; a reserved port and an address in no pool answer
    ...    NONE with the reason.
    ${ipoe} =    First User Matching    DEV-
    ${ppp} =    First User Matching    ppp
    FOR    ${user}    IN    ${ipoe}    ${ppp}
        ${s} =    Set Variable    ${BY_USER}[${user}]
        ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
        ${addr} =    Set Variable    ${blocks}[0][0]
        ${port} =    Evaluate    ${blocks}[0][1] + 7
        ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "${addr}", "port": ${port}}
        Should Be Equal    ${ans}[allocation]    DETERMINISTIC    ${ans}
        Should Be Equal    ${ans}[pool]    det-1    ${ans}
        Should Be Equal    ${ans}[network-instance]    default    ${ans}
        Should Be Equal    ${ans}[inside-address]    ${s}[ip]    ${ans}
        Should Be Equal    ${ans}[session-id]    ${s}[id]    ${ans}
        ${cli} =    Run CLI    ${cp}    nat    reverse    ${addr}    ${port}
        Should Contain    ${cli}    allocation: DETERMINISTIC    ${cli}
        Should Contain    ${cli}    inside-address: ${s}[ip]    ${cli}
        Should Contain    ${cli}    session-id: ${s}[id]    ${cli}
    END
    ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "100.64.0.1", "port": ${dynamic-start}}
    Should Be Equal    ${ans}[allocation]    NONE    ${ans}
    Should Contain    ${ans}[reason]    no live mapping holds    ${ans}
    ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "100.64.0.1", "port": 80}
    Should Be Equal    ${ans}[allocation]    NONE    ${ans}
    Should Contain    ${ans}[reason]    reserved port    ${ans}
    ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "100.64.0.0", "port": 2000}
    Should Be Equal    ${ans}[allocation]    NONE    ${ans}
    Should Contain    ${ans}[reason]    excluded    ${ans}
    ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "192.0.2.1", "port": 2000}
    Should Be Equal    ${ans}[allocation]    NONE    ${ans}
    Should Contain    ${ans}[reason]    in no pool    ${ans}
    Invoke Action Should Fail    ${cp}    /nat/reverse    InvalidArgument    {"outside-address": "100.64.0.1", "port": 70000}

An Overflow Block Comes From The Dynamic Range And Is Logged
    [Documentation]    CGN-70 step 4, CGN-73 (rfc7422 2 step 4: a block
    ...    from the dynamic range MUST be logged): 880 flows from one
    ...    IPoE subscriber overrun its range of 832 by less than one
    ...    block beside its two streams, the user
    ...    plane reports the exhaustion and the CP allocates a block of
    ...    the dynamic range of the subscriber's own outside address,
    ...    re-asserting the one mapping to both members; the log line
    ...    says DYNAMIC, the pool state counts the block, a further wave
    ...    of flows lands in it, the reverse action on one of its ports
    ...    answers DYNAMIC with the session, and the streams never stop.
    ${user} =    First User Matching    DEV-
    ${s} =    Set Variable    ${BY_USER}[${user}]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${address} =    Set Variable    ${blocks}[0][0]
    ${allocated} =    Count Log Lines    ${cp}    "msg":"nat block allocated"
    Open Flows From    ${mac}    ${local}    ${s}[ip]    880    rounds=2
    Wait Until Keyword Succeeds    30s    1s    Subscriber NAT Blocks Should Be At Least    ${s}[id]    2
    # The user plane reports the exhaustion once a second while it
    # holds, so a flood that outruns the first overflow block's install
    # may draw a second (TR-459.2 3.3.3); every overflow block is in the
    # dynamic range of the subscriber's own address, one block long.
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${overflow} =    Evaluate    $blocks[1:]
    FOR    ${b}    IN    @{overflow}
        Should Be Equal    ${b}[0]    ${address}    an overflow block is on another address: ${blocks}
        Should Be True    ${b}[1] >= ${dynamic-start}    an overflow block is not in the dynamic range: ${blocks}
        Should Be Equal As Integers    ${${b}[2] - ${b}[1] + 1}    ${block}    ${blocks}
    END
    ${n} =    Get Length    ${blocks}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    CGNAT Mapping Should Hold    ${up}    ${s}[ip]    1    ${n}    ${address}
        ${vpp} =    CGNAT Mapping Blocks    ${up}    ${s}[ip]
        Should Be Equal    ${vpp}    ${blocks}    ${up} holds ${vpp}, the tree says ${blocks}
    END
    ${line} =    Last Log Line    ${cp}    "msg":"nat block allocated"
    Should Contain    ${line}    "allocation":"DYNAMIC"    the overflow block was not logged as a dynamic one: ${line}
    # The last line is the newest block's, whichever of the overflow
    # blocks that is.
    ${starts} =    Evaluate    ['"port-start":%d' % b[1] for b in $overflow]
    Should Contain Any    ${line}    @{starts}    msg=the last allocation line names no overflow block: ${line}
    ${lines} =    Count Log Lines    ${cp}    "msg":"nat block allocated"
    Should Be Equal As Integers    ${lines}    ${${allocated} + ${n} - 1}    ${lines} allocation lines, ${allocated} before
    Open Flows From    ${mac}    ${local}    ${s}[ip]    10    base=31000    rounds=2
    Wait Until Keyword Succeeds    10s    1s    A Session Should Use The Block    ${up1}    ${s}[ip]    ${blocks}[1]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${state} =    NAT Pool State    ${cp}    det-1
    Should Be Equal As Integers    ${state}[blocks-allocated]    ${{ len($blocks) - 1 }}    ${state}
    ${ans} =    Invoke Action    ${cp}    /nat/reverse    {"outside-address": "${address}", "port": ${blocks}[1][1]}
    Should Be Equal    ${ans}[allocation]    DYNAMIC    ${ans}
    Should Be Equal    ${ans}[inside-address]    ${s}[ip]    ${ans}
    Should Be Equal    ${ans}[session-id]    ${s}[id]    ${ans}
    ${mine} =    Flows Of    ${user}
    Stream Flows Move    ${subscribers}    ${mine}

# --- Resilience ---

A Switchover To up2 Keeps The Deterministic Source With Bounded Loss
    [Documentation]    CGN-73, CGN-101, rule 10 (rfc7422 3.1: no record
    ...    is written on a failover, the block is the configuration's;
    ...    ADR 0062 points 7 and 14): with the group active on up2 the
    ...    core's best path for the outside prefix moves to it, every
    ...    stream flow forwards again with no flow losing more than a
    ...    second of packets, up2 creates the sessions on the same
    ...    outside ports up1 held (the keyed choice over the same range
    ...    and key), the blocks are unchanged on both members and no
    ...    record line was written.
    ${records} =    Count Log Lines    ${cp}    "msg":"nat deterministic configuration"
    ${allocations} =    Count Log Lines    ${cp}    "msg":"nat block allocated"
    ${user} =    First User Matching    ppp
    ${s} =    Set Variable    ${BY_USER}[${user}]
    ${before} =    Stream Session Ports    ${up1}    ${s}[ip]
    ${loss} =    Stream Flows Loss    ${subscribers}    ${ALL-FLOWS}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up2}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Stream Flows Loss Since Should Be Within    ${subscribers}    ${ALL-FLOWS}    ${loss}    ${pps}
    Wait Until Keyword Succeeds    10s    1s    Stream Session Ports Should Be    ${up2}    ${s}[ip]    ${before}
    ${a} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
    ${b} =    CGNAT Mapping Blocks    ${up2}    ${s}[ip]
    Should Be Equal    ${a}    ${b}    the switchover changed a block: ${a} ${b}
    ${after} =    Count Log Lines    ${cp}    "msg":"nat deterministic configuration"
    Should Be Equal As Integers    ${after}    ${records}    the switchover wrote a record
    ${after} =    Count Log Lines    ${cp}    "msg":"nat block allocated"
    Should Be Equal As Integers    ${after}    ${allocations}    the switchover allocated a block
    Verify No Session Flaps    ${subscribers}

A Switchover Back To up1 Keeps It
    ${user} =    First User Matching    DEV-
    ${s} =    Set Variable    ${BY_USER}[${user}]
    ${before} =    Stream Session Ports    ${up2}    ${s}[ip]
    ${loss} =    Stream Flows Loss    ${subscribers}    ${ALL-FLOWS}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Stream Flows Loss Since Should Be Within    ${subscribers}    ${ALL-FLOWS}    ${loss}    ${pps}
    Wait Until Keyword Succeeds    10s    1s    Stream Session Ports Should Be    ${up1}    ${s}[ip]    ${before}
    Verify No Session Flaps    ${subscribers}

# --- The record again ---

A Changed Dynamic Factor Is Acknowledged And Logs The Record Again
    [Documentation]    CGN-72 (rfc7422 3: a record whenever D changes),
    ...    the impact class: dynamic-factor 10 is entity-disruptive for
    ...    the pool (every range moves) and commits with the
    ...    acknowledgement; the record is logged once more with D=10 and
    ...    the new range (S 768, floor of 64512 over 84 to whole blocks;
    ...    the dynamic range from 57856); the live sessions keep the
    ...    blocks the journal holds until they re-admit, and their
    ...    streams never stop.
    ${records} =    Count Log Lines    ${cp}    "msg":"nat deterministic configuration"
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/dynamic-factor-10.json
    Should Not Be Equal As Integers    ${rc}    0    D changed without acknowledgement
    Should Contain    ${out}    entity-disruptive
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/dynamic-factor-10.json    entity-disruptive
    Wait For New Log Line    ${cp}    "msg":"nat deterministic configuration"    ${records}    30s
    ${line} =    Last Log Line    ${cp}    "msg":"nat deterministic configuration"
    Should Contain    ${line}    D=10 M=1024    ${line}
    Should Contain    ${line}    S=768    ${line}
    Should Contain    ${line}    dynamic-range=57856-65535    ${line}
    ${det} =    State Container    ${cp}    /nat/pools/pool[name=det-1]/deterministic/state
    Should Be Equal As Integers    ${det}[ports-per-subscriber]    768    ${det}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Stop BNG Blaster    ${subscribers}

*** Keywords ***
Deploy Det Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Det Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    38-cgnat-deterministic    ${cover-nodes}

Pool Should Be In VPP
    [Arguments]    ${up}    ${pool_id}    ${prefix}    ${block_size}    ${max_sessions}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[block-size]    ${block_size}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[capacity]    ${max_sessions}    pool ${pool_id} on ${up}: ${p}

Computed Block
    [Documentation]    rfc7422 2 step 2 for A = SEQUENTIAL by hand: the
    ...    inside address's index in the enumeration (the inside prefixes
    ...    in (instance, prefix) order, every address of each), the
    ...    outside address n div C of the usable addresses, the slot n
    ...    mod C, the range of S ports from port-range-start; what the
    ...    CP's allocator must have given the subscriber.
    [Arguments]    ${inside}
    # The enumeration: 10.1.2.0/24 at offset 0, 10.1.3.0/24 at 256 (the
    # instances by name, the prefixes by address). The scalars are
    # spliced in: a generator's scope sees no Robot variable.
    ${host} =    Evaluate    int(ipaddress.ip_address('${inside}')) & 0xff    modules=ipaddress
    ${second} =    Evaluate    ipaddress.ip_address('${inside}') in ipaddress.ip_network('${inside-prefixes}[1]')    modules=ipaddress
    ${n} =    Evaluate    ${host} + (256 if ${second} else 0)
    ${k} =    Evaluate    ${n} // ${ratio}
    ${j} =    Evaluate    ${n} % ${ratio}
    ${start} =    Evaluate    ${port-start} + ${j} * ${range}
    ${end} =    Evaluate    ${start} + ${range} - 1
    ${block} =    Evaluate    ('${addresses}[${k}]', ${start}, ${end})
    RETURN    ${block}

First User Matching
    [Documentation]    The lowest-numbered session whose username starts
    ...    with the prefix (DEV- for IPoE, ppp for PPPoE).
    [Arguments]    ${prefix}
    ${user} =    Evaluate    sorted((u for u in $BY_USER if u.startswith('${prefix}')), key=lambda u: int(''.join(c for c in u if c.isdigit())))[0]
    RETURN    ${user}

Session Number Of
    [Documentation]    bngblaster's session number from the username
    ...    (DEV-n or pppn).
    [Arguments]    ${user}
    ${n} =    Evaluate    int(''.join(c for c in '${user}' if c.isdigit()))
    RETURN    ${n}

Remember Stream Flows
    [Documentation]    Every session's flow ids by stream and direction
    ...    under its username (the suite variables FLOWS and ALL-FLOWS).
    # Not ${by_user}: Robot's variable names ignore case, so a local of
    # that name would shadow the suite's ${BY_USER} being iterated.
    ${flows} =    Create Dictionary
    FOR    ${user}    IN    @{BY_USER}
        ${n} =    Session Number Of    ${user}
        ${ids} =    Session Stream Flows    ${subscribers}    ${n}
        Length Should Be    ${ids}    4    session ${n} has ${ids}
        Set To Dictionary    ${flows}    ${user}    ${ids}
    END
    ${all} =    Evaluate    sorted(i for ids in $flows.values() for i in ids.values())
    Set Suite Variable    ${FLOWS}    ${flows}
    Set Suite Variable    ${ALL-FLOWS}    ${all}

Flows Of
    [Arguments]    ${user}
    ${ids} =    Evaluate    list($FLOWS['${user}'].values())
    RETURN    ${ids}

Translated Source Should Lie In The Block
    [Arguments]    ${user}
    ${s} =    Set Variable    ${BY_USER}[${user}]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Should Not Be Empty    ${blocks}    ${user} holds no block
    FOR    ${name}    IN    udp    tcp
        ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[${user}][${name}/upstream]
        Should Not Be Equal    ${ip}    ${s}[ip]    ${user}'s ${name} flow arrived untranslated
        Port Should Be In A Block    ${blocks}    ${ip}    ${port}
    END

Open Flows From
    [Documentation]    Datagrams from the IPoE subscriber's address with
    ...    consecutive source ports, framed as the session's own on the
    ...    access side (lib/udp-flows.py in the blaster container): one
    ...    new translation session per port.
    [Arguments]    ${mac}    ${local}    ${ip}    ${count}    ${base}=30000    ${rounds}=1    ${vlan}=100.7
    ${text} =    Docker Exec Should Succeed    ${subscribers}
    ...    python3 ${UDP_FLOWS} --access eth1 --client-mac ${mac} --ac-mac ${local} --client-ip ${ip} --dst-ip ${core-ip} --vlan ${vlan} --sport-base ${base} --count ${count} --rounds ${rounds}
    Log    ${text}

Subscriber NAT Blocks Should Be At Least
    [Arguments]    ${id}    ${n}
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${id}
    Should Be True    len($blocks) >= ${n}    ${id} holds ${blocks}

A Session Should Use The Block
    [Arguments]    ${up}    ${inside}    ${range}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    ${in} =    Evaluate    [s for s in $sessions if s['outside'] == $range[0] and $range[1] <= s['outside-port'] <= $range[2]]
    Should Not Be Empty    ${in}    no session of ${inside} on ${up} uses ${range}

Stream Session Ports
    [Arguments]    ${up}    ${inside}
    ${ports} =    CGNAT Session Ports For    ${up}    ${inside}
    ${mine} =    Evaluate    {k: v for k, v in $ports.items() if k in (('udp', 20001), ('tcp', 20002))}
    Length Should Be    ${mine}    2    ${inside} on ${up} holds ${ports}
    RETURN    ${mine}

Stream Session Ports Should Be
    [Arguments]    ${up}    ${inside}    ${expected}
    ${ports} =    Stream Session Ports    ${up}    ${inside}
    Should Be Equal    ${ports}    ${expected}    ${inside} on ${up} translates to ${ports}, before ${expected}
