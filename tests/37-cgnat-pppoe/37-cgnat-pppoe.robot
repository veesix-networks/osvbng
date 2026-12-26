# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
CGNAT for PPPoE with the one-seed owner (ADR 0062 issue 2, vbng #456;
design/cgnat.md's second section, "The lab"; v0 suites 10 and 13's
intent, never their text): suite 10's topology, four dual-stack
bngblaster PPPoE subscribers on one N:1 circuit behind a bridge that
reaches both members of one resilience group with the virtual MAC, the
FRR core learning the pool's outside prefix from the group's
advertisement, each member running two workers so the owner rule has a
choice. The tree holds the 36 pool cgn-1 over the PPPoE address pool
and the service profile nat; LOCAL authentication names it for every
session (TR-459.2 4.1.2: the block allocated at IPCP).

Every subscriber runs the 36 NAT streams, UDP and raw TCP both ways at
100 packets a second, the downstream flow learning the translated
source from the first upstream packet. The cases follow design/cgnat.md:
the pool on both members, four PPPoE subscribers online translated with
their IPv6 untouched, cgnat-in2out on the circuit's arc and a SYN
through the session arriving at the core side translated with the
clamped MSS (the clamp inside the decapsulator, before the translation
by construction), the policer's owner and the mapping's owner one
thread on every member (the one-seed owner), a session installed by
its IPv6 arm first moved to the address owner when IPCP completed, a
switchover each way with the translated source kept and the loss
bounded, and no session flapped.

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

Suite Setup         Deploy NAT PPPoE Lab
Suite Teardown      Destroy NAT PPPoE Lab

*** Variables ***
${lab-name}         osvbng-cgnat-pppoe
${lab-file}         ${CURDIR}/37-cgnat-pppoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-cnat
${cover-nodes}      cp up1 up2
${virtual-mac}      02:00:5e:00:01:01
${pool}             10.1.1
${outside}          100.64.0.0/29
${block}            256
${capacity}         100000
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${sessions}         4
${stream-flows}     16
${pps}              100

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Both Members Advertise The Address-Seeded Owner
    [Documentation]    ADR 0062 point 5: bng_pppoe 1.9 and bng_qos 1.3
    ...    on both members seed a session with an IPv4 address by its
    ...    table and address, the cgnat plugin's seed for the mapping.
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s
    Wait For Log Line    ${up2}    "msg":"bng_pppoe capabilities"    60s
    Wait For Log Line    ${up1}    "msg":"cgnat capabilities"    60s    "hairpinning":true
    Wait For Log Line    ${up2}    "msg":"cgnat capabilities"    60s    "fragments":true

Configuration With A Nat Pool Commits Over gNMI
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json    dataplane-restart

Both Dataplanes Restart With Two Workers
    [Documentation]    The tree's dataplane.workers is a launch setting,
    ...    which is a dataplane restart (ADR 0048): the CP marks the
    ...    restart pending on each member and the operator's action
    ...    restarts its VPP, which comes back with two workers for the
    ...    owner rule to choose from.
    FOR    ${up}    ${name}    IN    ${up1}    up-lab-1    ${up2}    up-lab-2
        ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
        Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${name}]/state/pending-dataplane-restart    True
        Invoke Action    ${cp}    /user-planes/user-plane[name=${name}]/restart-dataplane    {"acknowledge-disruption": true, "message": "two workers"}
        Wait For New Dataplane Epoch    ${up}    ${epochs}    90s
    END

Both Members Converge With Two Workers And The Pool Reaches Both
    [Documentation]    CGN-1 to CGN-3, CGN-16 to CGN-18 (ADR 0062 points
    ...    9 and 14): the pool is programmed on both members, the active
    ...    member advertises its outside prefix as the best path, and
    ...    each dataplane runs two workers (the launch settings), so the
    ...    owner rule below has threads to choose from.
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    2s    Pool Should Be In VPP    ${up}    1    ${outside}    ${block}    ${capacity}
        ${threads} =    Execute VPP Command    ${up}    show threads
        Should Contain    ${threads}    vpp_wk_1    ${up} runs fewer than two workers: ${threads}
    END
    Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${outside}    2
    Core Best Path Should Be From    ${core}    ${outside}    ${lo-up1}

# --- Online, translated, the arc and the clamp ---

Four PPPoE Subscribers Come Online Translated
    [Documentation]    TR-459.2 4.1.2 (the block at IPCP), CGN-8, CGN-9,
    ...    CGN-19, CGN-25: every session is on both members with a
    ...    mapping each; the udp and tcp streams verify both ways with
    ...    the resolved source inside the subscriber's block; the IPv6
    ...    flows run beside them untouched (the translation is IPv4's).
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For PPPoE Sessions In VPP    ${up1}    ${sessions}
    Wait For PPPoE Sessions In VPP    ${up2}    ${sessions}
    Wait For CGNAT Mappings In VPP    ${up1}    ${sessions}
    Wait For CGNAT Mappings In VPP    ${up2}    ${sessions}
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    ${sessions}
    # LOCAL authentication gives every session the one username, so
    # the CP's rows are keyed by bngblaster's session number through
    # the address IPCP gave it (DEV-n is session n, as in suite 36).
    ${by_ip} =    Evaluate    {s['ip']: s for s in $table}
    ${by_user} =    Create Dictionary
    FOR    ${n}    IN RANGE    1    ${sessions} + 1
        ${ip} =    Session Info Field    ${subscribers}    ${n}    ipv4-address
        Set To Dictionary    ${by_user}    DEV-${n}    ${by_ip}[${ip}]
    END
    Set Suite Variable    ${BY_USER}    ${by_user}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}
    Remember Stream Flows
    FOR    ${n}    IN RANGE    1    ${sessions} + 1
        Translated Source Should Lie In The Block    DEV-${n}
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound

cgnat-in2out Is On The Circuit's Arc And The Translated SYN Carries The Clamped MSS
    [Documentation]    ADR 0062 point 13, ADR 0043 point 1 (v0 defect 7):
    ...    the translation feature runs on the circuit's ip4-unicast arc
    ...    on both members, where ip4-input starts it for the
    ...    decapsulated packet; the MSS clamp is inside bng-pppoe-input,
    ...    before the arc, so a SYN announcing 1460 arrives at the core
    ...    side from the outside endpoint with 1452.
    FOR    ${up}    IN    ${up1}    ${up2}
        ${ifs} =    Execute VPP Command    ${up}    show interface
        ${subs} =    Get Regexp Matches    ${ifs}    host-eth1\\.\\d+
        Should Not Be Empty    ${subs}    no circuit sub-interface on ${up}: ${ifs}
        FOR    ${sub}    IN    @{subs}
            ${features} =    Execute VPP Command    ${up}    show interface features ${sub}
            Should Contain    ${features}    cgnat-in2out    cgnat-in2out is not on ${sub}'s ip4-unicast arc on ${up}: ${features}
        END
        Session Clamp In VPP Should Be    ${up}    bng_pppoe    1452    1432
    END
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up1}
    ${out} =    TCP SYN Through The UP    ${subscribers}    up    ${mac}    ${local}    ${ip}    mss=1460    pppoe=${sid}    extra=--nat
    Should Be True    ${out}[seen]    the SYN never crossed the UP: ${out}
    Should Be Equal As Integers    ${out}[mss]    1452    the SYN sent with MSS 1460 arrived with ${out}[mss]
    Should Not Be Equal    ${out}[src]    ${ip}    the SYN arrived untranslated: ${out}
    ${s} =    Evaluate    next(s for s in $BY_USER.values() if s['ip'] == '${ip}')
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Port Should Be In A Block    ${blocks}    ${out}[src]    ${out}[sport]

# --- The one-seed owner ---

The Policer And The Mapping Share One Owner
    [Documentation]    ADR 0062 point 5, ADR 0060 point 3 amended: on
    ...    each member every session's owner thread (bng_pppoe's show)
    ...    is the owner thread of its mapping (cgnat's show), both the
    ...    rule's pick for a hash of the session's table and address, so
    ...    a NAT subscriber's upstream takes one hop. With two workers
    ...    and four sessions a coincidence has one chance in sixteen per
    ...    member; both members agreeing on all four is the proof.
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${n}    IN RANGE    1    ${sessions} + 1
            ${ip} =    Set Variable    ${BY_USER}[DEV-${n}][ip]
            ${session-owner} =    PPPoE Session Owner In VPP    ${up}    ${ip}
            ${m} =    CGNAT Mapping For    ${up}    ${ip}
            Should Be Equal As Integers    ${session-owner}    ${m}[owner]    DEV-${n} (${ip}) on ${up}: the session is on thread ${session-owner}, its mapping on thread ${m}[owner]
            Log    DEV-${n} on ${up}: session and mapping on thread ${m}[owner]    console=yes
        END
    END

A Session Installed By Its IPv6 Arm First Moves To The Address Owner
    [Documentation]    ADR 0062 point 5's late address (design/cgnat.md
    ...    reading 1): IPv6CP completes in one round trip and IPCP in
    ...    two, so the dual-stack sessions were installed by their IPv6
    ...    arm first and the address landed on a re-assert; bng_pppoe
    ...    re-seeded the owner from the address and moved the session,
    ...    which is why the case above holds. The CP's install log
    ...    carries the order.
    ${rc}    ${first} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -F '"msg":"pppoe session installed"' | grep -F '"first":true' | grep -c -F '"slaac"' || true
    ${rc}    ${late} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -F '"msg":"pppoe session installed"' | grep -F '"first":false' | grep -c -F '"ip"' || true
    Log    ${first} sessions installed by their IPv6 arm first, ${late} IPv4 arms landed on a re-assert    console=yes
    Should Be True    ${first} >= 1    no session was installed by its IPv6 arm first (${first}); the move was not exercised
    Should Be True    ${late} >= ${first}    an IPv6-first session never got its address (${late} late IPv4 arms for ${first})

# --- Rule 10: the group active on the other member, both directions ---

A Switchover To up2 Keeps The Translated Source With Bounded Loss
    [Documentation]    CGN-16 to CGN-18, CGN-24, CGN-40, CGN-101, rule 10
    ...    (TR-459 4.4.1, 4.4.10, 4.4.11; ADR 0062 points 7 and 14): with
    ...    the group active on up2 the core's best path for the outside
    ...    prefix moves to it, every stream flow forwards again with no
    ...    flow losing more than a second of packets, and up2 creates
    ...    DEV-1's udp and tcp sessions on the outside ports up1 held
    ...    (the keyed choice over the same block and key), the raw TCP
    ...    flow picked up mid-stream.
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
    ${before} =    Stream Session Ports    ${up1}    ${s}[ip]
    ${loss} =    Stream Flows Loss    ${subscribers}    ${ALL-FLOWS}
    # What up1's gate had dropped before it was ever backup in this
    # stint, for the case after this one.
    ${gated} =    Backup Gate Drops In VPP    ${up1}
    Set Suite Variable    ${GATED-BEFORE}    ${gated}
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
    Verify No Session Flaps    ${subscribers}

The Old Member Sends Nothing From The Virtual MAC Once It Is Backup
    [Documentation]    ADR 0083, rule 10 (TR-459 4.4, 4.4.6): up1, backup
    ...    now, still received the downstream the core had not yet
    ...    moved, and dropped it at bng_srg's gate instead of sending it
    ...    from the group's virtual MAC, so the access bridge kept the
    ...    MAC on up2's port, where up2's activation echoes put it. The
    ...    sessions here had no translation state on up2, which could
    ...    therefore send nothing downstream to win the MAC back: before
    ...    the gate their upstream was dropped at up1 for up to an echo
    ...    interval. The gate is on no interface of the active member.
    Backup Gate Should Hold    ${up1}    ${virtual-mac}
    Backup Gate Should Be Empty    ${up2}
    ${dropped} =    Backup Gate Drops In VPP    ${up1}
    Should Be True    ${dropped} > ${GATED-BEFORE}    up1 gated nothing of the downstream it still received as a backup (${dropped}, ${GATED-BEFORE} before the switchover)
    Bridge Should Hold MAC On    ${bridge}    ${virtual-mac}    cacc-up2

A Switchover Back To up1 Keeps It
    ${s} =    Set Variable    ${BY_USER}[DEV-1]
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

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Wait For Stream Flows Verified    ${subscribers}    ${stream-flows}

*** Keywords ***
Deploy NAT PPPoE Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy NAT PPPoE Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    37-cgnat-pppoe    ${cover-nodes}

Pool Should Be In VPP
    [Arguments]    ${up}    ${pool_id}    ${prefix}    ${block_size}    ${max_sessions}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[block-size]    ${block_size}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[capacity]    ${max_sessions}    pool ${pool_id} on ${up}: ${p}

Remember Stream Flows
    [Documentation]    Every session's flow ids by stream and direction
    ...    under its name (the suite variables FLOWS and ALL-FLOWS).
    ${by_dev} =    Create Dictionary
    FOR    ${n}    IN RANGE    1    ${sessions} + 1
        ${ids} =    Session Stream Flows    ${subscribers}    ${n}
        Length Should Be    ${ids}    4    session ${n} has ${ids}
        Set To Dictionary    ${by_dev}    DEV-${n}    ${ids}
    END
    ${all} =    Evaluate    sorted(i for ids in $by_dev.values() for i in ids.values())
    Set Suite Variable    ${FLOWS}    ${by_dev}
    Set Suite Variable    ${ALL-FLOWS}    ${all}

Translated Source Should Lie In The Block
    [Arguments]    ${dev}
    ${s} =    Set Variable    ${BY_USER}[${dev}]
    ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
    Should Not Be Empty    ${blocks}    ${dev} holds no block
    FOR    ${name}    IN    udp    tcp
        ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[${dev}][${name}/upstream]
        Should Not Be Equal    ${ip}    ${s}[ip]    ${dev}'s ${name} flow arrived untranslated
        Port Should Be In A Block    ${blocks}    ${ip}    ${port}
    END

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
