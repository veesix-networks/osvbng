# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The L2TP LAC against bngblaster as the PPPoE client and the LNS (osvbng
#560, design/l2tp.md "The lab" and "A LAC session, step by step";
research/l2tp.md "bngblaster" for what the oracle can and cannot
show). AAA is LOCAL, so the tunnel set is the circuit's LAC binding
(ADR 0075 point 11) and the Stop's cause is read where a LOCAL session
shows it, the CP's "pppoe session ended" line (tests/47-l2tp-radius
reads the accounting records). Three circuits on one port and one
group, each bound to its own set: ac-lac (100.7) to lns-1, ac-auth
(100.8) to lns-2 with a secret, ac-dead (100.9) to an address nothing
answers and then lns-3.

Every case makes its own state (Fresh BNG Blaster, Ensure Tunnelled
Sessions) and reads counters as deltas, so the suite runs twice on a
standing lab and a case runs alone (ADR 0063); the one exception is
named in its case.

What blaster cannot show here, and why the cases assert what they do:

- Its PPPoE client binds to its own LNS session only when the PAP Ack
  or CHAP Success it receives carries the LNS's reply message, and its
  LNS sends that only in answer to a PAP or CHAP packet that arrived
  over the tunnel (bbl_access.c bbl_access_l2tp, research/l2tp.md
  finding 10). Under ADR 0077 point 2 the LAC answers the
  authentication itself once the ICCN is acknowledged, so no such
  packet crosses the tunnel and the client stays unbound. ADR 0077
  point 2 stands, so two things this oracle cannot do here:
  - No IP session traffic through the tunnel: an unbound client's
    session-traffic flows are not sent into it. "Forwards Both Ways"
    is therefore proven on the PPP frames the bridge carries (the
    client's IPCP, which only the LNS answers, and its LCP echoes) and
    on the plugin's bridge counters in both directions, not on
    blaster's verified flows.
  - No CDN with chosen codes: l2tp-session-terminate takes the PPPoE
    session id and refuses a client that is not bound ("no L2TP
    session"), and the control socket has no command by tunnel and
    L2TP session id. The LNS CDN case is therefore on the one CDN
    blaster's LNS sends by itself (below), and what a chosen Result
    Code, Error Code and message do is proven by the Go tests
    TestEveryCellOfTheLacIncomingCallTable,
    TestAReceivedResult2IsReadWithItsErrorCode and
    TestACdnFromTheLnsEndsTheSessionAndIsNotAnswered
    (internal/cp/l2tp). A StopCCN with chosen codes it can send, by
    tunnel id, and the StopCCN case does.
- It ends a session with an LCP Terminate-Request, which the LAC
  bridges to the LNS, and the LNS answers that with a CDN (Result Code
  0, the rfc3145 code 3 with Direction 1) and no Terminate-Ack. So
  blaster's own stop is an LNS CDN, which the LNS CDN case uses, and
  the PADT case sends the PADT with tests/lib/pppoe-padt.py. Result
  Code 0 is no value of rfc2661 4.4.2 and reads as Lost Service (every
  code but 1, 3 and 7 does); that the stop was the subscriber's is in
  the rfc3145 AVP alone, which vbng #563 reads.
- A CSUN, the header bits of what the LNS sent, the Challenge, the
  proxy LCP AVPs, Bearer and Framing Type and the Call Serial Number
  are not in its control socket. The CSURQ case reads the wire.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot
Resource            ../bngblaster.robot
Resource            ../l2tp.robot

Suite Setup         Deploy L2TP LAC Lab
Suite Teardown      Destroy L2TP LAC Lab

*** Variables ***
${lab-name}         osvbng-l2tp-lac
${lab-file}         ${CURDIR}/45-l2tp-lac.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${logical-up}       up-lab-1
${virtual-mac}      02:00:5e:00:01:01
# The group's local address in the default instance: the source of
# every tunnel (ADR 0069 point 3).
${local}            192.0.2.1
# blaster's l2tp-server addresses, inside the core link's subnet.
${lns-1}            10.100.0.10
${lns-2}            10.100.0.11
${lns-3}            10.100.0.12
# An address of the same subnet nothing answers ARP for.
${lns-silent}       10.100.0.99
# What blaster's LNS gives a client in IPCP (bbl_def.h MOCK_IP_REMOTE):
# an address only the LNS could have handed out.
${lns-client-ip}    10.10.10.10
# The tunnel profile's leaves the cases read back.
${host-name}        osvbng-lac
${tx-speed}         100000000
${rx-speed}         20000000
${dead-time}        30
# ac-lac's tags as the client frames them and as called-number-format
# "$svlan$.$cvlan$" renders them.
${client-vlan}      100.7

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    ${logical-up}

The Member Holds The Group's Local Address
    [Documentation]    ADR 0069 points 2 and 3: the tunnel's source is
    ...    the group's local address in the LAC binding's instance, and
    ...    bng_srg on the member owns it before any tunnel opens.
    Wait Until Keyword Succeeds    30s    1s
    ...    Member Should Own Local Address    ${up1}    srg-1    ${local}

A Session Through The Tunnel Forwards Both Ways
    [Documentation]    L2TP-13, L2TP-14, L2TP-58, L2TP-66, L2TP-72,
    ...    L2TP-74, L2TP-95, L2TP-97, L2TP-101, L2TP-103, L2TP-170 to
    ...    L2TP-173, L2TP-V3-4, L2TP-RAD-32, L2TP-RAD-34, L2TP-TR-1 to
    ...    L2TP-TR-3, L2TP-TR-9, L2TP-TR-11, L2TP-TR-14, L2TP-TR-15
    ...    (rfc2661 5.1, 7.2.1 and 7.4.1; ADR 0071 points 3 and 4): the
    ...    first session of the circuit opens the tunnel from the
    ...    group's local address to port 1701, SCCRQ, SCCRP and SCCCN,
    ...    then ICRQ, ICRP and ICCN, each side holding the other's
    ...    assigned ids; the PppoeSession is applied again with its
    ...    bridge member and from there the UP carries every PPP frame.
    ...    The frontend starts no NCP: the client's address is the one
    ...    blaster's LNS hands out, which reaches it only through the
    ...    tunnel and back, and its LCP echoes are answered by the LNS
    ...    with the echo offload off. See the Comments for why the
    ...    proof is the bridged PPP frames and not blaster's flows.
    Fresh BNG Blaster
    ${before} =    L2TP Counters    ${cp}
    ${drops} =    L2TP Drops    ${cp}
    ${handed} =    Count Log Lines    ${cp}    "msg":"pppoe session handed off"
    ${up-before} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-bridge-encap    encapsulated
    ${down-before} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    bridged
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"pppoe session handed off"    ${handed}    30s
    # The tunnel, as each end holds it.
    ${lns} =    Wait For L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-1}
    Should Be Equal    ${lns}[peer-name]    ${host-name}    the Host Name of our SCCRQ
    Should Be Equal    ${lns}[peer-address]    ${local}    the SCCRQ's source
    Should Be Equal    ${lns}[server-name]    lns-1
    L2TP Tunnel Should Read    ${ours}    role    LAC
    L2TP Tunnel Should Read    ${ours}    network-instance    default
    L2TP Tunnel Should Read    ${ours}    resilience-group    srg-1
    L2TP Tunnel Should Read    ${ours}    tunnel-profile    lac
    L2TP Tunnel Should Read    ${ours}    local-address    ${local}
    L2TP Tunnel Should Read    ${ours}    peer-address    ${lns-1}
    L2TP Tunnel Should Read    ${ours}    peer-port    1701
    L2TP Tunnel Should Read    ${ours}    local-host-name    ${host-name}
    L2TP Tunnel Should Read    ${ours}    peer-host-name    lns-1
    L2TP Tunnel Should Read    ${ours}    peer-vendor-name    bngblaster
    L2TP Tunnel Should Read    ${ours}    peer-receive-window    16
    L2TP Tunnel Should Read    ${ours}    local-tunnel-id    ${lns}[peer-tunnel-id]
    L2TP Tunnel Should Read    ${ours}    peer-tunnel-id    ${lns}[tunnel-id]
    L2TP Tunnel Should Read    ${ours}    sessions    1
    Should Not Be True    $ours.get('authenticated', False)    a tunnel with no secret reads authenticated
    # The session, as each end holds it.
    Wait For L2TP Sessions On LNS    ${subscribers}    1
    ${mac} =    Session Info Field    ${subscribers}    1    mac
    ${call} =    L2TP Session On LNS By Calling Number    ${subscribers}    ${mac}
    ${sub} =    L2TP Subscriber By Calling Number    ${cp}    ${mac}
    Should Be Equal As Integers    ${call}[tunnel-id]    ${lns}[tunnel-id]
    L2TP Subscriber Should Read    ${sub}    role    LAC
    L2TP Subscriber Should Read    ${sub}    tunnel    ${ours}[id]
    L2TP Subscriber Should Read    ${sub}    local-session-id    ${call}[peer-session-id]
    L2TP Subscriber Should Read    ${sub}    peer-session-id    ${call}[session-id]
    # The entities on the member (ADR 0073 points 1 to 4).
    ${tunnels} =    Execute VPP Command    ${up1}    show bng_l2tp tunnels
    # The port is the one the SCCRP came from, learned by the CP from
    # the arrival and set on the entity in place (L2TP-184).
    Should Match Regexp    ${tunnels}    \\] ${local} id ${ours}[local-tunnel-id] to ${lns-1} port 1701 id ${ours}[peer-tunnel-id] vrf 0, 1 session\\(s\\)    the tunnel entity: ${tunnels}
    Should Not Contain    ${tunnels}    UNREACHABLE
    ${sessions} =    Execute VPP Command    ${up1}    show bng_l2tp sessions
    Should Match Regexp    ${sessions}    id ${sub}[local-session-id] peer-id ${sub}[peer-session-id] bridged to access session \\d+, not sequencing    the bridge member: ${sessions}
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${pppoe} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Contain    ${pppoe}    handed off to bng_l2tp session    the access half is not bridged: ${pppoe}
    Should Not Contain    ${pppoe}    echo every    the echo offload is on for a handed-off session (R-28): ${pppoe}
    # Both ways: the client's IPCP opened against the LNS, which is a
    # Configure-Request up the tunnel and the LNS's answers down it.
    Session Info Field Should Match    ${subscribers}    1    lcp-state    Opened
    Session Info Field Should Match    ${subscribers}    1    ipcp-state    Opened
    Session Info Field Should Match    ${subscribers}    1    ipv4-address    ${lns-client-ip}
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-bridge-encap    encapsulated    ${up-before}
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    bridged    ${down-before}
    LNS Data Moves Both Ways And The Session Holds    ${lns-1}
    # The session is accounted by the IP it carries. All it has carried
    # is LCP, its authentication, IPCP and echoes, bridged both ways:
    # none of it is a packet or an octet of the subscriber's, as it is
    # not on a terminated session. Counted as packets with no octets,
    # its Stop read packets and no octets.
    ${pppoe} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Contain    ${pppoe}    rx 0 packets 0 bytes, tx 0 packets 0 bytes    control frames counted as the subscriber's: ${pppoe}
    # What the component counted for one tunnel and one call, and
    # nothing dropped on the way.
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-opened    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    handoffs-failed    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    0
    ${drops-after} =    L2TP Drops    ${cp}
    Should Be Equal    ${drops-after}    ${drops}    the component dropped on a clean setup

A Second Session Joins The Same Tunnel
    [Documentation]    L2TP-96, L2TP-165, L2TP-RAD-14 to L2TP-RAD-16
    ...    (ADR 0076 points 3 and 4, reading 4): a second session of
    ...    the same tunnel key is a second call on the tunnel that is
    ...    there, not a second tunnel, with a session id of its own and
    ...    a Call Serial Number above the first's (choice 3), and the
    ...    first session is not disturbed by it.
    Ensure Tunnelled Sessions    1
    ${before} =    L2TP Counters    ${cp}
    ${ours-before} =    L2TP Tunnel To    ${cp}    ${lns-1}
    ${lns-before} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${flapped} =    Sessions Flapped    ${subscribers}
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    2
    Wait For L2TP Sessions On LNS    ${subscribers}    2    tunnel_id=${lns-before}[tunnel-id]
    Wait For L2TP Tunnel Sessions    ${cp}    ${lns-1}    2
    ${ours} =    L2TP Tunnel To    ${cp}    ${lns-1}
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    Should Be Equal    ${ours}[id]    ${ours-before}[id]    the second session opened another tunnel
    Should Be Equal As Integers    ${lns}[tunnel-id]    ${lns-before}[tunnel-id]
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-opened    1
    ${mac-1} =    Session Info Field    ${subscribers}    1    mac
    ${mac-2} =    Session Info Field    ${subscribers}    2    mac
    ${first} =    L2TP Subscriber By Calling Number    ${cp}    ${mac-1}
    ${second} =    L2TP Subscriber By Calling Number    ${cp}    ${mac-2}
    L2TP Subscriber Should Read    ${second}    tunnel    ${ours}[id]
    Should Not Be Equal As Integers    ${second}[local-session-id]    ${first}[local-session-id]    two calls share a session id
    Should Be True    int($second['call-serial-number']) > int($first['call-serial-number'])    serial ${second}[call-serial-number] after ${first}[call-serial-number]
    ${call-2} =    L2TP Session On LNS By Calling Number    ${subscribers}    ${mac-2}
    L2TP Subscriber Should Read    ${second}    local-session-id    ${call-2}[peer-session-id]
    L2TP Subscriber Should Read    ${second}    peer-session-id    ${call-2}[session-id]
    ${tunnels} =    Execute VPP Command    ${up1}    show bng_l2tp tunnels
    Should Match Regexp    ${tunnels}    id ${ours}[local-tunnel-id] to ${lns-1} port 1701 id ${ours}[peer-tunnel-id] vrf 0, 2 session\\(s\\)    ${tunnels}
    Wait For PPPoE Sessions In VPP    ${up1}    2
    Session Info Field Should Match    ${subscribers}    2    ipv4-address    ${lns-client-ip}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

The ICRQ And ICCN Carry The AVPs The LNS Reads Back
    [Documentation]    L2TP-76 to L2TP-80, L2TP-87 to L2TP-91, L2TP-141,
    ...    L2TP-143, L2TP-RAD-45 (rfc2661 4.4; ADR 0075 point 5, ADR
    ...    0077 point 4, ADR 0078 point 3): what blaster's LNS stored
    ...    from each call's ICRQ and ICCN is what the tunnel profile
    ...    and the session's evidence say: Called Number, Calling
    ...    Number and Sub-Address by their formats (the Sub-Address is
    ...    the remote id of the client's PADI, by "$remote-id$"), the
    ...    connect speeds from the profile (the client sends no line
    ...    rate), Proxy Authen Type 2 with the name and a response for
    ...    CHAP. The same values stand in the subscriber's l2tp block.
    ...    The PAP type is read in the tunnel authentication case,
    ...    where the tunnel's secret lets the password be sent. The
    ...    rfc5515 Access Line AVPs (blaster's peer-aci and peer-ari,
    ...    the subscriber's access-line, L2TP-AL-1, L2TP-AL-2,
    ...    L2TP-AL-15, L2TP-AL-16, L2TP-AL-25) are vbng #563's and are
    ...    not read here.
    Ensure Tunnelled Sessions    2
    FOR    ${id}    IN    1    2
        ${mac} =    Session Info Field    ${subscribers}    ${id}    mac
        ${ari} =    Session Info Field    ${subscribers}    ${id}    agent-remote-id
        ${call} =    L2TP Session On LNS By Calling Number    ${subscribers}    ${mac}
        Should Be Equal    ${call}[peer-called-number]    ${client-vlan}    session ${id}: ${call}
        Should Be Equal    ${call}[peer-sub-address]    ${ari}    session ${id}: ${call}
        Should Be Equal As Integers    ${call}[peer-tx-bps]    ${tx-speed}    session ${id}: ${call}
        Should Be Equal As Integers    ${call}[peer-rx-bps]    ${rx-speed}    session ${id}: ${call}
        Should Be Equal As Integers    ${call}[peer-proxy-auth-type]    2    session ${id}: ${call}
        Should Be Equal    ${call}[peer-proxy-auth-name]    user${id}    session ${id}: ${call}
        # blaster prints a stored response that is not PAP's as "0x...".
        Should Be Equal    ${call}[peer-proxy-auth-response]    0x...    session ${id} carried no Proxy Authen Response: ${call}
        ${sub} =    L2TP Subscriber By Calling Number    ${cp}    ${mac}
        L2TP Subscriber Should Read    ${sub}    called-number    ${client-vlan}
        L2TP Subscriber Should Read    ${sub}    sub-address    ${ari}
        L2TP Subscriber Should Read    ${sub}    tx-connect-speed    ${tx-speed}
        L2TP Subscriber Should Read    ${sub}    rx-connect-speed    ${rx-speed}
        L2TP Subscriber Should Read    ${sub}    proxy-lcp    SENT
        L2TP Subscriber Should Read    ${sub}    proxy-authentication    SENT
    END

A CSURQ From The LNS Is Acknowledged And No CSUN Follows
    [Documentation]    L2TP-33 (rfc2661 4.4.1): blaster's CSURQ is the
    ...    one message on the rig whose Message Type AVP has M clear
    ...    and whose type (28, rfc5515) this build does not know, so it
    ...    is the unknown message type that "may" be ignored: it is
    ...    acknowledged and nothing else follows. blaster's socket
    ...    shows neither, so the proof is the wire: every control
    ...    message the LAC sends in the window after the CSURQ is a
    ...    ZLB, at least one of them, and the LNS retransmits nothing.
    ...    The tunnel and both sessions stand afterwards with the
    ...    speeds they had. With rfc5515 read (vbng #563) the same
    ...    wire is L2TP-AL-8 and L2TP-AL-9: no session was sent with
    ...    Connect Speed Update Enable, so a CSURQ is answered for
    ...    none (ADR 0078 point 2).
    Ensure Tunnelled Sessions    2
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${calls} =    L2TP Sessions On LNS    ${subscribers}    ${lns}[tunnel-id]
    ${ids} =    Evaluate    '[' + ','.join(str(c['session-id']) for c in $calls) + ']'
    ${flapped} =    Sessions Flapped    ${subscribers}
    ${capture} =    Start LAC Control Capture    5
    LNS Requests Connect Speed Update    ${subscribers}    ${lns}[tunnel-id]    ${ids}
    ${lines} =    LAC Control Capture Lines    ${capture}
    Should Not Be Empty    ${lines}    the LAC sent no control message after the CSURQ: it was not acknowledged
    FOR    ${line}    IN    @{lines}
        Should Contain    ${line}    ZLB    the LAC answered the CSURQ with a message: ${line}
    END
    ${sent} =    L2TP Tunnel Counter On LNS    ${subscribers}    ${lns-1}    control-packets-tx
    Should Be True    ${sent} > ${lns}[control-packets-tx]    the LNS sent no CSURQ (control-packets-tx still ${sent})
    ${retry} =    L2TP Tunnel Counter On LNS    ${subscribers}    ${lns-1}    control-packets-tx-retry
    Should Be Equal As Integers    ${retry}    ${lns}[control-packets-tx-retry]    the LNS retransmitted its CSURQ
    L2TP Tunnel Sessions Should Be    ${cp}    ${lns-1}    2
    ${after} =    L2TP Sessions On LNS    ${subscribers}    ${lns}[tunnel-id]
    Length Should Be    ${after}    2    ${after}
    FOR    ${call}    IN    @{after}
        Should Be Equal As Integers    ${call}[peer-tx-bps]    ${tx-speed}    ${call}
        Should Be Equal As Integers    ${call}[peer-rx-bps]    ${rx-speed}    ${call}
    END
    Sessions Flapped Should Be    ${subscribers}    ${flapped}

The Subscriber's PADT Ends The L2TP Session With A CDN
    [Documentation]    L2TP-116, L2TP-172, L2TP-173, L2TP-RAD-48
    ...    (rfc2516 5.5, rfc2661 7.4.1; ADR 0071 point 5): the PADT is
    ...    the one frame of a handed-off session that returns to the
    ...    CP. It ends the session through the routine as a User
    ...    Request, Release sends the CDN, and the LNS drops that call
    ...    alone: the tunnel and the other session stand. The PADT is
    ...    sent bare (tests/lib/pppoe-padt.py), since blaster's own
    ...    stop starts with a Terminate-Request the LNS answers first.
    Ensure Tunnelled Sessions    2
    ${before} =    L2TP Counters    ${cp}
    ${ended} =    Sessions Ended With Cause    1
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${mac-1} =    Session Info Field    ${subscribers}    1    mac
    ${mac-2} =    Session Info Field    ${subscribers}    2    mac
    ${wire-id} =    PPPoE Wire Session Id Of    ${mac-1}
    Docker Exec Should Succeed    ${subscribers}    python3 /lib/pppoe-padt.py eth1 ${mac-1} ${virtual-mac} ${wire-id} ${client-vlan}
    Wait Until Keyword Succeeds    15s    1s
    ...    Sessions Ended With Cause Should Reach    1    ${${ended} + 1}
    Wait For L2TP Subscribers    ${cp}    1
    Wait For L2TP Sessions On LNS    ${subscribers}    1    tunnel_id=${lns}[tunnel-id]
    ${left} =    L2TP Session On LNS By Calling Number    ${subscribers}    ${mac-2}
    ${after} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    Should Be Equal As Integers    ${after}[tunnel-id]    ${lns}[tunnel-id]    the CDN took the tunnel with it
    L2TP Tunnel Sessions Should Be    ${cp}    ${lns-1}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    L2TP Counter Delta Should Reach    ${cp}    ${before}    calls-cleared    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-cleared    0
    Session State Should Be    ${subscribers}    2    Established

An LNS CDN Ends The PPPoE Session With A PADT And A Stop Carrying The Cause
    [Documentation]    L2TP-147, L2TP-172, L2TP-173, L2TP-RAD-47, row
    ...    R4 and the cause paragraph after the code tables (rfc2661
    ...    7.4.1; ADR 0071 point 5, reading 18): a CDN from the LNS
    ...    ends that call only, through the routine, with the PADT to
    ...    the client and no CDN in answer. The CDN is the one
    ...    blaster's LNS sends by itself: session 2 is stopped at
    ...    blaster, its client's Terminate-Request is bridged up the
    ...    tunnel and the LNS answers it with a CDN and no
    ...    Terminate-Ack, so what ends the client is our PADT, read on
    ...    its access port. That CDN's Result Code is 0, which is none
    ...    of 1, 3 and 7 and so reads Lost Service (3), "every other
    ...    code". AAA is LOCAL, so the Stop's cause is the CP's own
    ...    record of the ended session, its "pppoe session ended"
    ...    line; tests/47 reads Acct-Terminate-Cause. No CDN in answer
    ...    is the wire: every control message the LAC sends in the
    ...    window is a ZLB. The other session and the tunnel stand.
    ...    A CDN with chosen codes is not something this oracle can
    ...    send here (see the Comments); the codes are the Go tests':
    ...    TestEveryCellOfTheLacIncomingCallTable,
    ...    TestAReceivedResult2IsReadWithItsErrorCode and
    ...    TestACdnFromTheLnsEndsTheSessionAndIsNotAnswered
    ...    (L2TP-36 to L2TP-40), and the rfc3145 cause (L2TP-DC-2,
    ...    L2TP-DC-7 to L2TP-DC-10) is vbng #563's.
    Ensure Tunnelled Sessions    2
    ${before} =    L2TP Counters    ${cp}
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${mac-1} =    Session Info Field    ${subscribers}    1    mac
    ${mac-2} =    Session Info Field    ${subscribers}    2    mac
    ${far-end} =    Set Variable    "msg":"l2tp: session ended by the far end","key":"ac-lac/${mac-2}"
    ${stop} =    Set Variable    "msg":"pppoe session ended","key":"ac-lac/${mac-2}"
    ${read} =    Count Log Lines    ${cp}    ${far-end}    "cause":"TERMINATE_CAUSE_LOST_SERVICE","result_received":true,"result":0,
    ${ended} =    Count Log Lines    ${cp}    ${stop}    "cause":3,"reason"
    ${control} =    Start LAC Control Capture    6
    ${padt} =    Start Core Capture    ${subscribers}    padt    6
    ...    ether src ${virtual-mac} and ether dst ${mac-2}    interface=eth1
    Stop Session    ${subscribers}    2
    Wait Until Keyword Succeeds    15s    1s
    ...    Log Count With Should Be    ${far-end}    "cause":"TERMINATE_CAUSE_LOST_SERVICE","result_received":true,"result":0,    ${${read} + 1}
    Wait Until Keyword Succeeds    15s    1s
    ...    Log Count With Should Be    ${stop}    "cause":3,"reason"    ${${ended} + 1}
    # Inside the client's echo budget (2 s, 5 misses), and the LNS
    # sent it no Terminate-Ack: the PADT ended it.
    Wait Until Keyword Succeeds    6s    1s
    ...    Session State Should Be    ${subscribers}    2    Terminated
    ${frames} =    Core Capture Lines    ${padt}    padt
    ${padts} =    Evaluate    [f for f in $frames if 'PADT' in f]
    Length Should Be    ${padts}    1    PADTs from ${virtual-mac} to ${mac-2}: ${frames}
    # rfc2809 4.1.2.2 (L2TP-RAD-39): one LCP Terminate-Request from the
    # LAC ahead of the PADT, since the call ended at the far end.
    ${terms} =    Evaluate    [f for f in $frames if 'Term-Request' in f]
    Length Should Be    ${terms}    1    Terminate-Requests from ${virtual-mac} to ${mac-2}: ${frames}
    Should Be True    $frames.index($terms[0]) < $frames.index($padts[0])    the Terminate-Request is not ahead of the PADT: ${frames}
    # Reading 18: the CDN is acknowledged and not answered.
    ${lines} =    LAC Control Capture Lines    ${control}
    Should Not Be Empty    ${lines}    the LAC sent no control message in the window: the CDN was not acknowledged
    FOR    ${line}    IN    @{lines}
        Should Contain    ${line}    ZLB    the LAC answered the CDN with a message: ${line}
    END
    # Gone from our state and from the member; the rest stands.
    Wait For L2TP Subscribers    ${cp}    1
    ${left} =    L2TP Subscriber By Calling Number    ${cp}    ${mac-1}
    Wait For L2TP Tunnel Sessions    ${cp}    ${lns-1}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${held} =    Execute VPP Command    ${up1}    show bng_l2tp sessions
    Should Match Regexp    ${held}    (?m)^\\s*1 session\\(s\\)    the member holds: ${held}
    L2TP Sessions On LNS Should Be    ${subscribers}    1    ${lns}[tunnel-id]
    ${after} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    Should Be Equal As Integers    ${after}[tunnel-id]    ${lns}[tunnel-id]    the CDN took the tunnel with it
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-cleared    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-cleared    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    peers-marked-dead    0
    Session State Should Be    ${subscribers}    1    Established

An LNS StopCCN Ends Every PPPoE Session With A PADT And A Stop Carrying The Cause
    [Documentation]    L2TP-118, L2TP-137, L2TP-160, L2TP-RAD-39,
    ...    L2TP-RAD-40, row R2 (rfc2661 6.4 and 7.2.1; ADR 0076 point
    ...    11): a StopCCN on an established tunnel, here with result 2
    ...    and error 4, ends every session on it through the routine
    ...    with no CDN per session, each with a PADT to its client and
    ...    Lost Service (3) as its cause, which is what any StopCCN
    ...    reads as. An established tunnel that is stopped puts its
    ...    peer in no dead time. The cause is read as in the CDN case.
    Ensure Tunnelled Sessions    2
    ${before} =    L2TP Counters    ${cp}
    ${service} =    Sessions Ended With Cause    3
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    LNS Terminates Tunnel    ${subscribers}    ${lns}[tunnel-id]    result-code 2 error-code 4 error-message lab-stop
    Wait Until Keyword Succeeds    15s    1s
    ...    Sessions Ended With Cause Should Reach    3    ${${service} + 2}
    FOR    ${id}    IN    1    2
        Wait Until Keyword Succeeds    6s    1s
        ...    Session State Should Be    ${subscribers}    ${id}    Terminated
    END
    Wait For L2TP Subscribers    ${cp}    0
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait For No Established L2TP Tunnels    ${cp}    ${lns-1}
    L2TP Counter Delta Should Reach    ${cp}    ${before}    tunnels-cleared    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    peers-marked-dead    0
    L2TP Peer Should Not Be Dead    ${cp}    ${lns-1}
    ${held} =    Execute VPP Command    ${up1}    show bng_l2tp sessions
    Should Match Regexp    ${held}    (?m)^\\s*0 session\\(s\\)    the member still holds a session: ${held}

Loss On The Control Channel Is Recovered And The Retry Counters Move
    [Documentation]    L2TP-1, L2TP-120, L2TP-121, L2TP-125, L2TP-126,
    ...    L2TP-131, L2TP-193, L2TP-194 (rfc2661 5.8 and Appendix A):
    ...    with one session up, everything the LNS sends is dropped on
    ...    its own interface (netem on blaster's core port, which its
    ...    config sends through the qdisc) and a second session is
    ...    started. Our ICRQ is retransmitted at 1 s and then 2 s with
    ...    its Ns, and the LNS, which hears each one, counts them as
    ...    duplicates while its own ICRP is retried into the loss. The
    ...    loss lifted, the next retransmission is answered and the
    ...    call completes on the same tunnel: nothing was exhausted,
    ...    no peer is dead and the first session never noticed. The
    ...    window and the backoff themselves are the Go tests'.
    Fresh BNG Blaster
    Start Session    ${subscribers}    1
    Wait Until Keyword Succeeds    45s    1s    Tunnelled Sessions Should Be    1
    ${before} =    L2TP Counters    ${cp}
    ${ours} =    L2TP Tunnel To    ${cp}    ${lns-1}
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    ${retx} =    L2TP Tunnel Counter    ${ours}    retransmissions
    ${flapped} =    Sessions Flapped    ${subscribers}
    Netns Exec Should Succeed    ${subscribers}    tc qdisc add dev eth2 root netem loss 100%
    Start Session    ${subscribers}    2
    Wait Until Keyword Succeeds    12s    0.5s
    ...    L2TP Tunnel Counter To Should Reach    ${cp}    ${lns-1}    retransmissions    ${${retx} + 2}
    Netns Exec Should Succeed    ${subscribers}    tc qdisc del dev eth2 root
    Wait For Sessions Established    ${subscribers}    2    30s
    Wait For L2TP Tunnel Sessions    ${cp}    ${lns-1}    2
    ${ours-after} =    L2TP Tunnel To    ${cp}    ${lns-1}
    Should Be Equal    ${ours-after}[id]    ${ours}[id]    the tunnel did not survive the loss
    L2TP Counter Delta Should Reach    ${cp}    ${before}    retransmissions    2
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    peers-marked-dead    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    0
    ${lns-after} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    Should Be Equal As Integers    ${lns-after}[tunnel-id]    ${lns}[tunnel-id]
    Should Be True    ${lns-after}[control-packets-rx-dup] >= ${lns}[control-packets-rx-dup] + 2    the LNS saw ${lns-after}[control-packets-rx-dup] duplicates (was ${lns}[control-packets-rx-dup])
    Should Be True    ${lns-after}[control-packets-tx-retry] > ${lns}[control-packets-tx-retry]    the LNS retried nothing into the loss
    L2TP Sessions On LNS Should Be    ${subscribers}    2    ${lns}[tunnel-id]
    Session State Should Be    ${subscribers}    1    Established
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    [Teardown]    Lift The Loss

A Tunnel With A Secret Authenticates Both Ways
    [Documentation]    L2TP-62, L2TP-63, L2TP-98, L2TP-99 (rfc2661
    ...    5.1.1; ADR 0075 point 7): lns-2's set entry holds the
    ...    secret blaster's l2tp-server holds. blaster refuses an SCCRQ
    ...    without a Challenge when it has a secret and checks the
    ...    response in our SCCCN, so its tunnel reaching Established is
    ...    our Challenge sent and our response right; our tunnel reads
    ...    authenticated because its response to our Challenge was
    ...    right. The client is PAP: with a secret on the tunnel the
    ...    password travels hidden (avp-hiding PROXY_AUTHENTICATION,
    ...    rfc2661 4.3), and blaster showing it in clear is the hiding
    ...    undone with the same secret (Proxy Authen Type 3, L2TP-87).
    ...    A wrong response refusing the tunnel is the Go tests':
    ...    blaster has no way to hold a secret and answer wrongly.
    Quiet The Lab
    ${before} =    L2TP Counters    ${cp}
    Start BNG Blaster In Background    ${subscribers}    /config/config-auth.json
    Wait For Sessions Established    ${subscribers}    1
    ${lns} =    Wait For L2TP Tunnel On LNS    ${subscribers}    ${lns-2}
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-2}
    Should Be Equal    ${lns}[secret]    lab-secret
    Should Be Equal    ${lns}[peer-name]    ${host-name}
    L2TP Tunnel Should Read    ${ours}    peer-host-name    lns-2
    Should Be True    $ours.get('authenticated', False)    the tunnel to ${lns-2} does not read authenticated: ${ours}
    L2TP Counter Delta Should Be    ${cp}    ${before}    authentication-failures    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    1
    Wait For L2TP Sessions On LNS    ${subscribers}    1    tunnel_id=${lns}[tunnel-id]
    ${mac} =    Session Info Field    ${subscribers}    1    mac
    ${call} =    L2TP Session On LNS By Calling Number    ${subscribers}    ${mac}
    Should Be Equal As Integers    ${call}[peer-proxy-auth-type]    3    ${call}
    Should Be Equal    ${call}[peer-proxy-auth-name]    user1    ${call}
    Should Be Equal    ${call}[peer-proxy-auth-response]    test    the hidden password did not come out as sent: ${call}
    Should Be Equal    ${call}[peer-called-number]    100.8    ${call}
    ${sub} =    L2TP Subscriber By Calling Number    ${cp}    ${mac}
    L2TP Subscriber Should Read    ${sub}    proxy-authentication    SENT
    Session Info Field Should Match    ${subscribers}    1    ipv4-address    ${lns-client-ip}
    LNS Data Moves Both Ways And The Session Holds    ${lns-2}

A Dead LNS Is Marked Dead And The Next Of The Set Is Tried
    [Documentation]    L2TP-127, L2TP-RAD-39, L2TP-RAD-40 (rfc2661 5.8;
    ...    ADR 0076 points 1, 5, 6 and 8): ac-dead's set names an
    ...    address nothing answers at preference 1 and lns-3 at 2. The
    ...    SCCRQ to the first is retransmitted
    ...    max-retransmissions-not-established times (2 in this
    ...    suite's profile: 1 s, 2 s, and given up 4 s later), the
    ...    address enters its dead time, shown under dead-peers with
    ...    its reason and the seconds left, and the session moves to
    ...    lns-3 and comes up there. The wait is seven seconds by
    ...    design. On a lab that just ran this case the address may
    ...    still be dead from that run; the case waits it out first.
    Fresh BNG Blaster    /config/config-dead.json
    Wait For L2TP Peer Not Dead    ${cp}    ${lns-silent}    ${${dead-time} + 15}s
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1    45s
    ${dead} =    L2TP Dead Peer    ${cp}    ${lns-silent}
    Should Be Equal    ${dead}[reason]    RETRANSMISSION_EXHAUSTED    ${dead}
    Should Be True    0 < int($dead['seconds-left']) <= ${dead-time}    ${dead}
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    peers-marked-dead    1
    L2TP Counter Delta Should Reach    ${cp}    ${before}    retransmissions    2
    No Established L2TP Tunnels    ${cp}    ${lns-silent}
    ${ours} =    L2TP Tunnel To    ${cp}    ${lns-3}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-3}
    Should Be Equal    ${lns}[peer-name]    ${host-name}
    L2TP Sessions On LNS Should Be    ${subscribers}    1    ${lns}[tunnel-id]
    L2TP Peer Should Not Be Dead    ${cp}    ${lns-3}
    Session Info Field Should Match    ${subscribers}    1    ipv4-address    ${lns-client-ip}

A Dead LNS Is Skipped For The Next Of The Set
    [Documentation]    L2TP-RAD-39, L2TP-RAD-40 (ADR 0076 points 6 and
    ...    7): while the address is in its dead time a second session
    ...    of the same set is not held up by it. It goes to lns-3 at
    ...    once: nothing is retransmitted, nothing exhausted, no peer
    ...    marked, no tunnel opened, and the dead peer is still listed
    ...    when the session is up. The dead peer is the one the case
    ...    before made (the dead time is ${dead-time} s); run alone on
    ...    a lab where it has run out, this case says so.
    ${dead} =    L2TP Dead Peer    ${cp}    ${lns-silent}
    L2TP Tunnel Sessions Should Be    ${cp}    ${lns-3}    1
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    2    6s
    ${still} =    L2TP Dead Peer    ${cp}    ${lns-silent}
    Should Be True    int($still['seconds-left']) <= int($dead['seconds-left'])    the dead time was started again: ${dead} then ${still}
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    peers-marked-dead    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-opened    1
    Wait For L2TP Tunnel Sessions    ${cp}    ${lns-3}    2
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-3}
    L2TP Sessions On LNS Should Be    ${subscribers}    2    ${lns}[tunnel-id]

Each Data Header Shape From The LNS Is Decapsulated
    [Documentation]    L2TP-4 to L2TP-6, L2TP-8 to L2TP-10, L2TP-12,
    ...    L2TP-17, L2TP-TR-20 (rfc2661 3.1; ADR 0079 points 1 and 4):
    ...    blaster's l2tp-server sends its data with the Length bit and
    ...    field (data-length), with the Offset bit and an offset of 0
    ...    (data-offset; no oracle sends a pad above zero) and with the
    ...    Priority bit on its PPP control frames
    ...    (data-control-priority), one configuration each; the plain
    ...    six octet header is every other case's. Under each, the
    ...    client's IPCP opens against the LNS and its echoes are
    ...    answered across three intervals, which is every frame the
    ...    LNS sent parsed by its bits and bridged, and bng-l2tp-input4
    ...    counts frames bridged and none truncated, of a bad length,
    ...    without a PPP protocol field or for no session. blaster does
    ...    not show the bits it set, so the shape is read on the wire
    ...    as it arrives at the UP: every data message of the LNS in
    ...    the echo window carries the bit of its configuration.
    FOR    ${shape}    ${bit}    IN
    ...    data-length    L
    ...    data-offset    O
    ...    data-priority    P
        Quiet The Lab
        ${bridged} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    bridged
        ${errors} =    L2TP Input Errors
        Start BNG Blaster In Background    ${subscribers}    /config/config-${shape}.json
        Wait For Sessions Established    ${subscribers}    1
        Wait For L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
        Session Info Field Should Match    ${subscribers}    1    ipcp-state    Opened
        Session Info Field Should Match    ${subscribers}    1    ipv4-address    ${lns-client-ip}
        Wait Until Keyword Succeeds    20s    1s
        ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    bridged    ${bridged}
        ${capture} =    Start LNS Data Capture    ${lns-1}    5
        LNS Data Moves Both Ways And The Session Holds    ${lns-1}
        ${lines} =    Core Capture Lines    ${capture}    data
        Should Not Be Empty    ${lines}    no data message of the LNS reached the UP in the echo window
        FOR    ${line}    IN    @{lines}
            Should Contain    ${line}    l2tp:[${bit}]    a data message under ${shape} without its bit: ${line}
        END
        ${errors-after} =    L2TP Input Errors
        Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames under ${shape}
    END

*** Keywords ***
Deploy L2TP LAC Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy L2TP LAC Lab
    Run Keyword And Ignore Error    Lift The Loss
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    45-l2tp-lac    ${cover-nodes}

BNG Blaster Should Be Gone
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    Should Not Be Equal As Integers    ${rc}    0    bngblaster is still running (pid ${out})

Quiet The Lab
    [Documentation]    The state every case can start from, whatever
    ...    ran before it: no blaster (a running one is stopped cleanly,
    ...    which ends its sessions), no PPPoE session on the member and
    ...    no established tunnel, the last one closed empty (no
    ...    idle-timeout in the profile) or by blaster's own StopCCN.
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    IF    ${rc} == 0
        Stop BNG Blaster    ${subscribers}
        Wait Until Keyword Succeeds    30s    1s    BNG Blaster Should Be Gone
    END
    Wait For PPPoE Sessions Gone From VPP    ${up1}    45s
    Wait For No Established L2TP Tunnels    ${cp}

Fresh BNG Blaster
    [Documentation]    A new blaster on a quiet lab. config.json and
    ...    config-dead.json start no session by themselves
    ...    (sessions.autostart false): the case starts each with Start
    ...    Session when it wants it.
    [Arguments]    ${config}=/config/config.json
    Quiet The Lab
    Start BNG Blaster In Background    ${subscribers}    ${config}

Tunnelled Sessions Should Be
    [Documentation]    blaster runs with that many sessions established
    ...    on ac-lac, each a call on the one tunnel to lns-1, at both
    ...    ends.
    [Arguments]    ${count}
    Sessions Established Should Be    ${subscribers}    ${count}
    ${lns} =    L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    L2TP Sessions On LNS Should Be    ${subscribers}    ${count}    ${lns}[tunnel-id]
    L2TP Tunnel Sessions Should Be    ${cp}    ${lns-1}    ${count}

Ensure Tunnelled Sessions
    [Documentation]    The state a case needs, made by the case: left
    ...    alone when the case before left exactly it, built on a fresh
    ...    blaster otherwise, so a case runs alone on a standing lab.
    [Arguments]    ${count}
    ${ready} =    Run Keyword And Return Status    Tunnelled Sessions Should Be    ${count}
    IF    ${ready}    RETURN
    Fresh BNG Blaster
    FOR    ${id}    IN RANGE    1    ${count} + 1
        Start Session    ${subscribers}    ${id}
    END
    Wait Until Keyword Succeeds    45s    1s    Tunnelled Sessions Should Be    ${count}

LNS Data Moves Both Ways And The Session Holds
    [Documentation]    Across three of the client's echo intervals (2 s
    ...    each) the LNS's tunnel at the address counts data received
    ...    and data sent, the Echo-Requests the LAC bridged up and the
    ...    Echo-Replies it bridged down, and the client, which would
    ...    drop the link after five unanswered echoes, has not flapped.
    [Arguments]    ${server_address}
    ${before} =    L2TP Tunnel On LNS    ${subscribers}    ${server_address}
    ${flapped} =    Sessions Flapped    ${subscribers}
    Sleep    6s    three echo intervals
    ${after} =    L2TP Tunnel On LNS    ${subscribers}    ${server_address}
    Should Be True    ${after}[data-packets-rx] > ${before}[data-packets-rx]    nothing reached the LNS through the tunnel in 6 s (still ${after}[data-packets-rx])
    Should Be True    ${after}[data-packets-tx] > ${before}[data-packets-tx]    the LNS sent nothing into the tunnel in 6 s (still ${after}[data-packets-tx])
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Session State Should Be    ${subscribers}    1    Established

Sessions Ended With Cause
    [Documentation]    How many handed-off or installed PPPoE sessions
    ...    the CP has ended with the terminate cause, by its number
    ...    (journal TerminateCause, the Acct-Terminate-Cause values: 1
    ...    User Request, 2 Lost Carrier, 3 Lost Service, 6 Admin
    ...    Reset): the cause a LOCAL session's ending records, read as
    ...    tests/06 to 10 read it. The comma keeps 1 from matching 10
    ...    and 17.
    [Arguments]    ${cause}
    ${n} =    Count Log Lines    ${cp}    "msg":"pppoe session ended"    "cause":${cause},"reason"
    RETURN    ${n}

Log Count With Should Be
    [Documentation]    The CP has logged exactly that many lines with
    ...    both strings: a count taken before an action plus what the
    ...    action is to add.
    [Arguments]    ${pattern}    ${also}    ${expected}
    ${n} =    Count Log Lines    ${cp}    ${pattern}    ${also}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} lines with ${pattern} and ${also}, want ${expected}

Sessions Ended With Cause Should Reach
    [Arguments]    ${cause}    ${floor}
    ${n} =    Sessions Ended With Cause    ${cause}
    Should Be True    ${n} >= ${floor}    ${n} sessions ended with cause ${cause}, want ${floor}

PPPoE Wire Session Id Of
    [Documentation]    The PPPoE SESSION_ID bng_pppoe holds for a
    ...    client MAC, from its listing ("] id N client <mac>").
    [Arguments]    ${mac}
    ${out} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    ${id} =    Get Regexp Matches    ${out}    (?i)\\] id (\\d+) client ${mac}    1
    Should Not Be Empty    ${id}    no session of ${mac} on ${up1}: ${out}
    RETURN    ${id}[0]

L2TP Input Errors
    [Documentation]    The counts of the reasons bng-l2tp-input4 drops
    ...    a data message for when its header or its PPP frame does
    ...    not parse, or its session is unknown, by reason.
    ${counts} =    Create Dictionary
    FOR    ${reason}    IN    truncated    bad_version    bad_length    ppp_short    no_session    no_bridge
        ${n} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    ${reason}
        Set To Dictionary    ${counts}    ${reason}=${n}
    END
    RETURN    ${counts}

Start LAC Control Capture
    [Documentation]    tcpdump in blaster's namespace on its core
    ...    port, for the seconds given, of the L2TP control messages
    ...    the LAC sends from the group's local address: UDP 1701 with
    ...    the T bit of the first header octet set (rfc2661 3.1). The
    ...    receive side of the veth, since neither end's packet socket
    ...    is sure to show a capture what it sent.
    [Arguments]    ${seconds}
    ${handle} =    Start Core Capture    ${subscribers}    control    ${seconds}
    ...    src host ${local} and udp port 1701 and udp[8] & 0x80 !\= 0
    RETURN    ${handle}

LAC Control Capture Lines
    [Documentation]    Waits the capture out and returns its lines,
    ...    one per control message; tcpdump prints a message with no
    ...    AVP as "ZLB".
    [Arguments]    ${handle}
    ${lines} =    Core Capture Lines    ${handle}    control
    RETURN    ${lines}

Start LNS Data Capture
    [Documentation]    tcpdump in the UP's namespace on its core port,
    ...    for the seconds given, of the L2TP data messages the LNS
    ...    sends: UDP 1701 with the T bit clear. tcpdump prints the
    ...    header bits each one carries ("l2tp:[L]", "[O]", "[P]",
    ...    "[]" for the plain header).
    [Arguments]    ${server_address}    ${seconds}
    ${handle} =    Start Core Capture    ${up1}    data    ${seconds}
    ...    src host ${server_address} and udp port 1701 and udp[8] & 0x80 \=\= 0
    RETURN    ${handle}

Start Core Capture
    [Documentation]    tcpdump of a filter in a container's namespace,
    ...    on eth2 (the core link's port at both ends) unless another
    ...    interface is named, for the seconds given, into
    ...    ${TEST_LOG_DIR}/45-l2tp-lac-<name>.txt, with the link
    ...    header printed. The receive side of the veth only.
    [Arguments]    ${container}    ${name}    ${seconds}    ${filter}    ${interface}=eth2
    ${file} =    Set Variable    ${TEST_LOG_DIR}/45-l2tp-lac-${name}.txt
    Create Directory    ${TEST_LOG_DIR}
    Remove File    ${file}
    Remove File    ${file}.err
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${container}
    ${handle} =    Start Process    sudo    nsenter    -t    ${pid}    -n    timeout    -s    INT    ${seconds}
    ...    tcpdump    -i    ${interface}    -l    -nn    -e    -Q    in    ${filter}
    ...    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}

Core Capture Lines
    [Documentation]    Waits a capture out and returns its lines, one
    ...    per packet (tcpdump ends its output with an empty line).
    [Arguments]    ${handle}    ${name}
    Wait For Process    ${handle}    timeout=30s
    ${out} =    Get File    ${TEST_LOG_DIR}/45-l2tp-lac-${name}.txt
    ${lines} =    Evaluate    [l for l in $out.splitlines() if l.strip()]
    RETURN    ${lines}

Lift The Loss
    [Documentation]    Removes the netem qdisc from blaster's core
    ...    port; one that is not there is not an error.
    Netns Exec    ${subscribers}    tc qdisc del dev eth2 root
