# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Dynamic authorization on rfc5176 (ADR 0045, issues #261 and #262):
v0 suite 23 on a two-UP group. Ten IPoE subscribers are
authenticated by RADIUS and accounted on one N:1 circuit, every
session on both members of the group. radclient in the FreeRADIUS
container is the dynamic authorization client (DAC): a
Disconnect-Request by Acct-Session-Id, and one by User-Name plus
Framed-IP-Address, end the session through the one routine on both
members, the ACK carries Acct-Terminate-Cause Admin-Reset, and the
Stop carries Admin-Reset with the request's Class over the Accept's.
Every refusal of the Error-Cause table the suite can provoke holds and
leaves the session up: 503 for an unknown session and for a client
scoped to another server group, 403 for a NAS-Identifier that is not
the group's, 401 for an attribute outside the Disconnect table. A
retransmission is
answered from the duplicate cache, a request under the wrong secret
and one from an unknown source are silently discarded, and with the
group active on up2, then back on up1, a Disconnect ends the session
on both members exactly the same way (rule 10).

A CoA-Request changes every matched session atomically, on both
members, and the reply leaves at commit: a Session-Timeout ends the
session at the new deadline counted from the CoA, a service profile
change moves the MSS clamp on both members and the profile in the
tree, the next interim carries the CoA's Class, and a CoA by User-Name
changes the three sessions of one household (DEV-8 to DEV-10, whose
Accept names them "household" for accounting) at once. 401 for
Framed-Route, 405 for a Service-Type, 407 for a profile the
configuration lacks and 503 for an unknown session each change
nothing. With the group active on up2, then back on up1, a CoA lands
on both members and the earlier change holds on the new active. The
counters are in the state tree.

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

Suite Setup         Deploy CoA Lab
Suite Teardown      Destroy CoA Lab

*** Variables ***
${lab-name}         osvbng-radius-coa
${lab-file}         ${CURDIR}/18-radius-coa.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-coa
${cover-nodes}      cp up1 up2
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*
${das}              172.31.100.10:3799
${coa-secret}       coasecret
${scoped-dac}       172.31.100.21
${stranger}         172.31.100.22
${pool}             10.1.2
${routed-pool}      10.1.3.0/24
${framed-route}     10.1.3.0/26
${client-path}      /subscriber-management/aaa/radius/dynamic-authorization/clients/client[address=172.31.100.20]/state
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    Wait For Log Line    ${cp}    "msg":"radius dynamic authorization server listening"    30s    "listen":"${das}"

Both Members Converge With The Group Active On up1
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

Ten RADIUS Subscribers Come Online On Both Members
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    10
    Wait For Sessions In VPP    ${up1}    10    prefix=${pool}
    Wait For Sessions In VPP    ${up2}    10    prefix=${pool}
    Wait Until Keyword Succeeds    60s    2s
    ...    Radius Event Count Should Be    ${freeradius}    Start    10
    ${sessions} =    Session Table    ${cp}
    Length Should Be    ${sessions}    10
    # The household's three apart: the Disconnect cases and the single
    # CoA cases take the others, the CoA by User-Name the three. DEV-1
    # sits at index 2, the one only the CoA cases take (a CoA re-runs
    # the services stage and must keep the route), so it holds its
    # framed route until the suite's last case.
    ${others} =    Evaluate    [s for s in $sessions if s['user'] not in ('household', 'DEV-1')]
    ${household} =    Evaluate    [s for s in $sessions if s['user'] == 'household']
    ${routed} =    Evaluate    [s for s in $sessions if s['user'] == 'DEV-1']
    Length Should Be    ${household}    3
    Length Should Be    ${routed}    1
    ${singles} =    Evaluate    $others[:2] + $routed + $others[2:]
    Set Suite Variable    ${SESSIONS}    ${singles}
    Set Suite Variable    ${HOUSEHOLD}    ${household}
    Set Suite Variable    ${DEV1}    ${routed}[0]

DEV-1's Framed-Route Is On bng_ipoe Of Both Members
    [Documentation]    FR-7, FR-10 on IPoE (rfc2865 5.22; ADR 0038 point
    ...    4; rule 10): the /26 of DEV-1's Accept is an entry of both
    ...    members' tables resolving to its session's DPO, the backup's
    ...    like the active's, and the session line names it; the core
    ...    carries the routed pool's /24 the group advertises and never
    ...    the /26.
    Wait Until Keyword Succeeds    20s    1s
    ...    Framed Route Should Be In FIB    ${up1}    ${framed-route}    bng-ipoe-session
    Wait Until Keyword Succeeds    20s    1s
    ...    Framed Route Should Be In FIB    ${up2}    ${framed-route}    bng-ipoe-session
    ${on-up1} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Contain    ${on-up1}    framed ${framed-route}    no session line names the framed route: ${on-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${routed-pool}    2
    Core Prefix Should Be Absent    ${core}    ${framed-route}

The Upstream From The Framed Prefix Is Admitted For DEV-1 Alone
    [Documentation]    FR-9 (TR-459 6.8.1.5): every session sends the
    ...    stream sourced from 10.1.3.1 over the one shared circuit; the
    ...    filter's lookup on the bihash miss resolves the source to
    ...    DEV-1's session and admits DEV-1's frames (counted "framed"),
    ...    while the nine others fail the MAC check behind the same
    ...    lookup: one flow of the ten verified, the rest dropped.
    Wait For Stream Flows Verified    ${subscribers}    1
    Sleep    3s    three seconds in which no second flow may verify
    Stream Flows Verified Should Be    ${subscribers}    1
    ${framed} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    framed
    ${wrong} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    wrong_mac
    Should Be True    ${framed} > 0    bng-ipoe-input admitted no framed source on up1
    Should Be True    ${wrong} > 0    bng-ipoe-input dropped none of the other sessions' framed sources

# --- Disconnect ---

Disconnect By Acct-Session-Id Ends The Session On Both Members
    [Documentation]    DA-1, DA-5, DA-23 (rfc5176 2.1, 2.3): the request
    ...    goes to 3799, the ACK comes back with the ports reversed and
    ...    verifies (radclient checks the Response Authenticator and the
    ...    Message-Authenticator), it carries Acct-Terminate-Cause
    ...    Admin-Reset, and the session is gone from both members and
    ...    from the tree.
    ${s} =    Set Variable    ${SESSIONS}[0]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"\nClass = 0x6461632d636c617373
    Should Contain    ${out}    Received Disconnect-ACK
    Should Contain    ${out}    Acct-Terminate-Cause = Admin-Reset
    Should Not Contain    ${out}    Error-Cause
    Should Not Contain    ${out}    WARNING
    Session Ends    ${s}

Nine Sessions Remain On Both Members
    Sessions In VPP Exactly    ${up1}    9
    Sessions In VPP Exactly    ${up2}    9
    Wait For Subscribers Over gNMI    ${cp}    9

The Stop Carries Admin Reset And The Request's Class
    [Documentation]    DA-24, DA-35 (rfc5176 3.6 Note 4; TR-459 4.5.45):
    ...    the Stop follows the deletion with Admin-Reset and the Class of
    ...    the request in place of the Accept's.
    Stop Should Have Reached The Server    ${SESSIONS}[0][acct]
    ${cause} =    Radius Detail Last For    ${freeradius}    ${SESSIONS}[0][acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Admin-Reset
    ${class} =    Radius Detail Last For    ${freeradius}    ${SESSIONS}[0][acct]    Stop    Class
    Should Be Equal    ${class}    0x6461632d636c617373

Disconnect By User-Name And Framed-IP-Address
    [Documentation]    DA-16, DA-20 (rfc5176 3): the attributes are
    ...    ANDed; a wrong address with the right name ends nothing, both
    ...    right end the session. Framed-IP-Address identifies, as section
    ...    3 and section 7's trace use it. Without a Class the Stop keeps
    ...    the Accept's.
    ${s} =    Set Variable    ${SESSIONS}[1]
    ${out} =    Radclient    disconnect    User-Name = "${s}[user]"\nFramed-IP-Address = 10.1.2.250
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = Session-Context-Not-Found
    ${out} =    Radclient    disconnect    User-Name = "${s}[user]"\nFramed-IP-Address = ${s}[ip]
    Should Contain    ${out}    Received Disconnect-ACK
    Session Ends    ${s}
    Sessions In VPP Exactly    ${up1}    8
    Sessions In VPP Exactly    ${up2}    8
    ${class} =    Radius Detail Last For    ${freeradius}    ${s}[acct]    Stop    Class
    Should Be Equal    ${class}    0x6163636570742d636c617373

An Unknown Session Is NAKed 503
    ${out} =    Radclient    disconnect    Acct-Session-Id = "does-not-exist"
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = Session-Context-Not-Found

A Wrong NAS-Identifier Is NAKed 403
    [Documentation]    DA-17 (rfc5176 3.5): the NAS identity is the
    ...    client's server group's; the session stays.
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    disconnect    NAS-Identifier = "someone-else"\nAcct-Session-Id = "${s}[acct]"
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = NAS-Identification-Mismatch
    ${out} =    Radclient    disconnect    NAS-IP-Address = 172.31.100.99\nAcct-Session-Id = "${s}[acct]"
    Should Contain    ${out}    Error-Cause = NAS-Identification-Mismatch
    Session Should Be Live    ${s}

A Client Scoped To Another Group Sees 503
    [Documentation]    DA-31 (rfc5176 6.1; ADR 0045 point 3): the client
    ...    at ${scoped-dac} has its own secret and is scoped to g2, which
    ...    no policy names: a live session of g1 does not exist for it.
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    disconnect    Packet-Src-IP-Address = ${scoped-dac}\nAcct-Session-Id = "${s}[acct]"    secret=othersecret
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = Session-Context-Not-Found
    Session Should Be Live    ${s}

An Unsupported Attribute Is NAKed 401
    [Documentation]    DA-15, DA-22, DA-29 (rfc5176 2.3, 3.6): Service-Type
    ...    is 0 in the Disconnect table, so it is 401, never 405; the
    ...    session stays.
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"\nService-Type = Authorize-Only
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = Unsupported-Attribute
    Session Should Be Live    ${s}

A Request Under The Wrong Secret Or From A Stranger Is Silently Discarded
    [Documentation]    DA-4, DA-7, DA-12 (rfc5176 2.3, 6.1): no reply,
    ...    the session stays, and each discard is counted.
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"    secret=wrongsecret    tries=1
    Should Contain    ${out}    No reply from server
    ${out} =    Radclient    disconnect    Packet-Src-IP-Address = ${stranger}\nAcct-Session-Id = "${s}[acct]"    tries=1
    Should Contain    ${out}    No reply from server
    Session Should Be Live    ${s}
    ${bad} =    Counter Of    ${cp}    ${client-path}/counters    invalid-authenticator
    Should Be True    ${bad} >= 1
    ${unknown} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/dynamic-authorization/state/counters    unknown-source
    Should Be True    ${unknown} >= 1

A Retransmission Is Answered From The Cache
    [Documentation]    DA-8 (rfc5176 2.3, rfc5080 2.2.2): the DAS's replies
    ...    to the DAC are dropped in its namespace while radclient
    ...    retransmits with the same Identifier and authenticator; once
    ...    they pass, the retransmission is answered with the cached ACK.
    ...    Processed again it would be a 503, the session being gone.
    ${s} =    Set Variable    ${SESSIONS}[3]
    ${dups} =    Counter Of    ${cp}    ${client-path}/counters    duplicates
    Drop Replies From The DAS
    TRY
        ${handle} =    Start Process    docker    exec    -i    ${freeradius}    radclient    -x    -t    2    -r    3
        ...    ${das}    disconnect    ${coa-secret}    stdin=Acct-Session-Id = "${s}[acct]"\n    stderr=STDOUT
        Sleep    3s    three seconds of radclient's retransmissions with the replies held
    FINALLY
        Pass Replies From The DAS
    END
    ${result} =    Wait For Process    ${handle}    timeout=15s
    Log    ${result.stdout}
    Should Contain    ${result.stdout}    Received Disconnect-ACK
    Should Not Contain    ${result.stdout}    Disconnect-NAK
    ${after} =    Counter Of    ${cp}    ${client-path}/counters    duplicates
    Should Be True    ${after} > ${dups}    no duplicate counted
    Session Ends    ${s}

# --- CoA ---

A CoA Session-Timeout Ends The Session At The New Deadline
    [Documentation]    ADR 0045 point 8: Session-Timeout in a CoA is the
    ...    seconds left from its receipt, replacing the Accept's 86400;
    ...    the session ends with Session-Timeout 20 s after the ACK, on
    ...    both members. The ending is timed by the dataplane: the tree
    ...    keeps the entry until the Stop is acknowledged, which a slow
    ...    server delays by the provider's retries (#299).
    ${s} =    Set Variable    ${SESSIONS}[6]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nSession-Timeout = 20
    Should Contain    ${out}    Received CoA-ACK
    Should Not Contain    ${out}    Error-Cause
    ${acked} =    Get Time    epoch
    Sleep    15s    fifteen of the twenty seconds: the session is still live before its new deadline
    Session Should Be Live    ${s}
    Wait Until Keyword Succeeds    20s    1s    Session Should Be Gone From VPP    ${s}
    ${gone} =    Get Time    epoch
    ${took} =    Evaluate    ${gone} - ${acked}
    Should Be True    19 <= ${took} <= 30    ended ${took} s after the ACK
    Stop Should Have Reached The Server    ${s}[acct]
    ${cause} =    Radius Detail Last For    ${freeradius}    ${s}[acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Session-Timeout
    Wait Until Keyword Succeeds    10s    1s    Session Should Be Gone    ${s}

A Service Profile Change Reaches Both Members And The Tree
    [Documentation]    DA-25, DA-33, DA-36 (rfc5176 2.2, 3.6 Note 3;
    ...    TR-459 4.4.10.1, 4.5.33): Veesix-Service-Profile replaces the
    ...    profile, the services stage re-runs and the entity carries the
    ...    gold clamp to the active and the backup alike.
    ${s} =    Set Variable    ${SESSIONS}[2]
    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1460    1440
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "gold"
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1300    1280
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${s}[ip]    1300    1280
    Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    gold

A Rate CoA Rewrites The Policer On Both Members With No Renegotiation
    [Documentation]    QOS-9, QOS-14, QOS-38, QOS-41 (ADR 0060 point 7;
    ...    TR-178 R-288; rfc5176 3.6 Note 3; rule 12): the gold profile's
    ...    downstream policer rides the session on both members; a
    ...    Veesix-Downstream-Rate CoA replaces its rate in place on the
    ...    active and the backup alike, the session keeping its index and
    ...    its DHCP lease (bngblaster renegotiates nothing); a rate of 0
    ...    lifts the override and the profile's rate returns. The received
    ...    rate itself is proven in tests/32, which carries the streams.
    ${s} =    Set Variable    ${SESSIONS}[2]
    IPoE Session Policer Should Be    ${up1}    ${s}[ip]    down    2r3c    8000
    IPoE Session Policer Should Be    ${up2}    ${s}[ip]    down    2r3c    8000
    ${before} =    IPoE Session Policer In VPP    ${up1}    ${s}[ip]    down
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Downstream-Rate = 2000
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Policer Should Be    ${up1}    ${s}[ip]    down    2r3c    2000
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Policer Should Be    ${up2}    ${s}[ip]    down    2r3c    2000
    ${after} =    IPoE Session Policer In VPP    ${up1}    ${s}[ip]    down
    Should Be Equal    ${after}[index]    ${before}[index]    the rate CoA replaced the policer object instead of rewriting it (rule 12)
    Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    gold
    Verify No Session Flaps    ${subscribers}
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Downstream-Rate = 0
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Policer Should Be    ${up1}    ${s}[ip]    down    2r3c    8000
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Policer Should Be    ${up2}    ${s}[ip]    down    2r3c    8000
    Verify No Session Flaps    ${subscribers}

A Rate CoA On A Profile Without A Policer Is ACKed And Polices Nothing
    [Documentation]    ADR 0060 point 7 (rule 8a): the attribute is
    ...    valid and the layer keeps it, but nothing is derived for a
    ...    direction the profile leaves unpoliced; the session stays
    ...    unpoliced and the core counts the rate it could not apply.
    ...    The fifth single is still live here (the retransmission case
    ...    ended the fourth) and basic, so unpoliced.
    ${s} =    Set Variable    ${SESSIONS}[4]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Upstream-Rate = 5000
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    Unpoliced Rate Dropped    ${cp}
    IPoE Session Should Have No Policer    ${up1}    ${s}[ip]
    IPoE Session Should Have No Policer    ${up2}    ${s}[ip]

Rate Attributes In A Disconnect Are NAKed 401
    [Documentation]    QOS-39 (rfc5176 3.6 Note 7): a rate is an
    ...    authorization change, never identification, so a Disconnect
    ...    carrying one is refused and the session stays.
    ${s} =    Set Variable    ${SESSIONS}[4]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"\nVeesix-Downstream-Rate = 1000
    Should Contain    ${out}    Received Disconnect-NAK
    Should Contain    ${out}    Error-Cause = Unsupported-Attribute
    Session Should Be Live    ${s}

The Next Interim Carries The CoA's Class
    [Documentation]    DA-38 (rfc2865 5.25; rfc5176 3.6 Note 3): the
    ...    Class of the CoA replaces the Accept's in every later
    ...    Accounting-Request.
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nClass = 0x636f612d636c617373
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    80s    2s    Last Interim Class Should Be    ${s}[acct]    0x636f612d636c617373

A CoA By User-Name Changes Every Household Session
    [Documentation]    DA-16, DA-33 (rfc5176 2.3, 3): every session of the
    ...    name changes in one ACK, on both members.
    ${out} =    Radclient    coa    User-Name = "household"\nVeesix-Service-Profile = "gold"
    Should Contain    ${out}    Received CoA-ACK
    FOR    ${s}    IN    @{HOUSEHOLD}
        Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1300    1280
        Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${s}[ip]    1300    1280
        Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    gold
    END
    Wait For Log Line    ${cp}    "msg":"radius coa acknowledged"    10s    "changed":3

Framed-Route In A CoA Is NAKed 401
    [Documentation]    DA-15, DA-25 (rfc5176 2.3; ADR 0038 point 4): no
    ...    driver installs a framed route yet, so the CoA is refused, not
    ...    half applied; the session keeps its profile.
    ${s} =    Set Variable    ${HOUSEHOLD}[0]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nFramed-Route = "10.9.0.0/24 0.0.0.0 1"\nVeesix-Service-Profile = "basic"
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Unsupported-Attribute
    Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    gold

A Service-Type In A CoA Is NAKed 405
    [Documentation]    DA-26 (rfc5176 2.2, 3.2): any Service-Type is
    ...    Unsupported Service, so Authorize Only is never ACKed.
    ${s} =    Set Variable    ${HOUSEHOLD}[0]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nService-Type = Authorize-Only\nState = 0x01
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Unsupported-Service

An Unknown Service Profile Is NAKed 407
    ${s} =    Set Variable    ${HOUSEHOLD}[0]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "platinum"
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Invalid-Attribute-Value
    Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    gold

A CoA For An Unknown Session Is NAKed 503
    ${out} =    Radclient    coa    Acct-Session-Id = "does-not-exist"\nSession-Timeout = 7200
    Should Contain    ${out}    Received CoA-NAK
    Should Contain    ${out}    Error-Cause = Session-Context-Not-Found

# --- Rule 10: the group active on the other member, both directions ---

Disconnect With The Group Active On up2
    [Documentation]    DA-35 with the group Backup on up1 and Active on
    ...    up2: the same request, the same ACK, the session gone from
    ...    both members, the Stop with Admin-Reset.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    ${s} =    Set Variable    ${SESSIONS}[4]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"
    Should Contain    ${out}    Received Disconnect-ACK
    Session Ends    ${s}
    Sessions In VPP Exactly    ${up1}    5
    Sessions In VPP Exactly    ${up2}    5
    ${cause} =    Radius Detail Last For    ${freeradius}    ${s}[acct]    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Admin-Reset

A CoA With The Group Active On up2
    [Documentation]    DA-36, rule 10 (TR-459 4.4.10.1): the household's
    ...    gold holds on the new active, and a CoA with the group Backup
    ...    on up1 lands on both members the same way.
    IPoE Session Clamp Should Be    ${up2}    ${HOUSEHOLD}[0][ip]    1300    1280
    ${s} =    Set Variable    ${SESSIONS}[2]
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "basic"
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1460    1440
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${s}[ip]    1460    1440
    Subscriber Leaf Should Be    ${cp}    ${s}[id]    service-profile    basic

Disconnect With The Group Back On up1
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    ${s} =    Set Variable    ${SESSIONS}[5]
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${s}[acct]"
    Should Contain    ${out}    Received Disconnect-ACK
    Session Ends    ${s}
    Sessions In VPP Exactly    ${up1}    4
    Sessions In VPP Exactly    ${up2}    4

A CoA With The Group Back On up1
    [Documentation]    The other direction: the change made with up2
    ...    active holds on up1, and a CoA lands on both members.
    ${s} =    Set Variable    ${SESSIONS}[2]
    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1460    1440
    IPoE Session Clamp Should Be    ${up1}    ${HOUSEHOLD}[1][ip]    1300    1280
    ${out} =    Radclient    coa    Acct-Session-Id = "${s}[acct]"\nVeesix-Service-Profile = "gold"
    Should Contain    ${out}    Received CoA-ACK
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up1}    ${s}[ip]    1300    1280
    Wait Until Keyword Succeeds    10s    1s    IPoE Session Clamp Should Be    ${up2}    ${s}[ip]    1300    1280

The Counters Are In The Tree
    [Documentation]    DA-12 (rfc5176 1.3): the client's requests and
    ...    replies, and its NAKs by Error-Cause.
    ${c} =    Counters Of    ${cp}    ${client-path}/counters
    Should Be True    int(${c}[disconnect-acks]) >= 5    ${c}
    Should Be True    int(${c}[disconnect-naks]) >= 5    ${c}
    Should Be True    int(${c}[coa-acks]) >= 6    ${c}
    Should Be True    int(${c}[coa-naks]) >= 4    ${c}
    ${n401} =    State Leaf Or Empty    ${cp}    ${client-path}/error-causes/error-cause[code=401]/state/count
    Should Be True    int(${n401}) >= 2
    ${n407} =    State Leaf Or Empty    ${cp}    ${client-path}/error-causes/error-cause[code=407]/state/count
    Should Be True    int(${n407}) >= 1
    ${n503} =    State Leaf Or Empty    ${cp}    ${client-path}/error-causes/error-cause[code=503]/state/count
    Should Be True    int(${n503}) >= 2
    ${n403} =    State Leaf Or Empty    ${cp}    ${client-path}/error-causes/error-cause[code=403]/state/count
    Should Be True    int(${n403}) >= 2

DEV-1's Framed Route Leaves With Its Session
    [Documentation]    FR-7: the route is the session's; a Disconnect of
    ...    DEV-1 takes the /26 from both members' tables with it.
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${DEV1}[acct]"
    Should Contain    ${out}    Received Disconnect-ACK
    Session Ends    ${DEV1}
    Framed Route Should Be Absent From FIB    ${up1}    ${framed-route}
    Framed Route Should Be Absent From FIB    ${up2}    ${framed-route}

*** Keywords ***
Deploy CoA Lab
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}
    # The second client's address and a source that is no client, on
    # FreeRADIUS's own interface so radclient can send from them.
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${freeradius}
    FOR    ${addr}    IN    ${scoped-dac}    ${stranger}
        ${rc}    ${out} =    Run And Return Rc And Output    sudo nsenter -t ${pid}[1] -n ip addr add ${addr}/24 dev eth0
        Should Be Equal As Integers    ${rc}    0    ${out}
    END

Destroy CoA Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    18-radius-coa    ${cover-nodes}

Session Should Be Gone
    [Arguments]    ${s}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Should Not Contain    ${ids}    ${s}[id]    ${s}[id] is still in the tree
    No Session In VPP With Address    ${up1}    ${s}[ip]
    No Session In VPP With Address    ${up2}    ${s}[ip]

Session Should Be Live
    [Arguments]    ${s}
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Should Contain    ${ids}    ${s}[id]    ${s}[id] ended
    ${out} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Contain    ${out}    ${s}[ip]${SPACE}    ${s}[ip] is gone from up1
    ${out} =    Execute VPP Command    ${up2}    show bng_ipoe sessions
    Should Contain    ${out}    ${s}[ip]${SPACE}    ${s}[ip] is gone from up2

No Session In VPP With Address
    [Arguments]    ${up}    ${ip}
    ${out} =    Execute VPP Command    ${up}    show bng_ipoe sessions
    Should Not Contain    ${out}    ${ip}${SPACE}    ${ip} is still on ${up}

Sessions In VPP Exactly
    [Arguments]    ${up}    ${expected}
    ${n} =    Sessions In VPP    ${up}    ${pool}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} sessions

Unpoliced Rate Dropped
    [Documentation]    The core's drops list counted a rate it could not
    ...    apply (ADR 0060 point 7).
    [Arguments]    ${cp}
    ${n} =    Drop Count    ${cp}    /subscriber-management    aaa upstream rate without a policer in the profile
    Should Be True    ${n} >= 1    the unpoliced rate was not counted

Last Interim Class Should Be
    [Arguments]    ${acct}    ${class}
    ${got} =    Radius Detail Last For    ${freeradius}    ${acct}    Interim-Update    Class
    Should Be Equal    ${got}    ${class}

Stop Should Have Reached The Server
    [Documentation]    The session's Stop is acknowledged, so the server
    ...    wrote it to the detail file before answering. Waited on the
    ...    CP's acknowledgement rather than a wall clock: a server slower
    ...    than its timeout is marked dead and the Stop retried on the
    ...    provider's backoff (ADR 0033 points 3 to 5), so 120 s, twice
    ...    the backoff's 60 s cap, guards liveness and claims no timing.
    [Arguments]    ${acct}
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    120s    "acct_session_id":"${acct}"
    ${id} =    Radius Detail Last For    ${freeradius}    ${acct}    Stop    Acct-Session-Id
    Should Contain    ${id}    ${acct}    no Stop of ${acct} in the detail file

Session Ends
    [Documentation]    The session leaves both members' dataplanes, its
    ...    Stop reaches the server, then it leaves the tree, which keeps
    ...    the entry until that acknowledgement (ADR 0044 point 3).
    [Arguments]    ${s}
    Wait Until Keyword Succeeds    20s    1s    Session Should Be Gone From VPP    ${s}
    Stop Should Have Reached The Server    ${s}[acct]
    Wait Until Keyword Succeeds    10s    1s    Session Should Be Gone    ${s}

Session Should Be Gone From VPP
    [Arguments]    ${s}
    No Session In VPP With Address    ${up1}    ${s}[ip]
    No Session In VPP With Address    ${up2}    ${s}[ip]

Drop Replies From The DAS
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${freeradius}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo nsenter -t ${pid}[1] -n iptables -I INPUT -p udp --sport 3799 -j DROP
    Should Be Equal As Integers    ${rc}    0    ${out}

Pass Replies From The DAS
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${freeradius}
    Run And Return Rc And Output    sudo nsenter -t ${pid}[1] -n iptables -D INPUT -p udp --sport 3799 -j DROP
