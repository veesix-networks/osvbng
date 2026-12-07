# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The RADIUS tunnel attributes on the LAC (vbng #562, ADR 0074;
design/l2tp.md "The RADIUS provider's changes" and "Ledger mapping"):
FreeRADIUS 3.2.7 answers each subscriber with the rfc2868 sets its case
reads, and the LAC hands the session to the LNS the sets name.
tests/45-l2tp-lac's shape: one bngblaster is the PPPoE client and four
l2tp-servers (lns-1 to lns-4), the circuit ac-lac has a LAC binding
with no set of its own, so every tunnel comes from the Accept.

blaster's session N authenticates as userN, and each user of
config/freeradius/authorize is one case's Accept. Every case starts a
fresh blaster and its one session, and reads counters as deltas, so
the suite runs on a standing lab and a case runs alone (ADR 0063).

What the oracles cannot show, and what proves it instead:

- blaster's client stays unbound behind a LAC (tests/45's Comments),
  so a session is proven on blaster's session state and on the tunnel
  and call at both ends, not on traffic.
- An LNS's Access-Request with its tunnel (ADR 0074 point 9) is
  tests/46's shape and the Go tests'
  (TestLnsAccessRequestCarriesOneTunnelSetWithTagZero,
  TestAnLnsSessionsAaaHintsAreItsTunnelWithoutThePrivateNames).
- blaster's LNS reads the Private Group ID AVP as a 32-bit integer
  and answers an ICCN whose AVP is another length with a CDN, "decode
  error" (bbl_l2tp_avp.c; rfc2661 4.4.4 makes it a string of any
  length). user8's is four octets for that reason alone.
- The Interim's attributes are the Start's and the Stop's encoder
  (TestAccountingRecordsCarryTheTunnelAttributesWhenHeld); the lab
  case waits the floor of 60 s and is slow.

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

Suite Setup         Deploy L2TP RADIUS Lab
Suite Teardown      Destroy L2TP RADIUS Lab

*** Variables ***
${lab-name}         osvbng-l2tp-radius
${lab-file}         ${CURDIR}/47-l2tp-radius.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${logical-up}       up-lab-1
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${RADIUS_ROOT}      /subscriber-management/aaa/radius
# The group's local address, every tunnel's source (ADR 0069 point 3).
${local}            192.0.2.1
${lns-1}            10.100.0.10
${lns-2}            10.100.0.11
${lns-3}            10.100.0.12
${lns-4}            10.100.0.13
${lns-silent}       10.100.0.99
${host-name}        osvbng-lac
${dead-time}        30

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    ${logical-up}

The Member Holds The Group's Local Address
    Wait Until Keyword Succeeds    30s    1s
    ...    Member Should Own Local Address    ${up1}    srg-1    ${local}

The Tunnel Set From The Accept Is Tried In Preference Order
    [Documentation]    L2TP-RAD-2, L2TP-RAD-17, L2TP-RAD-32, L2TP-RAD-51
    ...    (rfc2868 3.8; ADR 0074 point 5, ADR 0076 point 1): user1's
    ...    Accept lists lns-3 at preference 20 first and lns-1 at 10
    ...    second. The session goes to lns-1, the lower value, and no
    ...    tunnel opens to lns-3. The session the LNS terminates has no
    ...    address here.
    Fresh BNG Blaster
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1    45s
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-1}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    No Established L2TP Tunnels    ${cp}    ${lns-3}
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    1

Two Tags In One Accept Are Two Tunnel Sets
    [Documentation]    L2TP-RAD-1, L2TP-RAD-8 (rfc2868 3; ADR 0074 point
    ...    2): user2's Accept holds Tag 1, an address nothing answers at
    ...    preference 1, and Tag 2, lns-3 at preference 2. The two Tags
    ...    are two alternatives: the first is tried until its
    ...    retransmissions run out (seven seconds by the profile) and the
    ...    session comes up on the second. A lab that ran this case less
    ...    than the dead time ago skips the first at once, which proves
    ...    the same two sets.
    Fresh BNG Blaster
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    1    45s
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-3}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    ${dead} =    L2TP Dead Peer    ${cp}    ${lns-silent}
    Should Be Equal    ${dead}[reason]    RETRANSMISSION_EXHAUSTED    ${dead}

An Unusable Set Is Dropped And Counted
    [Documentation]    L2TP-RAD-3, L2TP-RAD-6, L2TP-RAD-9 (rfc2868 3.4;
    ...    ADR 0074 point 3): user3's preferred set names its endpoint
    ...    by an FQDN, the recorded gap. The provider drops that set by
    ...    its reason in the radius drops list and the session goes to
    ...    the usable set, lns-1, with nothing tried towards a name.
    Fresh BNG Blaster
    ${before} =    Drop Count    ${cp}    ${RADIUS_ROOT}    tunnel set dropped, tunnel-server-endpoint is not an address
    Start Session    ${subscribers}    3
    Wait For Sessions Established    ${subscribers}    1    45s
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-1}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    ${after} =    Drop Count    ${cp}    ${RADIUS_ROOT}    tunnel set dropped, tunnel-server-endpoint is not an address
    Should Be Equal As Integers    ${after}    ${${before} + 1}

An Accept With No Usable Set Is A Reject
    [Documentation]    L2TP-RAD-4, L2TP-RAD-38 (rfc2868 3.1; ADR 0074
    ...    point 4): user4's Accept asks for a tunnel and names no
    ...    endpoint. The provider treats it as a reject: the client's
    ...    authentication fails as for an Access-Reject, no session is
    ...    installed and no tunnel opens.
    Fresh BNG Blaster
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    4
    Wait For Log Line    ${cp}    "msg":"radius accept treated as a reject"    30s    "username":"user4"
    Log Line Present    ${cp}    "msg":"radius accept treated as a reject"    no usable tunnel set
    Sleep    3s    the client's next attempt is refused the same way
    Sessions Established Should Be    ${subscribers}    0
    No Established L2TP Tunnels    ${cp}
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    0

Tunnel-Password Authenticates The Tunnel
    [Documentation]    L2TP-RAD-11, L2TP-RAD-12, L2TP-RAD-21, L2TP-100
    ...    (rfc2868 3.5; ADR 0074 points 1 and 6): user5's set names lns-2,
    ...    whose l2tp-server holds a secret, and carries it hidden as
    ...    Tunnel-Password with the Request Authenticator of the
    ...    Access-Request. blaster refuses an SCCRQ without a Challenge
    ...    and checks our response, so its tunnel reaching Established
    ...    is the password decoded right; ours reads authenticated.
    Fresh BNG Blaster
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    5
    Wait For Sessions Established    ${subscribers}    1    45s
    ${lns} =    Wait For L2TP Tunnel On LNS    ${subscribers}    ${lns-2}
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-2}
    Should Be True    $ours.get('authenticated', False)    the tunnel to ${lns-2} does not read authenticated: ${ours}
    L2TP Counter Delta Should Be    ${cp}    ${before}    authentication-failures    0
    ${state} =    State Container    ${cp}    ${L2TP_ROOT}/tunnels
    Should Not Contain    ${state}    lab-secret    the tunnel's secret is in the state tree

Tunnel-Client-Auth-ID Is The Host Name Of The SCCRQ
    [Documentation]    L2TP-55, L2TP-RAD-18 (rfc2868 3.9; ADR 0074 point
    ...    7): user6's set names Tunnel-Client-Auth-ID, which replaces the
    ...    profile's host-name in the SCCRQ of the tunnel: lns-1 reads it
    ...    as our name and our tunnel shows it as its own.
    Fresh BNG Blaster
    Start Session    ${subscribers}    6
    Wait For Sessions Established    ${subscribers}    1    45s
    ${lns} =    Wait For L2TP Tunnel On LNS    ${subscribers}    ${lns-1}
    Should Be Equal    ${lns}[peer-name]    wholesale-lac
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-1}
    L2TP Tunnel Should Read    ${ours}    local-host-name    wholesale-lac

A Tunnel-Server-Auth-ID Mismatch Is A Failed Tunnel Authentication
    [Documentation]    L2TP-157, L2TP-162, L2TP-RAD-19 (rfc2661 7.2.1;
    ...    rfc2868 3.10; ADR 0074 point 7, ADR 0076 point 6): user7's
    ...    preferred set names lns-4 with a Tunnel-Server-Auth-ID lns-4
    ...    does not send. Its SCCRP fails the tunnel's authentication,
    ...    answered with a StopCCN; lns-4 enters its dead time for it and
    ...    the session goes to its second set, lns-3.
    Fresh BNG Blaster
    Wait For L2TP Peer Not Dead    ${cp}    ${lns-4}    ${${dead-time} + 15}s
    ${before} =    L2TP Counters    ${cp}
    Start Session    ${subscribers}    7
    Wait For Sessions Established    ${subscribers}    1    45s
    ${ours} =    Wait For L2TP Tunnel To    ${cp}    ${lns-3}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    No Established L2TP Tunnels    ${cp}    ${lns-4}
    ${dead} =    L2TP Dead Peer    ${cp}    ${lns-4}
    Should Be Equal    ${dead}[reason]    AUTHENTICATION_FAILED    ${dead}
    L2TP Counter Delta Should Be    ${cp}    ${before}    authentication-failures    1

The Accounting Start And Stop Carry The Tunnel Attributes
    [Documentation]    L2TP-69, L2TP-82, L2TP-RAD-7, L2TP-RAD-13,
    ...    L2TP-RAD-14, L2TP-RAD-20, L2TP-RAD-22, L2TP-RAD-29,
    ...    L2TP-RAD-31, L2TP-RAD-51 (rfc2867 2, 4.1, 5; ADR 0074 point
    ...    10): user8's Start and Stop carry the tunnel once each, Tag
    ...    0: L2TP over IPv4, our local address as the client endpoint
    ...    and lns-1 as the server's, the Call Serial Number as
    ...    Acct-Tunnel-Connection, the set's Assignment-ID and Private
    ...    Group ID, both Host Names; never Tunnel-Password or
    ...    Tunnel-Preference. The Accept's Framed-IP-Address is ignored:
    ...    no record carries it.
    Fresh BNG Blaster
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    Start Session    ${subscribers}    8
    Wait For Sessions Established    ${subscribers}    1    45s
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Start    ${starts}
    Last Record Should Carry The Tunnel    Start
    ${stops} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Stop
    Quiet The Lab
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Stop    ${stops}
    Last Record Should Carry The Tunnel    Stop
    ${framed} =    Radius Detail Count    ${freeradius}    10.9.9.9
    Should Be Equal As Integers    ${framed}    0    the ignored Framed-IP-Address reached a record

Tunnel-Link Records Are Sent Only With The Leaf
    [Documentation]    L2TP-RAD-26, L2TP-RAD-27 (rfc2867 3.4, 3.5; ADR
    ...    0074 point 10): with the policy's tunnel-link-records at its
    ...    default a session's Start and Stop go out with no Tunnel-Link
    ...    record. Set true, user8's session sends a Tunnel-Link-Start
    ...    beside its Start and a Tunnel-Link-Stop beside its Stop, each
    ...    with the tunnel attributes. The leaf is deleted at the end,
    ...    back to its default. Counts are deltas: the detail file
    ...    outlives a run on a standing lab.
    ${starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Start
    ${stops} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Stop
    ${link-starts} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Tunnel-Link-Start
    ${link-stops} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Tunnel-Link-Stop
    Fresh BNG Blaster
    Start Session    ${subscribers}    8
    Wait For Sessions Established    ${subscribers}    1    45s
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Start    ${starts}
    Quiet The Lab
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Stop    ${stops}
    ${n} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Tunnel-Link
    Should Be Equal As Integers    ${n}    ${${link-starts} + ${link-stops}}    a Tunnel-Link record was sent with the leaf at its default
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config-link.json
    Fresh BNG Blaster
    Start Session    ${subscribers}    8
    Wait For Sessions Established    ${subscribers}    1    45s
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Tunnel-Link-Start    ${link-starts}
    Last Record Should Carry The Tunnel    Tunnel-Link-Start
    Quiet The Lab
    Wait Until Keyword Succeeds    30s    1s    Detail Count Should Exceed    Acct-Status-Type = Tunnel-Link-Stop    ${link-stops}
    Last Record Should Carry The Tunnel    Tunnel-Link-Stop
    [Teardown]    Delete CP Config Should Succeed    ${cp}    /subscriber-management/aaa/policies/policy[name=radius]/radius/config/tunnel-link-records

The Interim Carries The Tunnel Attributes
    [Documentation]    L2TP-RAD-7, L2TP-RAD-22 (rfc2867 4.1; ADR 0074
    ...    point 10): user8's Accept sets the interim interval at the
    ...    floor of rfc2869 5.16, 60 s; the first Interim-Update carries
    ...    the tunnel as the Start does.
    [Tags]    slow
    Fresh BNG Blaster
    ${interims} =    Radius Detail Count    ${freeradius}    Acct-Status-Type = Interim-Update
    Start Session    ${subscribers}    8
    Wait For Sessions Established    ${subscribers}    1    45s
    Wait Until Keyword Succeeds    90s    2s    Detail Count Should Exceed    Acct-Status-Type = Interim-Update    ${interims}
    Last Record Should Carry The Tunnel    Interim-Update

*** Keywords ***
Deploy L2TP RADIUS Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy L2TP RADIUS Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    47-l2tp-radius    ${cover-nodes}

BNG Blaster Should Be Gone
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    Should Not Be Equal As Integers    ${rc}    0    bngblaster is still running (pid ${out})

Quiet The Lab
    [Documentation]    No blaster (a running one is stopped cleanly,
    ...    which ends its sessions), no PPPoE session on the member and
    ...    no established tunnel.
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    IF    ${rc} == 0
        Stop BNG Blaster    ${subscribers}
        Wait Until Keyword Succeeds    30s    1s    BNG Blaster Should Be Gone
    END
    Wait For PPPoE Sessions Gone From VPP    ${up1}    45s
    Wait For No Established L2TP Tunnels    ${cp}

Fresh BNG Blaster
    [Documentation]    A new blaster on a quiet lab; config.json starts
    ...    no session by itself (sessions.autostart false).
    Quiet The Lab
    Start BNG Blaster In Background    ${subscribers}    /config/config.json

Detail Count Should Exceed
    [Arguments]    ${pattern}    ${before}
    ${n} =    Radius Detail Count    ${freeradius}    ${pattern}
    Should Be True    ${n} > ${before}    still ${n} "${pattern}" in the detail

Last Record Should Carry The Tunnel
    [Documentation]    The last record of the status carries user8's
    ...    tunnel as the detail module writes it.
    [Arguments]    ${status}
    FOR    ${attr}    ${want}    IN
    ...    User-Name    "user8"
    ...    Tunnel-Type:0    L2TP
    ...    Tunnel-Medium-Type:0    IPv4
    ...    Tunnel-Client-Endpoint:0    "${local}"
    ...    Tunnel-Server-Endpoint:0    "${lns-1}"
    ...    Tunnel-Assignment-Id:0    "t-acct"
    ...    Tunnel-Private-Group-Id:0    "vpn1"
    ...    Tunnel-Client-Auth-Id:0    "${host-name}"
    ...    Tunnel-Server-Auth-Id:0    "lns-1"
        ${got} =    Radius Detail Last    ${freeradius}    ${status}    ${attr}
        Should Be Equal    ${got}    ${want}    ${status}: ${attr}
    END
    ${connection} =    Radius Detail Last    ${freeradius}    ${status}    Acct-Tunnel-Connection
    Should Match Regexp    ${connection}    ^"[0-9]+"$    ${status}: Acct-Tunnel-Connection ${connection}
    FOR    ${never}    IN    Tunnel-Password    Tunnel-Preference    Framed-IP-Address
        ${got} =    Radius Detail Last    ${freeradius}    ${status}    ${never}
        Should Be Empty    ${got}    ${status} carries ${never}
    END
