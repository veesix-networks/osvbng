# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The scripted TCP SYN (lib/tcp-syn.py) through the user
...                 plane, the proof of the MSS clamp on the wire (ADR
...                 0043; research/pppoe.md PP-111 to PP-116). The
...                 subscribers container sits on both edges of the UP:
...                 a SYN with a chosen MSS leaves one edge and the
...                 forwarded copy's MSS is read on the other, upstream
...                 (the subscriber's SYN, framed in its session) and
...                 downstream (the far end's SYN or SYN-ACK through the
...                 core). bngblaster sends no TCP in these suites.
Library             OperatingSystem
Library             String
Library             Collections
Resource            common.robot

*** Variables ***
${TCP_SYN}          /lib/tcp-syn.py

*** Keywords ***
TCP SYN Through The UP
    [Documentation]    One SYN in ${direction} (up or down) with the MSS
    ...    option ${mss}; returns the observation dictionary (seen, mss,
    ...    sent_mss, flags). ${pppoe} is the session id for a PPPoE
    ...    session, empty for IPoE; ${vlan} the circuit's tags
    ...    (outer.inner); ${extra} the client's own flags (--syn-ack).
    [Arguments]    ${container}    ${direction}    ${client_mac}    ${ac_mac}    ${client_ip}
    ...    ${mss}=65535    ${pppoe}=${EMPTY}    ${vlan}=100.7    ${core_ip}=10.100.0.2    ${gateway}=10.100.0.1
    ...    ${extra}=${EMPTY}    ${access}=eth1    ${core}=eth2
    ${session} =    Set Variable If    '${pppoe}' == ''    ${EMPTY}    --pppoe ${pppoe}
    ${text} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${TCP_SYN} --access ${access} --core ${core} --direction ${direction} --client-mac ${client_mac} --ac-mac ${ac_mac} --client-ip ${client_ip} --core-ip ${core_ip} --gateway ${gateway} --vlan ${vlan} --mss ${mss} ${session} ${extra}
    Log    ${text}
    ${out} =    Evaluate    json.loads($text)    modules=json
    RETURN    ${out}

SYN Should Arrive With MSS
    [Documentation]    The forwarded copy was seen and its MSS option is
    ...    ${want}: the clamp lowered an option above it (PP-111,
    ...    PP-113) or left one at or below it alone.
    [Arguments]    ${container}    ${direction}    ${client_mac}    ${ac_mac}    ${client_ip}    ${sent}    ${want}
    ...    ${pppoe}=${EMPTY}    ${vlan}=100.7    ${extra}=${EMPTY}    ${core_ip}=10.100.0.2    ${gateway}=10.100.0.1
    ${out} =    TCP SYN Through The UP    ${container}    ${direction}    ${client_mac}    ${ac_mac}    ${client_ip}
    ...    mss=${sent}    pppoe=${pppoe}    vlan=${vlan}    extra=${extra}    core_ip=${core_ip}    gateway=${gateway}
    Should Be True    ${out}[seen]    the ${direction} SYN with MSS ${sent} never crossed the UP: ${out}
    Should Be Equal As Integers    ${out}[mss]    ${want}    the ${direction} SYN sent with MSS ${sent} arrived with ${out}[mss], want ${want}

PPPoE Session Wire Identity
    [Documentation]    The session as bng_pppoe prints it: the session
    ...    id, the client MAC, the local MAC the circuit answers from and
    ...    the IPv4 address, for framing a SYN inside it.
    [Arguments]    ${up}
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe sessions
    ${m} =    Get Regexp Matches    ${out}    \\] id (\\d+) client (\\S+) local (\\S+) (\\d+\\.\\d+\\.\\d+\\.\\d+) vrf    1    2    3    4
    Should Not Be Empty    ${m}    no bng_pppoe session on ${up}: ${out}
    RETURN    ${m}[0][0]    ${m}[0][1]    ${m}[0][2]    ${m}[0][3]

IPoE Session Wire Identity
    [Documentation]    The session as bng_ipoe prints it: the client MAC,
    ...    the IPv4 address and the local MAC.
    [Arguments]    ${up}    ${address}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    ${pattern} =    Replace String    ${address}    .    \\.
    # A space after the variable: Robot reads "${pattern}[" as an index.
    ${m} =    Get Regexp Matches    ${out}    client (\\S+) ${pattern} [^\\n]*?local (\\S+)    1    2
    Should Not Be Empty    ${m}    no bng_ipoe session at ${address} on ${up}: ${out}
    RETURN    ${m}[0][0]    ${m}[0][1]

Session Clamp In VPP Should Be
    [Documentation]    The circuit line of a session plugin's show carries
    ...    the clamp as programmed: `mss <v4> <v6>`.
    [Arguments]    ${up}    ${plugin}    ${v4}    ${v6}
    ${out} =    Execute VPP Command    ${up}    show ${plugin} sessions
    # bng_pppoe prints "port <if> group <name>[ backup] mss ..", bng_ipoe
    # "port <if> mtu <n> mtu6 <n> mss ..".
    Should Match Regexp    ${out}    port \\S+( group \\S+)?( backup)?( mtu \\d+ mtu6 \\d+)? mss ${v4} ${v6}    the clamp on ${up} is not ${v4} ${v6}: ${out}
