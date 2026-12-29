# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 22-mss-clamp on the CUPS pair, the rfc4638 half (PP-18, PP-30,
PP-57; research/pppoe.md Exit): a profile with max-payload 1500 and a
client that sends PPP-Max-Payload 1500 and requests an MRU of 1500
negotiate an MRU of 1500 on the plugin's session, and 1500 byte packets
forward both ways through bng_pppoe. On a second circuit whose profile
keeps the rfc2516 1492 default the tag is not echoed, the client's MRU
of 1500 is Nak'd to 1492 and adopted, and a 1500 byte downstream packet
with DF set draws the plugin's ICMP instead of forwarding (ADR 0034
point 1: no fragmentation, the MRU enforced at the encap). v0's MSS
assertions wait for an MssClamp producer (the ServiceBundle field has
none yet) and its per-session interface MTU has no counterpart (no
interface per session, ADR 0034).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../tcpsyn.robot

Suite Setup         Deploy Max-Payload Lab
Suite Teardown      Destroy Max-Payload Lab

*** Variables ***
${lab-name}         osvbng-pppoe-max-payload
${lab-file}         ${CURDIR}/08-pppoe-max-payload.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

A Max-Payload Over The Port's MTU Is Refused From Either Side
    [Documentation]    rfc4638 5.1 (PP-18): the MRU cap is the lesser of
    ...    the tag and the port's MTU minus the PPPoE 8, and the
    ...    frontend caps at max-payload, so a commit that leaves
    ...    max-payload plus 8 above the mtu of a port its circuit rides
    ...    is refused naming the profile, the circuit, the port and the
    ...    user-plane: the profile raised to 1593 over access0's 1600,
    ...    and access0 lowered to 1507 under the profile's 1500. Neither
    ...    refusal reaches the running configuration, which the next
    ...    case's MRU of 1500 also relies on.
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/max-payload-over-port.json
    Should Not Be Equal As Integers    ${rc}    0    the raised profile was committed: ${out}
    Should Contain    ${out}    pppoe profile ppp-1500: max-payload 1593 needs an mtu of at least 1601 on port "access0", which circuit ac-1500 rides on user-plane "up-lab-1" at mtu 1600
    ${rc}    ${out} =    Configure CP    ${cp}    ${CURDIR}/config/cp/port-under-max-payload.json
    Should Not Be Equal As Integers    ${rc}    0    the lowered port was committed: ${out}
    Should Contain    ${out}    pppoe profile ppp-1500: max-payload 1500 needs an mtu of at least 1508 on port "access0", which circuit ac-1500 rides on user-plane "up-lab-1" at mtu 1507
    Config Leaf Should Be    ${cp}    /subscriber-management/pppoe/profiles/profile[name=ppp-1500]/config/max-payload    1500
    Config Leaf Should Be    ${cp}    /user-planes/user-plane[name=up-lab-1]/ports/port[name=access0]/config/mtu    1600

PPP-Max-Payload 1500 Negotiates An MRU Of 1500
    [Documentation]    rfc4638 sec 4 and 5.1 (PP-30, PP-18): the profile
    ...    allows 1500, the PADI's tag is echoed and the cap is raised to
    ...    min(tag, max-payload); the client's MRU of 1500 is accepted
    ...    and becomes the entity's ppp_mtu on the plugin's session.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    10\\.1\\.1\\.\\d+ vrf 0 mtu 1500    the negotiated MRU is not 1500

The Session's MSS Clamp Follows The Negotiated MRU
    [Documentation]    v0 suite 22's MSS half (ADR 0043; PP-111, PP-113,
    ...    PP-116): the profile says nothing, so the clamp is the MRU
    ...    less the fixed headers, 1460 and 1440 at 1500 (rfc6691 sec 2),
    ...    on the plugin's session; a subscriber SYN announcing 65535
    ...    reaches the core with 1460 and a SYN-ACK from the core
    ...    announcing 65535 reaches the session with 1460 (both
    ...    directions, rfc879 sec 3); a SYN at 1400 passes untouched (the
    ...    receiver's own bound is never raised).
    Session Clamp In VPP Should Be    ${up1}    bng_pppoe    1460    1440
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up1}
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    65535    1460    pppoe=${sid}
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    ${ip}    65535    1460    pppoe=${sid}    extra=--syn-ack
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    1400    1400    pppoe=${sid}
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-input\\s+TCP SYN MSS clamped    the upstream clamp counted nothing
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-encap4\\s+TCP SYN MSS clamped    the downstream clamp counted nothing

1500 Byte Packets Forward Both Ways
    [Documentation]    rfc1661 6.1 (PP-57), rfc2516 sec 7: a 1500 byte
    ...    IP packet rides the session in each direction, the encap
    ...    counts nothing over the MRU, and the client renegotiated
    ...    nothing.
    Wait For Stream Flows Verified    ${subscribers}    2
    Wait For Traffic Flowing    ${subscribers}    1
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Not Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-encap4\\s+IPv4 over the MRU    a 1500 byte packet was refused under a 1500 MRU
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1
    Should Be Equal As Integers    ${flapped}    0
    Wait For PPPoE Sessions Gone From VPP    ${up1}

The Client's Terminate-Request Reaches The CP Whole
    [Documentation]    rfc1661 5.5: blaster's clean stop sends a bare
    ...    Terminate-Request, four octets, shorter than an echo. The
    ...    plugin punts it with the rest of LCP and never drops it as a
    ...    truncated echo, so the session ends with User Request on the
    ...    Terminate-Request, not on the client's PADT fallback. The
    ...    first run of this suite found bng_pppoe checking the echo
    ...    length before the code (vbng-vpp #7).
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":1
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Not Contain    ${errors}    echoes dropped, truncated    a short LCP frame was dropped as a truncated echo
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-input\\s+control frames punted    no control frame reached the CP through the plugin

Without The Tag Echoed The MRU Is Capped At 1492
    [Documentation]    rfc2516 sec 7, rfc4638 sec 4 (PP-18, PP-30): the
    ...    profile keeps the default, so the tag is not echoed and the
    ...    1492 constraint stays; the client's MRU of 1500 is Nak'd to
    ...    1492 (rfc1661 5.3), adopted, and the session is installed at
    ...    1492. v0 accepted 1500 here (research/pppoe.md defect 11).
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-1492.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"pppoe session installed"    ${installed}    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    10\\.1\\.1\\.\\d+ vrf 0 mtu 1492    the MRU was not capped at 1492

At 1492 The Clamp Is 1452 And A Home LAN's SYN Is Rewritten
    [Documentation]    The rfc2516 default: 1452 and 1432 on the session
    ...    (PP-111, PP-116); the SYN a host behind the CPE sends from its
    ...    1500 byte LAN announces 1460 and reaches the core with 1452,
    ...    the far end's SYN-ACK announcing 1460 reaches the session with
    ...    1452 (PP-113), which is the case the Question of the research
    ...    note names. The circuit is the single-tagged one.
    Session Clamp In VPP Should Be    ${up1}    bng_pppoe    1452    1432
    ${sid}    ${mac}    ${local}    ${ip} =    PPPoE Session Wire Identity    ${up1}
    SYN Should Arrive With MSS    ${subscribers}    up    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}    vlan=200
    SYN Should Arrive With MSS    ${subscribers}    down    ${mac}    ${local}    ${ip}    1460    1452    pppoe=${sid}    vlan=200    extra=--syn-ack

An Oversized Downstream Packet Draws ICMP Instead Of Forwarding
    [Documentation]    ADR 0034 point 1: the encap checks the MRU; a
    ...    1500 byte downstream packet with DF set over a 1492 MRU is
    ...    answered with ICMP and not forwarded, so the downstream flow
    ...    of the big stream never verifies while the small session
    ...    traffic does.
    Wait For Traffic Flowing    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    2s
    ...    Encap Refused An Oversized Packet    ${up1}
    Sleep    10s    ten seconds in which the oversized flow must not verify
    ${verified} =    Stream Flows Verified    ${subscribers}
    Should Be True    ${verified} < 2    the oversized downstream flow verified (${verified} flows)
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A Packet Over One Buffer Forwards Both Ways
    [Documentation]    osvbng #910: max-payload goes to 9000, and a frame
    ...    over 2,048 octets is in more than one of VPP's buffers. The
    ...    decap held its PPPoE LENGTH against the first one's and
    ...    dropped every upload over some 2,020 octets, while the
    ...    downloads passed. 3,000 octets here, over links that carry
    ...    them, and nothing counted as a bad LENGTH.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/jumbo.json
    FOR    ${link}    IN    eth1    eth2
        Docker Exec Should Succeed    ${subscribers}    ip link set ${link} mtu 3100
    END
    Wait For Audit Clean    ${cp}    up-lab-1
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-3000.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"pppoe session installed"    ${installed}    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    10\\.1\\.1\\.\\d+ vrf 0 mtu 3000    the negotiated MRU is not 3000
    Wait For Stream Flows Verified    ${subscribers}    2
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Should Not Contain    ${errors}    LENGTH exceeds    an upload was dropped for its length
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

*** Keywords ***
Deploy Max-Payload Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Max-Payload Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    08-pppoe-max-payload    ${cover-nodes}

Config Leaf Should Be
    [Documentation]    One running configuration leaf read over gNMI.
    [Arguments]    ${cp}    ${path}    ${expected}
    ${out} =    Get State    ${cp}    ${path}    config
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    Should Be Equal As Strings    ${value}    ${expected}    ${path} reads ${value}, want ${expected}

Encap Refused An Oversized Packet
    [Arguments]    ${up}
    ${errors} =    Execute VPP Command    ${up}    show errors
    # The CLI truncates the reason column ("... with DF, ICMP sen").
    Should Match Regexp    ${errors}    [1-9]\\d*\\s+bng-pppoe-encap4\\s+IPv4 over the MRU with DF    no ICMP for a packet over the MRU
