# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
CGNAT for IPoE with port block allocation (ADR 0062 issue 1, osvbng
#455; design/cgnat.md "The lab"; v0 suites 08, 12 and 34's intent,
never their text): suite 32's topology, sixteen IPoE subscribers
authenticated by RADIUS on three N:1 circuits behind a bridge that
reaches both members of one resilience group, the FRR core learning
the pools' outside prefixes from the group's advertisement. The tree
holds the pool cgn-1 (seven usable addresses of 100.64.0.0/29, one
excluded, blocks of 256 ports, up to four blocks per subscriber,
2000 sessions per subscriber, 100000 sessions, ports 1024 to 65535,
endpoint-independent filtering, the timeouts' defaults, the group's
policies) and cgn-small (one address, blocks of 16, one block: the
exhaustion case), and the profiles nat (cgn-1) and nat-small. The
Accept gives DEV-1 to DEV-12 nat, DEV-13 nat-small, DEV-14 the open
profile with Veesix-Nat-Pool naming cgn-1 over it, DEV-15 and DEV-16
open, so two subscribers forward untranslated beside fourteen that
do not.

Every subscriber runs two NAT streams of bngblaster's, UDP and raw
TCP, bidirectional at 100 packets a second: the downstream flow
learns its destination from the translated source of the first
upstream packet, so a stream verified both ways is the translation
proven end to end, and stream-info's resolved source is compared
with the block the CP's subscribers tree says the subscriber holds.
There is no session-traffic: it would reach the inside addresses
untranslated. Flows by the hundred from one subscriber, which a
stream cannot open, come from lib/udp-flows.py framed as the
subscriber's own. The cases follow design/cgnat.md's list: the
verifier's three refusals, the pool on both members, sixteen online
translated, the same mapping on both members with each one's own
owner, the mapping and counters in the subscriber state, DEV-13's 16
ports exhausted with the ICMP code 1 reply captured at the subscriber
and nothing evicted, DEV-1's second block from the same address, a
pool CoA moving DEV-14's block and back, a switchover each way with
the translated source kept and the loss bounded, a flap under
traffic leaving exactly one mapping, no barrier taken for any of
that, a max-sessions shrink below live refused by the user plane and
a raise acknowledged with every flow resuming on its port, and a CP
restart and a dataplane restart each leaving one mapping per
subscriber, the dataplane's with the block's ports resting except for
the flows that held them.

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

Suite Setup         Deploy NAT Lab
Suite Teardown      Destroy NAT Lab

*** Variables ***
${lab-name}         osvbng-cgnat-ipoe
${lab-file}         ${CURDIR}/36-cgnat-ipoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-nat
${cover-nodes}      cp up1 up2
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${pool}             10.1.2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
# The pools as the tree commits them (config/cp/config.json).
${outside}          100.64.0.0/29
${outside-small}    100.64.1.1/32
${small-address}    100.64.1.1
${block}            256
${small-block}      16
${capacity}         100000
# bngblaster's network side: where the streams and the opened flows go.
${core-ip}          10.100.0.2
# Fourteen subscribers translate (DEV-1 to DEV-14); each of the
# sixteen runs the udp and tcp streams both ways at ${pps}.
${translated}       14
${stream-flows}     64
${pps}              100
${UDP_FLOWS}        /lib/udp-flows.py

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration With A Nat Pool Commits Over gNMI
    [Documentation]    CGN-11, CGN-14, CGN-37 (ADR 0062 points 2 and 3;
    ...    TR-459.2 Appendix I): the nat root, the profiles' nat
    ...    containers and the rest of the tree commit in one Set; a block
    ...    size that does not divide the port range, a DETERMINISTIC pool
    ...    whose ratio leaves no whole block (rfc7422 2 step 2, v0 defect
    ...    14) and an outside prefix already held by another pool are
    ...    refused at commit by name (the verifier). The group clears
    ...    promote-on-isolation (ADR 0067's amendment, point 3), as
    ...    tests/12 and tests/20 do: the dataplane restart case proves
    ...    the member's restore in the role it held, and after a VPP kill
    ...    the lab core's nine second BGP hold expires from the outage, a
    ...    real loss of the returned member's BGP that the trigger moves
    ...    the group on when a read lands in the gap (the nightly of
    ...    2026-12-01: the new flows were opened on up2). tests/43 proves
    ...    the trigger.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-divide.json
    Should Not Be Equal As Integers    ${rc}    0    a block size that does not divide the range committed
    Should Contain    ${out}    does not divide
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-deterministic.json
    Should Not Be Equal As Integers    ${rc}    0    a DETERMINISTIC pool whose ratio leaves no whole block committed
    Should Contain    ${out}    fewer than one block
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/refused-outside-prefix.json
    Should Not Be Equal As Integers    ${rc}    0    an outside prefix in two pools committed
    Should Contain    ${out}    outside prefix

Both Members Converge And The Pool Reaches Both
    [Documentation]    CGN-1 to CGN-3, CGN-16 to CGN-18 (ADR 0062 points 9
    ...    and 14): the two pools are programmed on both members with
    ...    their ids, outside prefixes, block sizes and capacities, the
    ...    group's active member advertises both outside prefixes to the
    ...    core as the best path with the backup behind it, and the pool
    ...    state reads the allocator's shape with its key set and nothing
    ...    allocated.
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Pool Should Be In VPP    ${up}    1    ${outside}    ${block}    ${capacity}
        # No max-sessions: a session a port of its one address (ADR 0139).
        Pool Should Be In VPP    ${up}    2    ${outside-small}    ${small-block}    ${64512}
        CGNAT Pool Field Should Be    ${up}    2    max-sessions-per-subscriber    2000
    END
    FOR    ${prefix}    IN    ${outside}    ${outside-small}
        Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${prefix}    2
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up1}    200
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up2}    50
    END
    ${state} =    NAT Pool State    ${cp}    cgn-1
    Should Be Equal As Integers    ${state}[addresses]    7    ${state}
    Should Be Equal As Integers    ${state}[blocks-total]    ${7 * 252}    ${state}
    Should Be Equal As Integers    ${state}[blocks-allocated]    0    ${state}
    Should Be True    ${state}[port-key-set]    the pool has no port key: ${state}
    ${state} =    NAT Pool State    ${cp}    cgn-small
    Should Be Equal As Integers    ${state}[addresses]    1    ${state}
    Should Be Equal As Integers    ${state}[blocks-total]    ${64512 // 16}    ${state}

Sixteen Subscribers Come Online Translated
    [Documentation]    CGN-8, CGN-9, CGN-19, CGN-25, CGN-28, CGN-41
    ...    (TR-459.2 4.1.1; rfc4787 REQ-1, rfc6888 REQ-7): every session
    ...    is on both members, fourteen with a mapping; the udp and tcp
    ...    streams of all sixteen verify both ways, the translated
    ...    subscribers' resolved source at the core side is an outside
    ...    address and a port inside the block the subscribers tree says
    ...    they hold (the udp and tcp flows each one port, the EIM table
    ...    per protocol), and DEV-15 and DEV-16 arrive with their own
    ...    address, no block and no mapping. The barrier count is taken
    ...    here for the churn cases to compare against.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    16
    Wait For Sessions In VPP    ${up1}    16    prefix=${pool}
    Wait For Sessions In VPP    ${up2}    16    prefix=${pool}
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    16
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    Wait For CGNAT Mappings In VPP    ${up1}    ${translated}
    Wait For CGNAT Mappings In VPP    ${up2}    ${translated}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    FOR    ${n}    IN RANGE    1    ${translated} + 1
        Translated Source Should Lie In The Block    DEV-${n}
    END
    FOR    ${dev}    IN    DEV-15    DEV-16
        Source Should Be Untranslated    ${dev}
    END
    ${b1} =    CGNAT Barriers    ${up1}
    ${b2} =    CGNAT Barriers    ${up2}
    Set Suite Variable    ${BARRIERS_UP1}    ${b1}
    Set Suite Variable    ${BARRIERS_UP2}    ${b2}

Both Members Hold The Same Mapping
    [Documentation]    CGN-24, CGN-101, rule 10 (TR-459 4.4.1; ADR 0062
    ...    point 8): DEV-1's mapping is on the active and the backup with
    ...    the same pool and the same one block, each member's owner
    ...    thread its own choice that never crosses the SCi (rule 5); the
    ...    backup holds the mapping and no translation session while the
    ...    active holds the udp and tcp flows' two; DEV-13 is in
    ...    cgn-small on both and DEV-14, whose Accept named the pool over
    ...    the open profile, in cgn-1 on both.
    ${ip} =    Set Variable    ${BY_USER}[DEV-1][ip]
    ${a} =    CGNAT Mapping For    ${up1}    ${ip}
    ${b} =    CGNAT Mapping For    ${up2}    ${ip}
    Should Be Equal    ${a}[blocks]    ${b}[blocks]    the members hold different blocks for ${ip}: ${a} ${b}
    Should Be Equal As Integers    ${a}[pool]    1    ${a}
    Should Be Equal As Integers    ${b}[pool]    1    ${b}
    Length Should Be    ${a}[blocks]    1    ${a}
    Log    owner thread on up1 ${a}[owner], on up2 ${b}[owner]    console=yes
    CGNAT Session Count For Should Be    ${up1}    ${ip}    2
    CGNAT Session Count For Should Be    ${up2}    ${ip}    0
    FOR    ${up}    IN    ${up1}    ${up2}
        CGNAT Mapping Should Hold    ${up}    ${BY_USER}[DEV-13][ip]    2    1    ${small-address}
        CGNAT Mapping Should Hold    ${up}    ${BY_USER}[DEV-14][ip]    1    1
    END

The Mapping And Its Counters Are In The Subscriber State
    [Documentation]    CGN-7, CGN-89 to CGN-91 (TR-459 4.2.2, 4.5.46;
    ...    TR-459.2 5.3.3; rfc7659 3.3): the session's counters over gNMI
    ...    carry the pool, the block as the dataplane holds it and the
    ...    forwarding member's sessions and translations by session id,
    ...    never a handle; DEV-13's block is 16 ports on cgn-small's one
    ...    address; an untranslated session carries no nat block; the
    ...    pools' state counts the blocks and subscribers allocated and
    ...    each member's report, and the core's refusal counters stand at
    ...    zero.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    Wait Until Keyword Succeeds    90s    5s    NAT Block Should Count    ${s}[id]    cgn-1
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    ${vpp} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
    Should Be Equal    ${blocks}    ${vpp}    the tree says ${blocks}, the dataplane holds ${vpp}
    ${small} =    Subscriber NAT Blocks    ${cp}    ${BY_USER}[DEV-13][id]
    Length Should Be    ${small}    1    ${small}
    Should Be Equal    ${small}[0][0]    ${small-address}    ${small}
    Should Be Equal As Integers    ${${small}[0][2] - ${small}[0][1] + 1}    ${small-block}    ${small}
    Subscriber NAT Pool Should Be    ${cp}    ${BY_USER}[DEV-13][id]    cgn-small
    Subscriber NAT Pool Should Be    ${cp}    ${BY_USER}[DEV-14][id]    cgn-1
    Subscriber Should Have No NAT Block    ${cp}    ${BY_USER}[DEV-15][id]
    ${state} =    NAT Pool State    ${cp}    cgn-1
    Should Be Equal As Integers    ${state}[blocks-allocated]    13    ${state}
    Should Be Equal As Integers    ${state}[subscribers]    13    ${state}
    ${state} =    NAT Pool State    ${cp}    cgn-small
    Should Be Equal As Integers    ${state}[blocks-allocated]    1    ${state}
    Wait Until Keyword Succeeds    90s    5s    NAT Pool Member Should Translate    ${cp}    cgn-1    up-lab-1
    ${refused} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    nat-pool-refused
    ${exhausted} =    Counter Of    ${cp}    /subscriber-management/statistics/state/counters    nat-pool-exhausted
    Should Be Equal As Integers    ${refused}    0
    Should Be Equal As Integers    ${exhausted}    0

# --- The block's limits ---

An Exhausted Block Drops, Answers ICMP Code 1 And Evicts Nothing
    [Documentation]    CGN-31, CGN-38, CGN-42, CGN-50 (rfc6888 REQ-11,
    ...    ADR 0062 point 1): twenty udp flows from DEV-13 on top of its udp
    ...    stream fill the 16 udp ports of cgn-small's block and the
    ...    rest are dropped,
    ...    counted on the pool and in the subscriber's state, answered
    ...    with ICMP Destination Unreachable code 1 seen at the
    ...    subscriber side, and nothing is evicted: the block holds
    ...    exactly 16 udp sessions, every one on its own port, the streams
    ...    keep forwarding, and the mapping gains no second block (the
    ...    pool allows one).
    ${s} =    Set Variable    ${BY_USER}[DEV-13]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    ${blocks} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
    ${drops} =    CGNAT Pool Field    ${up1}    2    port-exhaustion-drops
    ${icmp} =    CGNAT Pool Field    ${up1}    2    icmp-errors
    ${capture}    ${file} =    Start Subscriber Capture    ${s}[ip]    exhausted
    Open Flows From    ${mac}    ${local}    ${s}[ip]    20    rounds=3
    ${frames} =    Stop Subscriber Capture    ${capture}    ${s}[ip]    ${file}
    ${n} =    Get Line Count    ${frames}
    Should Be True    ${n} >= 1    no ICMP code 1 reached DEV-13: ${frames}
    Should Contain    ${frames}    unreachable    ${frames}
    CGNAT Pool Field Exceeds    ${up1}    2    port-exhaustion-drops    ${drops}
    CGNAT Pool Field Exceeds    ${up1}    2    icmp-errors    ${icmp}
    ${sessions} =    CGNAT Sessions For    ${up1}    ${s}[ip]
    FOR    ${se}    IN    @{sessions}
        Port Should Be In A Block    ${blocks}    ${se}[outside]    ${se}[outside-port]
    END
    # The block's sixteen ports are held once per protocol (ADR 0062's
    # amendment of 2026-12-06): the flood is udp, so the udp stream and
    # fifteen of its flows hold all sixteen udp ports, each its own,
    # and the tcp stream holds one tcp port beside them.
    ${udp} =    Evaluate    [s for s in $sessions if s['proto'] == 'udp']
    Length Should Be    ${udp}    ${small-block}    the block holds ${sessions}
    ${ports} =    Evaluate    len({s['outside-port'] for s in $udp})
    Should Be Equal As Integers    ${ports}    ${small-block}    two udp sessions share an outside port: ${sessions}
    Length Should Be    ${sessions}    ${${small-block} + 1}    the block holds ${sessions}
    CGNAT Mapping Should Hold    ${up1}    ${s}[ip]    2    1    ${small-address}
    CGNAT Mapping Should Hold    ${up2}    ${s}[ip]    2    1    ${small-address}
    ${mine} =    Flows Of    DEV-13
    Stream Flows Move    ${subscribers}    ${mine}
    Wait Until Keyword Succeeds    90s    5s    NAT Block Should Count Exhaustion    ${s}[id]

A Second Block Comes From The Same Address When The Pool Allows
    [Documentation]    CGN-10, CGN-15, CGN-21, CGN-29 (TR-459.2 3.3.3;
    ...    rfc7857 section 4 paired pooling; ADR 0062 point 8): three
    ...    hundred flows from DEV-1 overrun its block of 256, the user
    ...    plane reports the exhaustion once and the CP allocates the
    ...    next block of the same outside address, re-asserting the one
    ...    mapping to both members; the subscribers tree and the pool
    ...    state follow, a further wave of flows lands in the second
    ...    block, and the streams never stop.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Length Should Be    ${blocks}    1    ${blocks}
    ${address} =    Set Variable    ${blocks}[0][0]
    ${state} =    NAT Pool State    ${cp}    cgn-1
    ${allocated} =    Set Variable    ${state}[blocks-allocated]
    Open Flows From    ${mac}    ${local}    ${s}[ip]    300    rounds=2
    Wait Until Keyword Succeeds    30s    1s    Subscriber NAT Blocks Should Be    ${cp}    ${s}[id]    2
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Should Be Equal    ${blocks}[1][0]    ${address}    the second block is on another address: ${blocks}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    CGNAT Mapping Should Hold    ${up}    ${s}[ip]    1    2    ${address}
        ${vpp} =    CGNAT Mapping Blocks    ${up}    ${s}[ip]
        Should Be Equal    ${vpp}    ${blocks}    ${up} holds ${vpp}, the tree says ${blocks}
    END
    Open Flows From    ${mac}    ${local}    ${s}[ip]    40    base=31000    rounds=2
    Wait Until Keyword Succeeds    10s    1s    A Session Should Use The Block    ${up1}    ${s}[ip]    ${blocks}[1]
    ${state} =    NAT Pool State    ${cp}    cgn-1
    Should Be Equal As Integers    ${state}[blocks-allocated]    ${${allocated} + 1}    ${state}
    Should Be Equal As Integers    ${state}[subscribers]    13    ${state}
    ${mine} =    Flows Of    DEV-1
    Stream Flows Move    ${subscribers}    ${mine}

# --- The CoA ---

A Pool CoA Moves A Session's Block
    [Documentation]    CGN-99, the AAA layer (ADR 0062 point 10, ADR
    ...    0045 point 8 amended; rfc5176 2.3; rule 12): a CoA naming
    ...    cgn-small on DEV-14 releases its cgn-1 block and allocates one
    ...    of cgn-small's, the one mapping rewritten in place on both
    ...    members; the streams, reset so their downstream flows learn
    ...    the new translated source, verify again through the new
    ...    block, whose address the resolved source now carries; a CoA
    ...    naming cgn-1 moves it back the same way; no session flaps.
    ${s} =    Set Variable    ${BY_USER}[DEV-14]
    CGNAT Mapping Should Hold    ${up1}    ${s}[ip]    1    1
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Nat-Pool = "cgn-small"
    Should Contain    ${out}    Received CoA-ACK
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    20s    1s    CGNAT Mapping Should Hold    ${up}    ${s}[ip]    2    1    ${small-address}
    END
    Wait Until Keyword Succeeds    30s    2s    Subscriber NAT Pool Should Be    ${cp}    ${s}[id]    cgn-small
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Reset Streams    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[DEV-14][udp/upstream]
    Should Be Equal    ${ip}    ${small-address}    DEV-14's udp flow is translated to ${ip}
    Port Should Be In A Block    ${blocks}    ${ip}    ${port}
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Nat-Pool = "cgn-1"
    Should Contain    ${out}    Received CoA-ACK
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    20s    1s    CGNAT Mapping Should Hold    ${up}    ${s}[ip]    1    1
    END
    Wait Until Keyword Succeeds    30s    2s    Subscriber NAT Pool Should Be    ${cp}    ${s}[id]    cgn-1
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Should Match Regexp    ${blocks}[0][0]    ^100\\.64\\.0\\.    DEV-14's block is off cgn-1's prefix: ${blocks}
    Reset Streams    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[DEV-14][tcp/upstream]
    Port Should Be In A Block    ${blocks}    ${ip}    ${port}
    Verify No Session Flaps    ${subscribers}

# --- Rule 10: the group active on the other member, both directions ---

A Switchover To up2 Keeps The Translated Source With Bounded Loss
    [Documentation]    CGN-16 to CGN-18, CGN-24, CGN-40, CGN-54, CGN-101,
    ...    rule 10 (TR-459 4.4.1, 4.4.10, 4.4.11; ADR 0062 points 7 and
    ...    14): with the group active on up2 the core's best path for
    ...    both outside prefixes moves to it, every stream flow forwards
    ...    again with no flow losing more than a second of packets, and
    ...    up2 creates DEV-1's udp and tcp sessions on the same outside
    ...    ports up1 held (the keyed choice over the same block and key,
    ...    which is what the downstream flows, learned on up1, still
    ...    reach), the raw TCP flow picked up mid-stream.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${before} =    Stream Session Ports    ${up1}    ${s}[ip]
    ${loss} =    Stream Flows Loss    ${subscribers}    ${ALL-FLOWS}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    FOR    ${prefix}    IN    ${outside}    ${outside-small}
        Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up2}
    END
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Stream Flows Loss Since Should Be Within    ${subscribers}    ${ALL-FLOWS}    ${loss}    ${pps}
    Wait Until Keyword Succeeds    10s    1s    Stream Session Ports Should Be    ${up2}    ${s}[ip]    ${before}
    ${a} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
    ${b} =    CGNAT Mapping Blocks    ${up2}    ${s}[ip]
    Should Be Equal    ${a}    ${b}    the switchover changed a block: ${a} ${b}
    Verify No Session Flaps    ${subscribers}

A Switchover Back To up1 Keeps It
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${before} =    Stream Session Ports    ${up2}    ${s}[ip]
    ${loss} =    Stream Flows Loss    ${subscribers}    ${ALL-FLOWS}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    FOR    ${prefix}    IN    ${outside}    ${outside-small}
        Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
    END
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Stream Flows Loss Since Should Be Within    ${subscribers}    ${ALL-FLOWS}    ${loss}    ${pps}
    Wait Until Keyword Succeeds    10s    1s    Stream Session Ports Should Be    ${up1}    ${s}[ip]    ${before}
    Verify No Session Flaps    ${subscribers}

Flows Of One Protocol That Share A First Slot May Exchange Ports On The New Member And No Other Flow Moves
    [Documentation]    ADR 0062 point 7 as amended 2026-12-06, the bound
    ...    stated (vbng #610): a flow's outside port is its keyed slot
    ...    in the block, or the next free one when another flow of the
    ...    same protocol holds it, so two such flows take their ports in
    ...    arrival order. Forty UDP flows of DEV-4 open on up1 in
    ...    ascending order and on up2, after the group moved, in
    ...    descending order: the flows whose first slot coincided may
    ...    hold each other's port on up2 (a downstream packet aimed at
    ...    the old one reaches the other flow's endpoint until the flow
    ...    is made again), and nothing else changes: the ports held are
    ...    the same set on both members, so every flow with a first
    ...    slot of its own kept its port. The udp and tcp streams never
    ...    contend: the bitmap is per protocol, which is why every
    ...    switchover case asserts every stream flow.
    ${s} =    Set Variable    ${BY_USER}[DEV-4]
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${s}[ip]
    Open Flows From    ${mac}    ${local}    ${s}[ip]    40    base=42000
    ${first} =    Wait Until Keyword Succeeds    10s    1s    UDP Flow Ports    ${up1}    ${s}[ip]    42000    40
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    FOR    ${prefix}    IN    ${outside}    ${outside-small}
        Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up2}
    END
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    FOR    ${port}    IN RANGE    42039    41999    -1
        Open Flows From    ${mac}    ${local}    ${s}[ip]    1    base=${port}
    END
    ${second} =    Wait Until Keyword Succeeds    10s    1s    UDP Flow Ports    ${up2}    ${s}[ip]    42000    40
    ${moved} =    Evaluate    (lambda a, b: sorted(p for p in a if a[p] != b[p]))($first, $second)
    Log    flows of DEV-4 holding another port on up2: ${moved}    console=yes
    ${held-first} =    Evaluate    sorted($first.values())
    ${held-second} =    Evaluate    sorted($second.values())
    Should Be Equal    ${held-first}    ${held-second}    a flow holds a port on up2 that no flow held on up1: ${first} against ${second}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    FOR    ${prefix}    IN    ${outside}    ${outside-small}
        Wait Until Keyword Succeeds    30s    1s    Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
    END
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Verify No Session Flaps    ${subscribers}

# --- Churn ---

A Flap Under Traffic Leaves Exactly One Mapping
    [Documentation]    CGN-8, CGN-19, CGN-99 (TR-459.2 4.1.1 and 4.1.3
    ...    step 5; rule 12): DEV-2 releases under traffic, its mapping
    ...    leaves both members with the session and its block returns to
    ...    the pool; it comes back and is allocated again, and both
    ...    members hold exactly one mapping for it and the same number
    ...    as before, none orphaned at its old address, the pool's
    ...    allocation count where it was; its streams forward again.
    ...    The deliberate release is the one flap blaster counts from
    ...    here on. The release is a DHCP packet to the gateway, this
    ...    node's own address: it reaches the CP untranslated, as the
    ...    renewals before it did, so no translation session of DEV-2
    ...    names the DHCP server port (the first build translated them
    ...    and the release never arrived).
    ${s} =    Set Variable    ${BY_USER}[DEV-2]
    ${state} =    NAT Pool State    ${cp}    cgn-1
    ${allocated} =    Set Variable    ${state}[blocks-allocated]
    ${flows} =    CGNAT Sessions For    ${up1}    ${s}[ip]
    ${dhcp} =    Evaluate    [f for f in $flows if f['remote-port'] == 67]
    Should Be Empty    ${dhcp}    DEV-2's DHCP packets to the gateway were translated: ${dhcp}
    Stop Session    ${subscribers}    2
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    No CGNAT Mapping For    ${up}    ${s}[ip]
        CGNAT Mappings In VPP Should Be    ${up}    ${${translated} - 1}
    END
    Wait Until Keyword Succeeds    30s    1s    NAT Pool Should Have Allocated    cgn-1    ${${allocated} - 1}
    # blaster retries the release for a few seconds and refuses a start
    # until the session is Terminated.
    Wait Until Keyword Succeeds    15s    1s    Session State Should Be    ${subscribers}    2    Terminated
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    16
    Wait For Sessions In VPP    ${up1}    16    prefix=${pool}
    Wait For Sessions In VPP    ${up2}    16    prefix=${pool}
    Wait For CGNAT Mappings In VPP    ${up1}    ${translated}
    Wait For CGNAT Mappings In VPP    ${up2}    ${translated}
    ${sessions} =    Session Table    ${cp}
    ${by_user} =    Evaluate    {s['user']: s for s in $sessions}
    Set Suite Variable    ${BY_USER}    ${by_user}
    ${new} =    Set Variable    ${BY_USER}[DEV-2]
    FOR    ${up}    IN    ${up1}    ${up2}
        CGNAT Mapping Should Hold    ${up}    ${new}[ip]    1    1
        IF    '${new}[ip]' != '${s}[ip]'    No CGNAT Mapping For    ${up}    ${s}[ip]
    END
    NAT Pool Should Have Allocated    cgn-1    ${allocated}
    # DEV-2's new block means a new translated source: its downstream
    # flows learn it from the next upstream packet after a reset, as
    # the CoA case's do.
    Reset Streams    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    ${mine} =    Flows Of    DEV-2
    Wait Until Keyword Succeeds    30s    2s    Stream Flows Move    ${subscribers}    ${mine}
    ${flapped} =    Sessions Flapped    ${subscribers}
    Set Suite Variable    ${FLAPS}    ${flapped}

No Barrier Was Taken For A Mapping
    [Documentation]    CGN-93 (ADR 0062 point 5; v0 defect 2): the
    ...    mapping adds, rewrites and deletes of the exhaustion, second
    ...    block, CoA, switchover and flap cases above went to their
    ...    owner threads by interrupt; cgnat's barrier count on each
    ...    member is what it was when the subscribers came online.
    ${b1} =    CGNAT Barriers    ${up1}
    ${b2} =    CGNAT Barriers    ${up2}
    Should Be Equal As Integers    ${b1}    ${BARRIERS_UP1}    up1 took ${b1} barriers, had ${BARRIERS_UP1} before the churn
    Should Be Equal As Integers    ${b2}    ${BARRIERS_UP2}    up2 took ${b2} barriers, had ${BARRIERS_UP2} before the churn

An Outside Prefix That Joins A Pool Ends No Session
    [Documentation]    ADR 0139: the commit is hitless, so it is taken with
    ...    nothing acknowledged, and it is: both members have the prefix,
    ...    the pool's sessions are the ones there were and no new one was
    ...    made in place of any, and every flow moves on.
    ${created} =    CGNAT Pool Field    ${up1}    1    created
    ${live} =    CGNAT Pool Field    ${up1}    1    sessions
    Should Be True    ${live} > 0    the pool has no session to keep
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/prefix-joins.json
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    Pool Should Have Prefix    ${up}    1    100.64.2.0/29
    END
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    ${now} =    CGNAT Pool Field    ${up1}    1    created
    Should Be Equal As Integers    ${now}    ${created}    ${${now} - ${created}} sessions were made again of ${live}
    CGNAT Mappings In VPP Should Be    ${up1}    ${translated}

A Max-Sessions Shrink Below Live Is Refused And A Raise Is Acknowledged With The Flows Resuming
    [Documentation]    ADR 0062 point 11, CFG-45 (ADR 0022): max-sessions
    ...    is entity-disruptive, so the Set carries the acknowledgement;
    ...    a value below what a worker holds is refused by the user plane
    ...    naming the capacity, the pool and every flow standing as they
    ...    were; a raise is applied on both members, the per-worker
    ...    session pools re-made and every flow resuming on its next
    ...    packet with the same outside port (the keyed choice), the
    ...    mappings untouched.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${before} =    Stream Session Ports    ${up1}    ${s}[ip]
    ${statuses} =    Count Log Lines    ${cp}    "msg":"entity status"
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/max-sessions-shrink.json    entity-disruptive
    Wait Until Keyword Succeeds    30s    1s    Pool Refusal Should Name The Capacity    ${statuses}
    CGNAT Pool Field Should Be    ${up1}    1    capacity    ${capacity}
    CGNAT Mappings In VPP Should Be    ${up1}    ${translated}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/max-sessions-raise.json    entity-disruptive
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s    CGNAT Pool Field Should Be    ${up}    1    capacity    200000
        CGNAT Mappings In VPP Should Be    ${up}    ${translated}
    END
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    up-lab-1
    Wait Until Keyword Succeeds    60s    2s    UP Should Be Converged    ${cp}    up-lab-2
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Wait Until Keyword Succeeds    10s    1s    Stream Session Ports Should Be    ${up1}    ${s}[ip]    ${before}
    Sessions Flapped Should Be    ${subscribers}    ${FLAPS}

# --- Restarts (ADR 0022, ADR 0062 point 15) ---

A CP Restart Leaves One Mapping Per Subscriber And No Orphan
    [Documentation]    CGN-102 (ADR 0022, ADR 0062 point 15): the CP
    ...    replays its journal's mapping records into the allocator and
    ...    re-asserts what it restores; the members, whose mappings were
    ...    equal to it, are not touched: every mapping is where it was
    ...    with the same blocks, none added, none left behind, the
    ...    subscribers tree carries every block again, the pool's
    ...    allocation count is unchanged and every flow keeps forwarding.
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    ${before} =    Reduced Mappings    ${up1}
    ${state} =    NAT Pool State    ${cp}    cgn-1
    ${allocated} =    Set Variable    ${state}[blocks-allocated]
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    # One clean audit per member.
    Wait For New Audit Clean    ${cp}    ${${audits} + 1}    120s
    ${after} =    Reduced Mappings    ${up1}
    Should Be Equal    ${after}    ${before}    the CP restart changed up1's mappings: ${after}
    ${after} =    Reduced Mappings    ${up2}
    Should Be Equal    ${after}    ${before}    the CP restart changed up2's mappings: ${after}
    Wait For Subscribers Over gNMI    ${cp}    16
    FOR    ${n}    IN RANGE    1    ${translated} + 1
        ${s} =    Set Variable    ${BY_USER}[DEV-${n}]
        ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
        ${vpp} =    CGNAT Mapping Blocks    ${up1}    ${s}[ip]
        Should Be Equal    ${blocks}    ${vpp}    DEV-${n}: the tree says ${blocks}, the dataplane holds ${vpp}
    END
    NAT Pool Should Have Allocated    cgn-1    ${allocated}
    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    Sessions Flapped Should Be    ${subscribers}    ${FLAPS}

A Dataplane Restart Leaves One Mapping Per Subscriber, The Ports Resting Except For Their Own Flows
    [Documentation]    CGN-35, CGN-102 (rfc6888 REQ-8 and its exception
    ...    b; ADR 0022 point 2; ADR 0062 points 14 and 15): VPP killed
    ...    on the active member comes back reprogrammed from the agent's
    ...    mirror with every session and every mapping as it was, the
    ...    blocks' ports resting from the restore (counted in use), the
    ...    flows that held a port resuming on it at once (their keyed
    ...    first choice), and a new flow on a fresh inside port admitted
    ...    on its own first choice while the rest runs; the CP audits
    ...    clean and nothing renegotiated.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${probe} =    Set Variable    ${BY_USER}[DEV-4]
    ${ports} =    Stream Session Ports    ${up1}    ${s}[ip]
    ${before} =    Reduced Mappings    ${up1}
    ${held} =    Evaluate    sum(b[2] - b[1] + 1 for m in $before for b in m[2] if m[0] == '${s}[ip]')
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For Log Line    ${up1}    dataplane epoch started, reprogrammed from mirror    10s
    Wait For Sessions In VPP    ${up1}    16    prefix=${pool}
    Wait For CGNAT Mappings In VPP    ${up1}    ${translated}
    ${after} =    Reduced Mappings    ${up1}
    Should Be Equal    ${after}    ${before}    the restore changed the mappings: ${after}
    ${m} =    CGNAT Mapping For    ${up1}    ${s}[ip]
    # A block's range is held once per protocol (udp, tcp, icmp).
    Should Be Equal As Integers    ${${m}[ports-in-use] + ${m}[ports-resting]}    ${${held} * 3}    the blocks' ports are not resting after the restore: ${m}
    Wait Until Keyword Succeeds    20s    1s    Stream Session Ports Should Be    ${up1}    ${s}[ip]    ${ports}
    # Every flow, DEV-13's in its block of sixteen included: a
    # subscriber's udp and tcp stream are each the only flow of their
    # protocol, so each holds its keyed first choice and resumes on it
    # at once (rfc6888 REQ-8 b). The routing around the restarted
    # dataplane settles within seconds.
    Wait Until Keyword Succeeds    45s    3s    Stream Flows Move    ${subscribers}    ${ALL-FLOWS}
    ${mac}    ${local} =    IPoE Session Wire Identity    ${up1}    ${probe}[ip]
    ${n} =    CGNAT Sessions For    ${up1}    ${probe}[ip]
    ${n} =    Get Length    ${n}
    Open Flows From    ${mac}    ${local}    ${probe}[ip]    3    base=40000    rounds=2
    Wait Until Keyword Succeeds    10s    1s    CGNAT Session Count For Should Exceed    ${up1}    ${probe}[ip]    ${n}
    Wait For New Audit Clean    ${cp}    ${audits}
    Sessions Flapped Should Be    ${subscribers}    ${FLAPS}

*** Keywords ***
Deploy NAT Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy NAT Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    36-cgnat-ipoe    ${cover-nodes}

Pool Should Have Prefix
    [Arguments]    ${up}    ${pool_id}    ${prefix}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}

Pool Should Be In VPP
    [Documentation]    The member's pool by its id carries the outside
    ...    prefix, the block size and the capacity the tree committed.
    [Arguments]    ${up}    ${pool_id}    ${prefix}    ${block_size}    ${max_sessions}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[block-size]    ${block_size}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[capacity]    ${max_sessions}    pool ${pool_id} on ${up}: ${p}

Remember Stream Flows
    [Documentation]    Every session's flow ids by stream and direction
    ...    under its name (the suite variables FLOWS and ALL-FLOWS);
    ...    re-read after a flap, which may renumber a session's flows.
    ${by_dev} =    Create Dictionary
    FOR    ${n}    IN RANGE    1    17
        ${ids} =    Session Stream Flows    ${subscribers}    ${n}
        Length Should Be    ${ids}    4    session ${n} has ${ids}
        Set To Dictionary    ${by_dev}    DEV-${n}    ${ids}
    END
    ${all} =    Evaluate    sorted(i for ids in $by_dev.values() for i in ids.values())
    Set Suite Variable    ${FLOWS}    ${by_dev}
    Set Suite Variable    ${ALL-FLOWS}    ${all}

Flows Of
    [Documentation]    One session's four flow ids as a list, for the
    ...    keywords that take one.
    [Arguments]    ${dev}
    ${ids} =    Evaluate    list($FLOWS['${dev}'].values())
    RETURN    ${ids}

Translated Source Should Lie In The Block
    [Documentation]    The subscriber's udp and tcp upstream flows arrive
    ...    at the core side from an address that is not the subscriber's
    ...    and a port inside one of the blocks its state lists.
    [Arguments]    ${dev}
    ${s} =    Set Variable    ${BY_USER}[${dev}]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Should Not Be Empty    ${blocks}    ${dev} holds no block
    FOR    ${name}    IN    udp    tcp
        ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[${dev}][${name}/upstream]
        Should Not Be Equal    ${ip}    ${s}[ip]    ${dev}'s ${name} flow arrived untranslated
        Port Should Be In A Block    ${blocks}    ${ip}    ${port}
    END

Source Should Be Untranslated
    [Documentation]    The subscriber's flows arrive from its own
    ...    address, its state has no nat block and no member holds a
    ...    mapping for it.
    [Arguments]    ${dev}
    ${s} =    Set Variable    ${BY_USER}[${dev}]
    FOR    ${name}    IN    udp    tcp
        ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[${dev}][${name}/upstream]
        Should Be Equal    ${ip}    ${s}[ip]    ${dev}'s ${name} flow was translated to ${ip}
    END
    Subscriber Should Have No NAT Block    ${cp}    ${s}[id]
    No CGNAT Mapping For    ${up1}    ${s}[ip]
    No CGNAT Mapping For    ${up2}    ${s}[ip]

NAT Block Should Count
    [Documentation]    The session's nat block names the pool, lists at
    ...    least one block and counts the two stream flows' sessions and
    ...    packets both ways from the forwarding member's report.
    [Arguments]    ${id}    ${pool}
    ${nat} =    Subscriber NAT Block    ${cp}    ${id}
    Should Be Equal    ${nat}[pool]    ${pool}    ${nat}
    Should Not Be Empty    ${nat}[blocks][block]    ${nat}
    Should Be True    int(${nat}[active-sessions]) >= 2 and int(${nat}[ports-in-use]) >= 2    ${nat}
    Should Be True    int(${nat}[translations-in2out]) > 0 and int(${nat}[translations-out2in]) > 0    ${nat}

NAT Block Should Count Exhaustion
    [Arguments]    ${id}
    ${nat} =    Subscriber NAT Block    ${cp}    ${id}
    Should Be True    int(${nat}[port-exhaustion-drops]) > 0    ${nat}

NAT Pool Should Have Allocated
    [Arguments]    ${name}    ${expected}
    ${state} =    NAT Pool State    ${cp}    ${name}
    Should Be Equal As Integers    ${state}[blocks-allocated]    ${expected}    ${name} has ${state}[blocks-allocated] blocks allocated, want ${expected}

Open Flows From
    [Documentation]    Datagrams from the subscriber's address with
    ...    consecutive source ports, framed as the session's own on the
    ...    access side (lib/udp-flows.py in the blaster container): one
    ...    new translation session per port, the rounds re-sending every
    ...    flow. The subscriber sits on S-VID 100 unless the circuit's
    ...    tags are named.
    [Arguments]    ${mac}    ${local}    ${ip}    ${count}    ${base}=30000    ${rounds}=1    ${vlan}=100.7
    ${text} =    Docker Exec Should Succeed    ${subscribers}
    ...    python3 ${UDP_FLOWS} --access eth1 --client-mac ${mac} --ac-mac ${local} --client-ip ${ip} --dst-ip ${core-ip} --vlan ${vlan} --sport-base ${base} --count ${count} --rounds ${rounds}
    Log    ${text}

UDP Flow Ports
    [Documentation]    The outside port of each of the subscriber's UDP
    ...    sessions whose inside port lies in the range, by inside
    ...    port; fails until the member holds every one of them.
    [Arguments]    ${up}    ${ip}    ${base}    ${count}
    ${sessions} =    CGNAT Sessions For    ${up}    ${ip}
    ${ports} =    Evaluate    {f['inside-port']: f['outside-port'] for f in $sessions if f['proto'] == 'udp' and ${base} <= f['inside-port'] < ${base} + ${count}}
    Length Should Be    ${ports}    ${count}    ${up} holds ${ports}
    RETURN    ${ports}

Start Subscriber Capture
    [Documentation]    tcpdump in bngblaster's namespace on the access
    ...    interface (32's Downstream Frames With TOS shape, in the
    ...    background) for the ICMP Destination Unreachable code 1
    ...    replies toward the subscriber's address; the frames carry the
    ...    circuit's two tags. Returns the process and its file.
    [Arguments]    ${ip}    ${name}
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${subscribers}
    Should Be Equal As Integers    ${rc}    0    ${pid}
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${file} =    Set Variable    ${out-dir}/${lab-name}-${name}.pcap.txt
    Remove File    ${file}
    # The escaped = keeps Robot from reading the filter as a named argument.
    ${handle} =    Start Process    sudo    nsenter    -t    ${pid}    -n    tcpdump    -i    eth1    -l    -nn    -c    50
    ...    vlan and vlan and dst host ${ip} and icmp[0] \= 3 and icmp[1] \= 1    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}    ${file}

Stop Subscriber Capture
    [Documentation]    Interrupts the capture so tcpdump flushes (the
    ...    filter's address makes the kill specific), then returns what
    ...    it wrote.
    [Arguments]    ${handle}    ${ip}    ${file}
    Run And Return Rc And Output    sudo pkill -INT -f "tcpdump -i eth1 .*dst host ${ip} "
    Wait For Process    ${handle}    timeout=10s
    ${out} =    Get File    ${file}
    Log    ${out}
    RETURN    ${out}

A Session Should Use The Block
    [Documentation]    At least one translation session of the inside
    ...    address has its outside port in the block given as (outside,
    ...    port-start, port-end).
    [Arguments]    ${up}    ${inside}    ${range}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    ${in} =    Evaluate    [s for s in $sessions if s['outside'] == $range[0] and $range[1] <= s['outside-port'] <= $range[2]]
    Should Not Be Empty    ${in}    no session of ${inside} on ${up} uses ${range}

Stream Session Ports
    [Documentation]    The outside address and port of the subscriber's
    ...    udp and tcp stream flows (inside ports 20001 and 20002) on the
    ...    member, keyed by (proto, inside port); fails until both are
    ...    there.
    [Arguments]    ${up}    ${inside}
    ${ports} =    CGNAT Session Ports For    ${up}    ${inside}
    ${mine} =    Evaluate    {k: v for k, v in $ports.items() if k in (('udp', 20001), ('tcp', 20002))}
    Length Should Be    ${mine}    2    ${inside} on ${up} holds ${ports}
    RETURN    ${mine}

Stream Session Ports Should Be
    [Arguments]    ${up}    ${inside}    ${expected}
    ${ports} =    Stream Session Ports    ${up}    ${inside}
    Should Be Equal    ${ports}    ${expected}    ${inside} on ${up} translates to ${ports}, before ${expected}

Reduced Mappings
    [Documentation]    The member's mappings as (inside, pool, blocks)
    ...    sorted by inside address: what a restart must leave as it
    ...    found it, the node-local owner and table left out.
    [Arguments]    ${up}
    ${mappings} =    CGNAT Mappings In VPP    ${up}
    ${reduced} =    Evaluate    sorted((m['inside'], m['pool'], tuple((b['outside'], b['port-start'], b['port-end']) for b in m['blocks'])) for m in $mappings if not m['withdrawing'])
    RETURN    ${reduced}

Pool Refusal Should Name The Capacity
    [Documentation]    A new entity status from a member since the count
    ...    names the capacity it refused (the plugin's max_sessions below
    ...    the sessions a worker holds).
    [Arguments]    ${previous}
    ${rc}    ${lines} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -F -- '"msg":"entity status"' | tail -n +${${previous} + 1}
    Should Not Be Empty    ${lines}    no entity status since the shrink
    Should Match Regexp    ${lines}    max_sessions|holds    the refusal names something else: ${lines}
