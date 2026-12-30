# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The scripted IPv6 ND client (lib/nd-client.py) as a
...                 second subscriber oracle beside bngblaster: one
...                 message per keyword from the subscribers container,
...                 the observation as a dictionary. bngblaster reads the
...                 first RA only and answers NS for its own address; this
...                 client sends the RS, the NS for the gateway (unicast
...                 and the DAD shape), a rogue RA for the guard, listens
...                 for the RAs on the circuit and sends IPv6 from any
...                 source the suite names (design/dhcpv6-ipoe.md, "The
...                 scripted ND client").
Library             OperatingSystem
Library             String
Library             Collections
Resource            common.robot

*** Variables ***
${ND_CLIENT}        /lib/nd-client.py

*** Keywords ***
ND Client
    [Documentation]    Runs one client command and returns the parsed
    ...    observation; for rs and ns, ${out}[reply] is the RA or NA
    ...    dictionary or None (silence). ${extra} holds the command's own
    ...    flags (after it), ${pre} the client's (before it).
    [Arguments]    ${container}    ${iface}    ${mac}    ${command}    ${extra}=${EMPTY}    ${pre}=${EMPTY}
    ${text} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${ND_CLIENT} --iface ${iface} --mac ${mac} ${pre} ${command} ${extra}
    Log    ${text}
    ${out} =    Evaluate    json.loads($text)    modules=json
    RETURN    ${out}

Client Router Solicitation
    [Arguments]    ${container}    ${iface}    ${mac}    ${extra}=${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    rs    ${extra}
    RETURN    ${out}[reply]

Client Neighbor Solicitation
    [Arguments]    ${container}    ${iface}    ${mac}    ${target}    ${extra}=${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    ns ${target}    ${extra}
    RETURN    ${out}[reply]

Client Echo Request
    [Documentation]    rfc4443 4.1: one Echo Request to the target, from
    ...    the client's link-local unless ${extra} names a source;
    ...    returns the Echo Reply or None (silence).
    [Arguments]    ${container}    ${iface}    ${mac}    ${target}    ${extra}=${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    echo ${target}    ${extra}
    RETURN    ${out}[reply]

Client Listens For RAs
    [Arguments]    ${container}    ${iface}    ${mac}    ${seconds}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    ra-listen    pre=--timeout ${seconds}
    RETURN    ${out}[ras]

Client Sends A Rogue RA
    [Arguments]    ${container}    ${iface}    ${mac}
    ND Client    ${container}    ${iface}    ${mac}    ra-send

Client Announces Its Address
    [Documentation]    rfc9131 6.1.2: the unsolicited NAs a node sends
    ...    for an address it configured, to all-routers, one per
    ...    RetransTimer; count of them.
    [Arguments]    ${container}    ${iface}    ${mac}    ${address}    ${count}=3
    ND Client    ${container}    ${iface}    ${mac}    na ${address}    --count ${count} --interval 0.2

Client Sends IPv6
    [Documentation]    UDP datagrams from the source to the destination,
    ...    count at pps (0 means as fast as the loop goes).
    [Arguments]    ${container}    ${iface}    ${mac}    ${src}    ${dst}    ${count}=1    ${pps}=0
    ND Client    ${container}    ${iface}    ${mac}    send --src ${src} --dst ${dst} --count ${count} --pps ${pps}

Start Client IPv6 Flow
    [Documentation]    The same in the background, for the switchover
    ...    cases: the flow runs across the move.
    [Arguments]    ${container}    ${iface}    ${mac}    ${src}    ${dst}    ${count}    ${pps}
    ${handle} =    Start Process    docker    exec    ${container}
    ...    python3    ${ND_CLIENT}    --iface    ${iface}    --mac    ${mac}
    ...    send    --src    ${src}    --dst    ${dst}    --count    ${count}    --pps    ${pps}
    RETURN    ${handle}

Reply Should Be An RA
    [Documentation]    rfc4861 4.2 as the host validates it (6.1.2): from a
    ...    link-local source with hop limit 255, M and O set for an IPoE
    ...    circuit (ADR 0041 point 3), the source link-layer option the
    ...    virtual MAC.
    [Arguments]    ${reply}    ${vmac}
    Should Not Be Equal    ${reply}    ${None}    no RA arrived
    Should Be Equal    ${reply}[kind]    ra    not an RA: ${reply}
    Should Be Equal As Integers    ${reply}[hop_limit]    255    RA hop limit ${reply}[hop_limit]
    Should Start With    ${reply}[src]    fe80:    RA source ${reply}[src] is not link-local
    Should Be True    ${reply}[managed] and ${reply}[other]    M and O not set: ${reply}
    Should Be Equal    ${reply}[source_link_layer]    ${vmac}    source link-layer option ${reply}[source_link_layer]

Reply Should Be An NA For
    [Documentation]    rfc4861 7.2.4: R set (a router), O set, the target
    ...    copied, the target link-layer option the virtual MAC; S as the
    ...    solicitation's source dictated.
    [Arguments]    ${reply}    ${target}    ${vmac}    ${solicited}=${True}
    Should Not Be Equal    ${reply}    ${None}    no NA arrived for ${target}
    Should Be Equal    ${reply}[kind]    na    not an NA: ${reply}
    Should Be Equal    ${reply}[target]    ${target}    NA target ${reply}[target]
    Should Be True    ${reply}[router] and ${reply}[override]    R or O not set: ${reply}
    Should Be Equal    ${reply}[solicited]    ${solicited}    S flag ${reply}[solicited], want ${solicited}
    Should Be Equal    ${reply}[target_link_layer]    ${vmac}    target link-layer option ${reply}[target_link_layer]
    Should Be Equal As Integers    ${reply}[hop_limit]    255    NA hop limit ${reply}[hop_limit]

Reply Should Be Silence
    [Documentation]    rfc4861's "MUST be silently discarded" and the
    ...    design's drops are a timeout here.
    [Arguments]    ${reply}
    Should Be Equal    ${reply}    ${None}    expected silence, got ${reply}

Client Echo Request Over PPPoE
    [Documentation]    The Echo Request framed inside a live PPPoE
    ...    session, from the peer's link-local (osvbng #1043).
    [Arguments]    ${container}    ${iface}    ${mac}    ${session_id}    ${ac_mac}    ${target}    ${link_local}    ${vlan}=${EMPTY}
    ${tags} =    Set Variable If    '${vlan}' != ''    --vlan ${vlan}    ${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    echo ${target}    pre=--pppoe ${session_id} --dst-mac ${ac_mac} --link-local ${link_local} ${tags}
    RETURN    ${out}[reply]

Client Neighbor Solicitation Over PPPoE
    [Documentation]    The NS framed inside a live PPPoE session (rfc5072
    ...    sec 2) toward the AC's MAC: the router's NA on a PPP link
    ...    (research/pppoe.md PP-101, PP-104).
    [Arguments]    ${container}    ${iface}    ${mac}    ${session_id}    ${ac_mac}    ${target}    ${link_local}    ${vlan}=${EMPTY}
    ${tags} =    Set Variable If    '${vlan}' != ''    --vlan ${vlan}    ${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    ns ${target}    pre=--pppoe ${session_id} --dst-mac ${ac_mac} --link-local ${link_local} ${tags}
    RETURN    ${out}[reply]

Client Listens For RAs Over PPPoE
    [Documentation]    The RAs the AC frames inside the session (ADR 0041
    ...    amendment point 1), as the client decodes them; ${vlan} is the
    ...    circuit's tags ("100.7") when it has them.
    [Arguments]    ${container}    ${iface}    ${mac}    ${session_id}    ${seconds}    ${vlan}=${EMPTY}
    ${tags} =    Set Variable If    '${vlan}' != ''    --vlan ${vlan}    ${EMPTY}
    ${out} =    ND Client    ${container}    ${iface}    ${mac}    ra-listen    pre=--pppoe ${session_id} --timeout ${seconds} ${tags}
    RETURN    ${out}[ras]

The One SLAAC Prefix Of
    [Documentation]    The RA's one Prefix Information option as rfc8273
    ...    section 4 wants it: a /64, A set, L clear. Returns the prefix
    ...    as text ending in "::".
    [Arguments]    ${ra}
    ${n} =    Get Length    ${ra}[prefixes]
    Should Be Equal As Integers    ${n}    1    the RA carries ${n} prefixes: ${ra}
    ${p} =    Set Variable    ${ra}[prefixes][0]
    Should Be Equal As Integers    ${p}[prefix_len]    64
    Should Be True    ${p}[autonomous]    A is clear: ${p}
    Should Not Be True    ${p}[on_link]    L is set: ${p}
    RETURN    ${p}[prefix]
