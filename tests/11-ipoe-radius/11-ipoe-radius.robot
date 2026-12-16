# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 05-ipoe-radius on the CUPS pair against FreeRADIUS 3.2.7
(research/radius.md Exit; ADR 0033): a RADIUS policy whose username is
the access line's remote id and whose password template is the fixture's
Cleartext-Password admits DEV-1 with zero rejects; the Access-Request
carries the IPoE arm (User-Password hidden, no Framed-Protocol, the DSL
Forum pair from option 82); the Accept's Framed-Pool selects the address
and its Session-Timeout rides the context; the Start and the Stop on the
client's RELEASE carry User-Request; a second circuit under a RADIUS
policy without a password template is refused before any packet leaves
(rfc2865 4.1, rule 8a). The IPoE session's counters are bng_ipoe's
(ADR 0036): an Interim-Update carries nonzero counts within one
interval, the Stop carries the final report, a forwarding session
outlives the Accept's Idle-Timeout and a silent one ends with
Idle-Timeout through the routine. The IPv6 half (#203, ADR 0040 point
2): blaster runs dual stack, one Access-Request admits both families,
the Accept's Framed-IPv6-Address, Delegated-IPv6-Prefix and
DNS-Server-IPv6-Address become the IA_NA, the IA_PD and the Reply's DNS
(rfc3162, rfc4818, rfc6911), and the Start carries
Framed-IPv6-Address, Framed-IPv6-Prefix and Delegated-IPv6-Prefix; the
Stop carries the addresses of the family whose RELEASE ended the
session, the other family's released by then (rfc2866 4.1, #347).
The Accept's Framed-IPv6-Prefix /64 is the subscriber's own SLAAC
prefix (rfc8273, ADR 0104): routed to the session, advertised to its
MAC alone, and in the Start and the Stop whichever family ended it.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy RADIUS Lab
Suite Teardown      Destroy RADIUS Lab

*** Variables ***
${lab-name}         osvbng-ipoe-radius
${lab-file}         ${CURDIR}/11-ipoe-radius.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${freeradius}       clab-${lab-name}-freeradius
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${RADIUS_DETAIL}    /var/log/freeradius/radacct/172.31.100.10/detail-*

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

FreeRADIUS Is Ready
    FreeRADIUS Ready    ${freeradius}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

DEV-1 Is Accepted With The Policy's Password And Takes The RADIUS Pool
    [Documentation]    RAD-15, RAD-62 (rfc2865 4.1, rfc2869 5.18;
    ...    research/radius.md "The IPoE password"): the policy's
    ...    template is the User-Password the fixture checks, the
    ...    $remote-id$ username is DEV-1, the Accept's Framed-Pool puts
    ...    the session in 10.1.2.0/24 and no request was rejected.
    # The CP's and the server's logs outlive a lab-sync and an earlier
    # run of the suite on a standing lab, so their lines are counted
    # from here (ADR 0063: a case asserts what it changed).
    ${rejects_before} =    Count Log Lines    ${cp}    "msg":"radius access rejected"
    ${committed_before} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${accepts_before} =    Radius Log Count    ${freeradius}    Sent Access-Accept
    Set Suite Variable    ${committed_before}
    Set Suite Variable    ${accepts_before}
    ${idled_before} =    Count Log Lines    ${cp}    "msg":"idle timeout, session terminated"
    Set Suite Variable    ${idled_before}
    # The server's counters as an earlier run left them; no state at all
    # before the first request of a fresh lab.
    ${had}    ${server} =    Run Keyword And Ignore Error    Server State    ${cp}    g1    172.31.100.20
    ${server_before} =    Evaluate    $server.get('counters', {}) if $had == 'PASS' and isinstance($server, dict) else {}
    Set Suite Variable    ${server_before}
    # The accounting detail is this run's alone: the cases below read
    # its last Stop and count its Stops.
    Docker Exec Should Succeed    ${freeradius}    for f in ${RADIUS_DETAIL}; do if [ -f "$f" ]; then : > "$f"; fi; done
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"radius access accepted"    30s    "username":"DEV-1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2
    Wait For IPv6 Sessions In VPP    ${up1}    1
    Wait For Log Line    ${cp}    "msg":"session committed"    10s    "access_protocol":"IPOE","service_profile":"basic","session_timeout":86400
    ${line} =    Last Log Line    ${cp}    "msg":"dhcp reply","type":5
    ${address} =    Get Regexp Matches    ${line}    "ip":"(10\\.1\\.2\\.\\d+)"    1
    Set Suite Variable    ${address}    ${address}[0]
    ${rejects_now} =    Count Log Lines    ${cp}    "msg":"radius access rejected"
    ${rejects} =    Evaluate    ${rejects_now} - ${rejects_before}
    Should Be Equal As Integers    ${rejects}    0    ${rejects} rejects: the password did not reach the server as the fixture's

The Access-Request Carries The IPoE Arm
    [Documentation]    RAD-6, RAD-15, RAD-24, RAD-60, RAD-64: User-Name
    ...    from the remote id, User-Password hidden and recovered by the
    ...    server, no CHAP attribute and no Framed-Protocol (rfc2865 5.7
    ...    names no value for IPoE), NAS-Port-Type Ethernet, the DSL
    ...    Forum pair from option 82, Message-Authenticator on every
    ...    request.
    FOR    ${attr}    IN    User-Name = "DEV-1"    User-Password = "secret"    NAS-Identifier = "vbng-lab"    NAS-IP-Address = 172.31.100.10
    ...    NAS-Port-Id = "ac-1:100.7"    NAS-Port-Type = Ethernet    Service-Type = Framed-User    ADSL-Agent-Circuit-Id = 0x65746820302f312f313a3130302e37    ADSL-Agent-Remote-Id = 0x4445562d31    Message-Authenticator = 0x
        Log Line Present    ${freeradius}    ${attr}
    END
    FOR    ${absent}    IN    CHAP-Password    Framed-Protocol = PPP    NAS-Port =
        ${n} =    Radius Log Count    ${freeradius}    ${absent}
        Should Be Equal As Integers    ${n}    0    "${absent}" in an IPoE request
    END

The Accept's IPv6 Attributes Become The Session's Address, Prefix And DNS
    [Documentation]    RAD-70 to RAD-72 (rfc3162 2.3, rfc4818 3, rfc6911
    ...    3.1; design/dhcpv6-ipoe.md "RADIUS"): the Accept's static
    ...    Framed-IPv6-Address is the IA_NA address, Delegated-IPv6-
    ...    Prefix the IA_PD, DNS-Server-IPv6-Address the Reply's DNS over
    ...    the profile's list; blaster holds all three and all six flows
    ...    verify (ADR 0042 point 1).
    Wait For Log Line    ${cp}    "msg":"dhcpv6 reply","type":"reply"    30s    "ipv6":"2001:db8:2::100","prefix":"2001:db8:100:aa00::/56"
    ${na} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    Should Start With    ${na}    2001:db8:2::100    IA_NA ${na}
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Should Be Equal    ${pd}    2001:db8:100:aa00::/56    delegated prefix ${pd}
    ${dns} =    Session Info Field    ${subscribers}    1    dhcpv6-dns1
    Should Be Equal    ${dns}    2001:db8::53    the Reply's DNS ${dns} is not the Accept's
    Wait For Traffic Flowing    ${subscribers}    1    flows=6

The Accept's Framed-IPv6-Prefix Is The Subscriber's Own SLAAC Prefix
    [Documentation]    rfc3162 2.3 with rfc8273 (SLA-1, SLA-3, SLA-6;
    ...    ADR 0104): a Framed-IPv6-Prefix shorter than /128 is the /64
    ...    the subscriber is advertised alone, beside its IA_NA address
    ...    and its delegated prefix. The user plane routes it to the
    ...    session and holds an RA link to the subscriber's MAC for it.
    ${sessions} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    Should Match Regexp    ${sessions}    framed[^\n]* 2001:db8:4:1::/64    the prefix is not routed to the session: ${sessions}
    ${links} =    Execute VPP Command    ${up1}    show bng srg ra
    Should Match Regexp    ${links}    ether [0-9a-f:]{17}    no RA link to the subscriber: ${links}
    ${bound} =    State Leaf Or Empty    ${cp}    /subscriber-management/ipoe/statistics/state/counters/slaac-prefixes-bound
    Should Be Equal As Integers    ${bound}    1

One Access-Request Admits Both Families
    [Documentation]    ADR 0040 point 2 (TR-459 6.8.1.5's unified
    ...    session): the DISCOVER's admission is the Solicit's, so the
    ...    fixture saw one Access-Request for DEV-1 and sent one Accept.
    ${accepts_now} =    Radius Log Count    ${freeradius}    Sent Access-Accept
    ${accepts} =    Evaluate    ${accepts_now} - ${accepts_before}
    Should Be Equal As Integers    ${accepts}    1    ${accepts} Accepts for one dual-stack session
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    1    ${committed} sessions committed for one subscriber

A Policy Without A Password Template Refuses The Admission Before Any Packet
    [Documentation]    rfc2865 4.1 under rule 8a: DEV-2's circuit is
    ...    bound to a RADIUS policy with no password template; the
    ...    provider refuses rather than sending a request the standard
    ...    forbids, and FreeRADIUS never sees DEV-2.
    Wait For Log Line    ${cp}    "msg":"dhcpv4 admission refused"    30s    radius/password template is unset
    ${seen} =    Radius Log Count    ${freeradius}    User-Name = "DEV-2"
    Should Be Equal As Integers    ${seen}    0    a request for DEV-2 left the CP
    Sessions Established Should Be    ${subscribers}    1

The Frontend's Counters And The Server's Count The Admission
    [Documentation]    OS-38 (ADR 0044 point 7): the ipoe frontend's
    ...    counters count DEV-1's offer and ack and the DHCPv6 reply,
    ...    the server's state counts the one Access-Request and its
    ...    Accept with no dead-since, the group refused nothing, and the
    ...    policy without a password template counts DEV-2's refusal as
    ...    its own; the frontend's drops list names the refusal by its
    ...    reason, never by the circuit.
    ${counters} =    Counters Of    ${cp}    /subscriber-management/ipoe/statistics/state/counters
    Should Be True    ${counters}[dhcpv4-offers] >= 1 and ${counters}[dhcpv4-acks] >= 1 and ${counters}[dhcpv6-replies] >= 1    ${counters}
    ${server} =    Server State    ${cp}    g1    172.31.100.20
    Should Be Equal    ${server}[address]    172.31.100.20
    Dictionary Should Not Contain Key    ${server}    dead-since    the server is dead: ${server}
    FOR    ${counter}    IN    access-requests    access-accepts
        ${added} =    Evaluate    int($server['counters'][$counter]) - int($server_before.get($counter, 0))
        Should Be Equal As Integers    ${added}    1    ${counter}: ${server}[counters] after ${server_before}
    END
    Dictionary Should Not Contain Key    ${server}[counters]    access-rejects    ${server}[counters]
    ${refused} =    Counter Of    ${cp}    /subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters    refused
    Should Be Equal As Integers    ${refused}    0
    ${refused} =    Counter Of    ${cp}    /subscriber-management/aaa/policies/policy[name=radius-nopass]/radius/state/counters    refused
    Should Be True    ${refused} >= 1    the policy without a password counted no refusal
    ${refused} =    Counter Of    ${cp}    /subscriber-management/aaa/policies/policy[name=radius]/radius/state/counters    refused
    Should Be Equal As Integers    ${refused}    0
    ${dropped} =    Drop Count    ${cp}    /subscriber-management/ipoe    refused: authenticate
    Should Be True    ${dropped} >= 1    the frontend's drops list did not count the refusal

Accounting Start Carries The Session's Identity With Acct-Authentic RADIUS
    [Documentation]    RAD-41 to RAD-49 (rfc2866 4.1, 5.1 to 5.6), with
    ...    the IPv6 arms (rfc3162 2.3, 2.4; rfc4818 3): the IA_NA address
    ...    as Framed-IPv6-Address and as a /128 Framed-IPv6-Prefix, the
    ...    IA_PD as Delegated-IPv6-Prefix. The Start goes at the first
    ...    family's install with the addresses bound then (RAD-43: the
    ...    actual address, never an offered one): the dual-stack client's
    ...    DHCPv6 Reply lands before its DHCPv4 ACK, so the IPv4 address
    ...    reaches the server on the first interim (the case below).
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Start
    FOR    ${attr}    IN    Acct-Session-Id = "sess-ac-1-    Acct-Authentic = RADIUS    NAS-Identifier = "vbng-lab"    NAS-Port-Id = "ac-1:100.7"    User-Name = "DEV-1"
    ...    Framed-IPv6-Address = 2001:db8:2::100    Framed-IPv6-Prefix = 2001:db8:2::100/128    Delegated-IPv6-Prefix = 2001:db8:100:aa00::/56
    ...    Framed-IPv6-Prefix = 2001:db8:4:1::/64
        Radius Detail Should Have    ${freeradius}    ${attr}
    END
    ${ppp} =    Radius Detail Count    ${freeradius}    Framed-Protocol
    Should Be Equal As Integers    ${ppp}    0    Framed-Protocol in an IPoE accounting record
    Wait For Log Line    ${cp}    "msg":"radius accounting acknowledged"    30s    "kind":"Start"

The Session Forwards And bng_ipoe Counts It Both Ways
    [Documentation]    ADR 0036 points 1 and 2: the session's upstream
    ...    passes the circuit's filter and is counted, the downstream
    ...    is encapsulated by the host route's DPO and counted.
    Wait For Traffic Flowing    ${subscribers}    1
    ${rx}    ${tx} =    IPoE Session Counters In VPP    ${up1}    ${address}
    Should Be True    ${rx} > 0 and ${tx} > 0    bng_ipoe counted rx ${rx} tx ${tx}

The Session's Counters Increase In The State Tree
    [Documentation]    ADR 0044 point 4 (OS-7, OS-9, OS-10): under
    ...    accounting the tree's counters are the same fold the interim
    ...    carries, pushed on the profile's 10 s stats-interval ahead of
    ...    the 60 s interim, with the collection time as the
    ...    Notification's timestamp; the accounting block shows the
    ...    lifecycle the RADIUS detail file records.
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    Length Should Be    ${ids}    1
    ${state} =    Subscriber State    ${cp}    ${ids}[0]
    ${accounting} =    Subscriber Block    ${state}    accounting
    Should Be Equal    ${accounting}[state]    STARTED
    Should Contain    ${accounting}[session-id]    sess-ac-1-
    Should Be Equal    ${accounting}[username]    DEV-1
    Should Be Equal As Integers    ${accounting}[interim-interval]    60
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Counters    ${cp}    ${ids}[0]
    ${counters}    ${ts} =    Subscriber Counters    ${cp}    ${ids}[0]
    Should Be Equal As Integers    ${ts}    ${counters}[collected-at]    the Notification is stamped ${ts}, the block was collected at ${counters}[collected-at]
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Counters Should Exceed    ${cp}    ${ids}[0]    ${counters}[in-packets]    ${counters}[collected-at]

An Interim-Update Carries Nonzero Counters Within One Interval
    [Documentation]    RAD-47, RAD-54, RAD-78 (rfc2869 2.1; TR-459 R-96,
    ...    4.5.46): the UP pushes bng_ipoe's counters on the entity's
    ...    period and the core sends the interim from them on its own
    ...    timer, the first within 60 s plus 10 percent; input is what
    ...    the subscriber sent (10 pps), output what reached it, both
    ...    nonzero. The session has forwarded past its 40 s Idle-Timeout
    ...    by now, which is the first half of the idle case.
    Wait For Radius Detail    ${freeradius}    Acct-Status-Type = Interim-Update    90s
    FOR    ${attr}    IN    Acct-Input-Octets    Acct-Output-Octets    Acct-Input-Packets    Acct-Output-Packets    Acct-Session-Time
        ${max} =    Radius Detail Max    ${freeradius}    ${attr}
        Should Be True    ${max} > 0    ${attr} stayed zero across the interims
    END
    # The IPv4 address bound after the Start rides the interim (RAD-54),
    # beside the IPv6 arms the Start carried.
    ${v4} =    Radius Detail Last    ${freeradius}    Interim-Update    Framed-IP-Address
    Should Start With    ${v4}    10.1.2.    the interim's Framed-IP-Address is ${v4}
    Sessions Established Should Be    ${subscribers}    1
    ${idled_now} =    Count Log Lines    ${cp}    "msg":"idle timeout, session terminated"
    ${idled} =    Evaluate    ${idled_now} - ${idled_before}
    Should Be Equal As Integers    ${idled}    0    a forwarding session was idled out

The Client's Release Sends A Stop With Cause User-Request And The Final Counters
    [Documentation]    RAD-50, RAD-79 (rfc2866 5.10; TR-459 R-100,
    ...    R-101; ADR 0033 point 5): the RELEASE ends the session
    ...    through the one routine, the context is STOP_PENDING, the
    ...    active member's final report drives the Stop with
    ...    User-Request and at least the last interim's cumulative, and
    ...    the acknowledgement deletes the record. blaster sends the
    ...    DHCPv4 and DHCPv6 RELEASEs within a millisecond, in either
    ...    order: the first narrows the session to the other family and
    ...    the second ends it (ADR 0040 point 2), so the Stop carries the
    ...    addresses of the family released last and none of the other's,
    ...    which the user no longer holds (rfc2866 4.1: the address of
    ...    the user; #347). The other family's addresses rode the Start
    ...    and the interims, the cases above.
    ${interim} =    Radius Detail Max    ${freeradius}    Acct-Input-Octets
    Stop BNG Blaster    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"dhcp release"    30s
    Wait For Log Line    ${cp}    "msg":"dhcpv6 release"    30s
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    30s
    Wait For Radius Detail    ${freeradius}    Acct-Terminate-Cause = User-Request
    Radius Detail Should Have    ${freeradius}    Acct-Status-Type = Stop
    ${session} =    Radius Detail Last    ${freeradius}    Stop    Acct-Session-Id
    Should Contain    ${session}    sess-ac-1-
    ${last} =    Family Released Last    ${cp}
    ${v4} =    Radius Detail Last    ${freeradius}    Stop    Framed-IP-Address
    IF    '${last}' == 'ipv4'
        Should Start With    ${v4}    10.1.2.    the Stop after the DHCPv4 RELEASE carries Framed-IP-Address ${v4}
    ELSE
        Should Be Empty    ${v4}    the Stop names ${v4}, released before the DHCPv6 RELEASE ended the session
    END
    # The SLAAC /64 has no lease of its own and is the session's to its
    # end, whichever family ended it (ADR 0104 point 4): the last
    # Framed-IPv6-Prefix of the Stop, after the IA_NA's /128 if any.
    ${slaac} =    Radius Detail Last    ${freeradius}    Stop    Framed-IPv6-Prefix
    Should Be Equal    ${slaac}    2001:db8:4:1::/64    the Stop's SLAAC prefix
    FOR    ${attr}    IN    Framed-IPv6-Address    Delegated-IPv6-Prefix
        ${v} =    Radius Detail Last    ${freeradius}    Stop    ${attr}
        IF    '${last}' == 'ipv6'
            Should Not Be Empty    ${v}    the Stop after the DHCPv6 RELEASE carries no ${attr}
        ELSE
            Should Be Empty    ${v}    the Stop carries ${attr} ${v}, released before the DHCPv4 RELEASE ended the session
        END
    END
    Wait For IPv6 Sessions Gone From VPP    ${up1}
    ${stop} =    Radius Detail Last    ${freeradius}    Stop    Acct-Input-Octets
    Should Be True    ${stop} >= ${interim}    the Stop reported ${stop} octets, the last interim ${interim}
    ${baseline} =    Count Log Lines    ${cp}    "msg":"accounting stop without the final report
    Should Be Equal As Integers    ${baseline}    0    the Stop went from the baseline, not the final report
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2

A Silent Session Ends With Idle-Timeout
    [Documentation]    rfc2865 5.28, ADR 0033 point 9, ADR 0036 point 7:
    ...    DEV-1 comes back under the same Accept (Idle-Timeout 40);
    ...    with its session traffic stopped the active member's reports
    ...    show no packets moving and the session ends through the
    ...    routine with Idle Timeout, the Stop saying so.
    ${committed} =    Count Log Lines    ${cp}    "msg":"session committed"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"session committed"    ${committed}    30s
    Log Line Present    ${cp}    "msg":"session committed"    "idle_timeout":40
    Wait For Traffic Flowing    ${subscribers}    1
    ${idled} =    Count Log Lines    ${cp}    "msg":"idle timeout, session terminated"
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-traffic-stop
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait For New Log Line    ${cp}    "msg":"idle timeout, session terminated"    ${idled}    120s
    Wait For Radius Detail    ${freeradius}    Acct-Terminate-Cause = Idle-Timeout    30s
    ${stops} =    Radius Event Count    ${freeradius}    Stop
    Should Be Equal As Integers    ${stops}    2    ${stops} Stops for the two sessions
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2
    Stop BNG Blaster    ${subscribers}

*** Keywords ***
Deploy RADIUS Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Family Released Last
    [Documentation]    ipv4 or ipv6: whose RELEASE the CP handled last.
    ...    The frontend logs each under the key's lock before the narrow
    ...    or the ending, so the log's order is the session's.
    [Arguments]    ${cp}
    ${rc}    ${line} =    Run And Return Rc And Output
    ...    docker logs ${cp} 2>&1 | grep -E '"msg":"dhcp(v6)? release"' | tail -1
    ${last} =    Set Variable If    '"msg":"dhcpv6 release"' in $line    ipv6    ipv4
    RETURN    ${last}

Destroy RADIUS Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    11-ipoe-radius    ${cover-nodes}
