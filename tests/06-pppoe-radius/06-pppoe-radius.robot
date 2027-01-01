# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 06-pppoe-radius on the CUPS pair against FreeRADIUS 3.2.7
(research/radius.md Exit; ADR 0033): a RADIUS policy whose username is
the PPP peer id admits user1 by CHAP and by PAP, the Access-Request
carrying the attributes of the note's table (CHAP-Password and
CHAP-Challenge or User-Password, NAS-Identifier, NAS-IP-Address from the
source address, NAS-Port-Id from the circuit, the DSL Forum pair,
Acct-Session-Id, Message-Authenticator in every request); the Accept's
Framed-Pool selects the address, its Session-Timeout rides the context
and its Acct-Interim-Interval loses to the service profile's leaf; the
dead first server of the group fails over within one schedule; the
Veesix-Service-Profile VSA and the Filter-Id fallback pick the service
profile; accounting is the core's lifecycle: Start at Commit, an
Interim-Update with nonzero counters within one interval, the Stop with
the client's cause carrying at least the last interim, the idle timeout
ending a silent session with Idle-Timeout; a wrong password is an
Access-Reject; every server dead refuses the subscriber and a server
back admits the next; Accounting-On once at a fresh journal and not on
a CP restart. The IPv6 attributes (issue #205, v0 suite 06's second
half): Framed-IPv6-Prefix and Delegated-IPv6-Prefix as the static
SLAAC and delegated prefixes, Framed-IPv6-Pool and Delegated-IPv6-
Prefix-Pool by name, DNS-Server-IPv6-Address, and both prefixes on the
accounting records.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot

Suite Setup         Deploy RADIUS Lab
Suite Teardown      Destroy RADIUS Lab

*** Variables ***
${lab-name}         osvbng-pppoe-radius
${lab-file}         ${CURDIR}/06-pppoe-radius.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}
    Wait For Log Line    ${cp}    "msg":"association"    60s    "lcp_echo_offload":true

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

A CHAP Subscriber Is Accepted By RADIUS Through The Second Server
    [Documentation]    RAD-7, RAD-38 (rfc2865 2.2, 2.5, 2.6): the first
    ...    server of the group answers nothing through its schedule
    ...    (two sends, 1 s each), is marked dead, and the second answers
    ...    the new request; the Accept's Reply-Message is logged with the
    ...    outcome and the session installs with an address from the
    ...    Accept's Framed-Pool (rfc2869 5.18), not the profile's pool.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius server dead"    30s    "server":"172.31.100.21"
    Wait For Log Line    ${cp}    "msg":"radius access accepted"    30s    "username":"user1"
    Log Line Present    ${cp}    "msg":"radius access accepted"    "reply_message":"welcome user1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    10\\.1\\.2\\.\\d+ vrf 0    the address is not from the RADIUS pool

RADIUS Assigns The SLAAC And Delegated Prefixes By Attribute
    [Documentation]    PP-108 (rfc3162 2.3, rfc6911 2.1, rfc4818 3): user1's
    ...    Framed-IPv6-Prefix below /128 is the SLAAC prefix the link's RA
    ...    advertises and Delegated-IPv6-Prefix the in-band IA_PD, both
    ...    routed to the session; its DNS-Server-IPv6-Address is the
    ...    DHCPv6 reply's over the profile's list.
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:4:1    2001:db8:400:100
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    ${prefix} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    Should Be Equal    ${prefix}    2001:db8:4:1::/64    the client's SLAAC prefix is ${prefix}
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Should Be Equal    ${pd}    2001:db8:400:100::/56    the delegated prefix is ${pd}
    ${dns} =    Session Info Field    ${subscribers}    1    dhcpv6-dns1
    Should Be Equal    ${dns}    2001:db8::99    the DHCPv6 DNS server is ${dns}
    Wait For Traffic Flowing    ${subscribers}    1    flows=6

The Context Captured The Accept And The Local Interim Override
    [Documentation]    RAD-33, RAD-53 (rfc2865 5.27, rfc2869 2.1): the
    ...    Accept's Session-Timeout rides the context; its
    ...    Acct-Interim-Interval of 300 loses to the service profile's
    ...    60; the policy's accounting group makes the session
    ...    START_PENDING at Commit with the admission's Acct-Session-Id.
    Wait For Log Line    ${cp}    "msg":"session committed"    10s    "service_profile":"basic","session_timeout":86400
    Log Line Present    ${cp}    "msg":"session committed"    "accounting":"ACCOUNTING_STATE_START_PENDING","interim_interval":60

The Access-Request Carries The Table's Attributes
    [Documentation]    RAD-6, RAD-7, RAD-15, RAD-21, RAD-23, RAD-24,
    ...    RAD-60, RAD-64 as FreeRADIUS logged the request: the CHAP
    ...    pair, no User-Password, the NAS identity from the group and
    ...    the source address, the port id from the circuit and its
    ...    tags, Ethernet, the client MAC, the Acct-Session-Id, the DSL
    ...    Forum pair under vendor 3561, and Message-Authenticator in
    ...    every Access-Request (the server requires it for this
    ...    client).
    ${requests} =    Radius Log Count    ${freeradius}    Received Access-Request
    Should Be True    ${requests} >= 1
    ${signed} =    Radius Log Count    ${freeradius}    Message-Authenticator = 0x
    Should Be True    ${signed} >= ${requests}    ${signed} signatures for ${requests} requests
    Log Line Present    ${freeradius}    Received Access-Request    from 172.31.100.10:
    FOR    ${attr}    IN    CHAP-Password = 0x    CHAP-Challenge = 0x    User-Name = "user1"    NAS-Identifier = "vbng-lab"    NAS-IP-Address = 172.31.100.10
    ...    NAS-Port-Id = "ac-1:100.7"    NAS-Port-Type = Ethernet    Service-Type = Framed-User    Framed-Protocol = PPP    Calling-Station-Id = "    Acct-Session-Id = "sess-ac-1-
    ...    ADSL-Agent-Circuit-Id = 0x65746820302f312f313a3130302e37    ADSL-Agent-Remote-Id = 0x4445562d31
        Log Line Present    ${freeradius}    ${attr}
    END
    ${password} =    Radius Log Count    ${freeradius}    User-Password =
    Should Be Equal As Integers    ${password}    0    a CHAP request carried a User-Password

Accounting Start Reached The Server With The Session's Identity
    [Documentation]    RAD-41 to RAD-49 (rfc2866 4.1, 5.1 to 5.6): the
    ...    Start carries the Acct-Session-Id of the Access-Request, the
    ...    address actually bound, Acct-Authentic RADIUS, the Accept's
    ...    Class, the NAS identity and port id, and the record's
    ...    acknowledgement moves the context to STARTED.
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Start
    FOR    ${attr}    IN    Acct-Session-Id = "sess-ac-1-    Acct-Authentic = RADIUS    Class = 0x    NAS-Identifier = "vbng-lab"
    ...    NAS-Port-Id = "ac-1:100.7"    User-Name = "user1"    Framed-Protocol = PPP    Event-Timestamp =    Acct-Delay-Time = 0
        Radius Detail Should Have    ${freeradius}    ${attr}
    END
    # The addressing as rfc6911 2.1 and rfc4818 have accounting carry
    # it: the Start goes at the first NCP's install (PP-106) with the
    # family bound then (bngblaster opens IPv6CP first, so the SLAAC
    # prefix as Framed-IPv6-Prefix); the other family's address reaches
    # the server on the first record after it binds (the interim case
    # below), and the delegated prefix after the in-band Reply (the
    # interim and the Stop).
    Radius Detail Should Have    ${freeradius}    Framed-IPv6-Prefix = 2001:db8:4:1::/64
    Wait For Log Line    ${cp}    "msg":"radius accounting acknowledged"    30s    "kind":"Start"

An Interim-Update Carries Nonzero Counters Within One Interval
    [Documentation]    RAD-47, RAD-54, RAD-78 (rfc2869 2.1; TR-459 R-96):
    ...    the UP pushes the session's counters on the entity's period
    ...    and the core sends the interim from them on its own timer,
    ...    the first within 60 s plus 10 percent; input is what the
    ...    subscriber sent (10 pps), output what reached it, both
    ...    nonzero, with the gigawords present.
    Wait For Traffic Flowing    ${subscribers}    1
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Interim-Update    90s
    Radius Detail Should Have    ${freeradius}    Acct-Input-Gigawords = 0
    # The family bound after the Start reaches the server here (RAD-54:
    # an interim carries every attribute of a Stop), beside the SLAAC
    # prefix the Start had and the delegated prefix of the in-band Reply.
    FOR    ${attr}    IN    Framed-IP-Address \= 10.1.2.    Framed-IPv6-Prefix = 2001:db8:4:1::/64    Delegated-IPv6-Prefix = 2001:db8:400:100::/56
        ${value} =    Radius Detail Last    ${freeradius}    Interim-Update    ${attr.split(' = ')[0]}
        Should Start With    ${value}    ${attr.split(' = ')[1]}    the interim's ${attr.split(' = ')[0]} is ${value}
    END
    FOR    ${attr}    IN    Acct-Input-Octets    Acct-Output-Octets    Acct-Input-Packets    Acct-Output-Packets    Acct-Session-Time
        ${max} =    Radius Detail Max    ${freeradius}    ${attr}
        Should Be True    ${max} > 0    ${attr} stayed zero across the interims
    END

The Client's Terminate-Request Ends The Session With A Stop Carrying The Final Counters
    [Documentation]    RAD-50, RAD-79 (rfc2866 5.10; TR-459 R-100,
    ...    R-101; ADR 0033 point 5): the routine rewrites the context
    ...    STOP_PENDING and the active member's final report drives the
    ...    Stop, with User-Request and at least the last interim's
    ...    cumulative; the acknowledgement deletes the record.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Octets
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1    flows=6
    Should Be Equal As Integers    ${flapped}    0
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":1
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    30s
    Radius Detail Should Have    ${freeradius}    Acct-Terminate-Cause = User-Request
    # The Stop carries the whole addressing (rfc6911 2.1, rfc4818 4): the
    # link's Terminate-Request takes every NCP down with it and nothing
    # narrows before the ending (TestIpv6cpAloneNarrowsAndTheLinksEndingDoesNot).
    FOR    ${attr}    IN    Framed-IP-Address \= 10.1.2.    Framed-IPv6-Prefix = 2001:db8:4:1::/64    Delegated-IPv6-Prefix = 2001:db8:400:100::/56
        ${value} =    Radius Detail Last    ${freeradius}    Stop    ${attr.split(' = ')[0]}
        Should Start With    ${value}    ${attr.split(' = ')[1]}    the Stop's ${attr.split(' = ')[0]} is ${value}
    END
    ${stop} =    Radius Detail Last    ${freeradius}    Stop    Acct-Input-Octets
    Should Be True    ${stop} >= ${interim}    the Stop reported ${stop} octets, the last interim ${interim}
    ${baseline} =    Count Log Lines    ${cp}    "msg":"accounting stop without the final report
    Should Be Equal As Integers    ${baseline}    0    the Stop went from the baseline, not the final report
    Wait For PPPoE Sessions Gone From VPP    ${up1}

The Operator's Clear Ends The Session With A Stop Carrying Admin Reset
    [Documentation]    OS-32 (RS-12; rfc2866 5.10 value 6; ADR 0044 point
    ...    8): the subscriber's clear action on the entry read from the
    ...    tree runs the one routine with Admin Reset and answers
    ...    TERMINATING (the Stop is pending when it answers); the PPPoE
    ...    goodbye ends the client's session, the Stop reaches FreeRADIUS
    ...    with Acct-Terminate-Cause Admin-Reset, the session leaves VPP,
    ...    and the audit line names the principal, the frontend and the
    ...    target. A watch on the list is opened first for the next case.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Subscribers Over gNMI    ${cp}    1
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Set Suite Variable    ${cleared-id}    ${ids}[0]
    ${watch} =    Start gNMI Watch    ${cp}    /subscriber-management/subscribers    clear
    Set Suite Variable    ${clear-watch}    ${watch}
    ${stops} =    Count Log Lines    ${cp}    "msg":"accounting stop acknowledged"
    ${out} =    Invoke Action    ${cp}    /subscriber-management/subscribers/subscriber[id=${cleared-id}]/clear    {"message": "lab clear"}
    Should Be Equal    ${out}[outcome]    TERMINATING
    Log Line Present    ${cp}    "msg":"action"    "target":"/subscriber-management/subscribers/subscriber[id=${cleared-id}]/clear"
    Log Line Present    ${cp}    "msg":"action"    "frontend":"mi","target":"/subscriber-management
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":6
    Wait For New Log Line    ${cp}    "msg":"accounting stop acknowledged"    ${stops}    30s
    Wait For Radius Detail    ${freeradius}    Acct-Terminate-Cause = Admin-Reset
    ${cause} =    Radius Detail Last    ${freeradius}    Stop    Acct-Terminate-Cause
    Should Be Equal    ${cause}    Admin-Reset    the last Stop's cause is ${cause}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

The Cleared Session Is Deleted From The Tree ON_CHANGE
    [Documentation]    OS-13, OS-32 (ADR 0044 point 3): the watch opened
    ...    before the clear carries the delete at the cleared entry once
    ...    the Stop is acknowledged, and a Get finds the list empty; a
    ...    second clear of the gone entry is NotFound (rfc8342 6.2).
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Delete Of    clear    subscriber[id=${cleared-id}]
    ${lines} =    Stop gNMI Watch    clear    ${clear-watch}
    Log Many    @{lines}
    Wait Until Keyword Succeeds    30s    1s    No Subscribers Over gNMI    ${cp}
    Invoke Action Should Fail    ${cp}    /subscriber-management/subscribers/subscriber[id=${cleared-id}]/clear    NotFound
    Stop BNG Blaster    ${subscribers}

The CLI's Clear Ends The Session
    [Documentation]    OS-37 (ADR 0044 point 10): `osvbng clear subscriber
    ...    <id>` in the CP image is the same action over the same RPC:
    ...    it answers TERMINATING, the session ends with Admin Reset and
    ...    leaves VPP and the tree, and the audit line carries the CLI's
    ...    message.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Subscribers Over gNMI    ${cp}    1
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${ended} =    Count Log Lines    ${cp}    "msg":"pppoe session ended"
    ${out} =    CLI Action    ${cp}    clear    subscriber    ${ids}[0]
    Should Be Equal    ${out}[outcome]    TERMINATING
    Log Line Present    ${cp}    "msg":"action"    "target":"/subscriber-management/subscribers/subscriber[id=${ids}[0]]/clear","input":"{\\"message\\":\\"lab\\"}"
    Wait For New Log Line    ${cp}    "msg":"pppoe session ended"    ${ended}    30s
    Log Line Present    ${cp}    "msg":"pppoe session ended"    "cause":6
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Wait Until Keyword Succeeds    30s    1s    No Subscribers Over gNMI    ${cp}
    Stop BNG Blaster    ${subscribers}

A PAP Subscriber Sends Its Password Hidden As User-Password
    [Documentation]    RAD-6, RAD-22 (rfc2865 2.2, 5.2): the Peer-ID is
    ...    the User-Name, the password rides hidden and the server
    ...    recovers it; no CHAP attribute in a PAP request.
    ${chap} =    Radius Log Count    ${freeradius}    CHAP-Password = 0x
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-pap.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"pppoe session installed"    ${installed}    30s
    Log Line Present    ${freeradius}    User-Password = "test"
    ${after} =    Radius Log Count    ${freeradius}    CHAP-Password = 0x
    Should Be Equal As Integers    ${after}    ${chap}    a PAP request carried a CHAP-Password
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

The Veesix VSA Selects The Service Profile And An Idle Session Ends With Idle-Timeout
    [Documentation]    RAD-33 and research/radius.md Decisions 3 (ADR
    ...    0033 point 9): user2's Accept carries Veesix-Service-Profile
    ...    "idle", whose idle-timeout is 40 s; with the client's session
    ...    traffic stopped the active member's reports show no packets
    ...    moving (the offloaded echoes are not forwarding) and the
    ...    session ends through the routine with Idle Timeout, the Stop
    ...    saying so.
    ${committed} =    Count Log Lines    ${cp}    "msg":"session committed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-user2.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"session committed"    ${committed}    30s
    Log Line Present    ${cp}    "msg":"session committed"    "service_profile":"idle","session_timeout":0,"idle_timeout":40
    # PP-109 (rfc6911 2.4, 3.5): user2's Framed-IPv6-Pool names the SLAAC
    # pool and Delegated-IPv6-Prefix-Pool the PD pool, ahead of the
    # subscriber profile's.
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:4    2001:db8:4
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-traffic-stop
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait For Log Line    ${cp}    "msg":"idle timeout, session terminated"    120s
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    10s    "cause":4
    Wait For Radius Detail    ${freeradius}    Acct-Terminate-Cause = Idle-Timeout
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    Stop BNG Blaster    ${subscribers}

Filter-Id Selects The Service Profile When The VSA Is Absent
    [Documentation]    RAD-29 (rfc2865 5.11): user3's Accept names the
    ...    profile by Filter-Id alone and the same profile applies.
    ${committed} =    Count Log Lines    ${cp}    "msg":"session committed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-user3.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"session committed"    ${committed}    30s
    ${line} =    Last Log Line    ${cp}    "msg":"session committed"
    Should Contain    ${line}    "service_profile":"idle"
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A Static Address With No Pool Is Routed In The VRF RADIUS Names
    [Documentation]    osvbng #1076, ADR 0151 (amending ADR 0124 point
    ...    2): user-vrf's Accept carries Framed-IP-Address with a /32
    ...    Framed-IP-Netmask and Veesix-Network-Instance, and neither it
    ...    nor the circuit's subscriber profile names a pool. The
    ...    session was refused as drawing from no pool; it is admitted,
    ...    holds the address RADIUS gave, and VPP has it in the VRF's
    ...    table and not in the default one.
    Start BNG Blaster In Background    ${subscribers}    /config/config-static-vrf.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Session Table    ${cp}
    ${row} =    Evaluate    next(s for s in $sessions if s['user'] == 'user-vrf')
    Should Be Equal    ${row}[ip]    10.9.1.6
    ${tables} =    Execute VPP Command    ${up1}    show ip table
    ${id} =    Get Regexp Matches    ${tables}    table_id:(\\d+) osvbng:vrf:biz    1
    Length Should Be    ${id}    1    VPP has no table for biz: ${tables}
    ${in-vrf} =    Execute VPP Command    ${up1}    show ip fib table ${id}[0] 10.9.1.6/32
    Should Match Regexp    ${in-vrf}    (?m)^10\\.9\\.1\\.6/32    the session's address is not in biz's table: ${in-vrf}
    ${in-default} =    Execute VPP Command    ${up1}    show ip fib table 0 10.9.1.6/32
    Should Not Match Regexp    ${in-default}    (?m)^10\\.9\\.1\\.6/32    the session's address is in the default table: ${in-default}
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A Wrong Password Draws An Access-Reject And Nothing Is Installed
    [Documentation]    RAD-4 (rfc2865 4.3): the Reject refuses the
    ...    admission at the Authenticate stage, the link closes, no
    ...    address is bound.
    ${refusals} =    Count Log Lines    ${cp}    "msg":"pppoe admission refused"
    Start BNG Blaster In Background    ${subscribers}    /config/config-wrong-password.json
    Wait For Log Line    ${cp}    "msg":"radius access rejected"    30s    "username":"user1"
    Wait For New Log Line    ${cp}    "msg":"pppoe admission refused"    ${refusals}    30s
    Sessions Established Should Be    ${subscribers}    0
    No PPPoE Sessions In VPP    ${up1}
    Stop BNG Blaster    ${subscribers}

Every Server Dead Refuses The Subscriber Until One Answers
    [Tags]    slow
    [Documentation]    Rule 8a (research/radius.md, "Server order, dead
    ...    time, recovery"): with the live server stopped every server
    ...    of the group is dead and the admission is refused by name,
    ...    never accepted; the server back and the dead time passed, the
    ...    next request probes it and the subscriber is admitted.
    ${rc}    ${out} =    Run And Return Rc And Output    docker stop ${freeradius}
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    every server of the group is dead    60s
    Wait For Log Line    ${cp}    "msg":"radius server dead"    10s    "server":"172.31.100.20"
    Sessions Established Should Be    ${subscribers}    0
    # The refused client closed its link and does not reconnect on its
    # own; the server comes back, the dead time (20 s) passes, and a
    # fresh client is the request that probes the server.
    Stop BNG Blaster    ${subscribers}
    ${rc}    ${out} =    Run And Return Rc And Output    docker start ${freeradius}
    Should Be Equal As Integers    ${rc}    0    ${out}
    FreeRADIUS Ready    ${freeradius}
    Sleep    22s    the server's dead time of 20 s passes, as the comment above has it
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius server alive"    60s    "server":"172.31.100.20"
    Wait For New Log Line    ${cp}    "msg":"pppoe session installed"    ${installed}    60s
    Wait For Sessions Established    ${subscribers}    1

Accounting-On Went Once At The Fresh Journal And Not On A CP Restart
    [Documentation]    RAD-45 (ADR 0033 point 8): the Accounting-On of
    ...    the group was sent when the journal was new and acknowledged
    ...    into its metadata; a CP restart within the epoch keeps the
    ...    sessions and sends none, so the server never closes live
    ...    sessions. A server slow to answer can log the one
    ...    Accounting-On more than once: each retransmission carries a
    ...    new Acct-Delay-Time and so a new Identifier (rfc5080 2.2.1),
    ...    so the events are counted (Radius Event Count).
    ${before} =    Radius Event Count    ${freeradius}    Accounting-On
    Should Be Equal As Integers    ${before}    1    the fresh journal sent ${before} Accounting-On
    ${restored} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restored}    60s
    Log Line Present    ${cp}    "msg":"sessions restored"    "count":1
    Wait For Audit Clean    ${cp}    up-lab-1
    Sleep    5s    five seconds in which no Accounting-On may be repeated
    ${after} =    Radius Event Count    ${freeradius}    Accounting-On
    Should Be Equal As Integers    ${after}    ${before}    Accounting-On repeated on the restart
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

*** Keywords ***
Deploy RADIUS Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy RADIUS Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    06-pppoe-radius    ${cover-nodes}
