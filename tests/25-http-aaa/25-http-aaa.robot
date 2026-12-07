# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The HTTP AAA provider on the CUPS pair (research/http-aaa.md Exit; ADR
0054; design/http-aaa.md The lab): the 11 topology with the scripted
AAA server in FreeRADIUS's place, serving https from the committed
fixture CA and requiring the bearer token. An HTTP policy whose
username is the access line's remote id admits DEV-1 from the server's
reply (the api pool, the session timeout, the IPv6 address, prefix and
DNS, a Class, an accounting username), the request document carries
the IPoE arm with nothing node-local, DEV-2 is rejected by the server
and refused by name, the endpoint's counters count both; a wrong token
is refused as unauthorized with no dead marking; the server stopped
marks the endpoint dead and admissions are refused at once, the server
back returns it to service by the next attempt; the start, an interim
with nonzero counters and the stop with cause User-Request and the
final counters reach the server as records through the ADR 0033
lifecycle with authentic remote; a session survives a CP restart with
its accounting continuing and a stop pending across the restart is
delivered after it with its delay (rule 10).

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot
Resource            ../httpaaa.robot

Suite Setup         Deploy HTTP AAA Lab
Suite Teardown      Destroy HTTP AAA Lab

*** Variables ***
${lab-name}         osvbng-http-aaa
${lab-file}         ${CURDIR}/25-http-aaa.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${aaa}              clab-${lab-name}-aaa
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${endpoint}         oss
${policy-path}      /subscriber-management/aaa/policies/policy

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The AAA Server Is Ready
    AAA Server Ready    ${aaa}

Configuration Commits Over gNMI
    [Documentation]    The endpoint with its base url, the NAS identity,
    ...    the bearer token and the fixture CA as PEM in the tree (ADR
    ...    0054 points 2 and 5), two HTTP policies: one accounting to the
    ...    same endpoint, one authenticating only.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

DEV-1 Is Accepted By The Endpoint And Takes The Reply's Pool
    [Documentation]    HTA-7, HTA-19 (ADR 0054 point 1): one POST over
    ...    TLS validated against the configured CA, the reply's accept
    ...    read onto the AuthResult: the api pool puts the session in
    ...    10.1.2.0/24, the session timeout rides the context, the
    ...    admission is dual stack.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"http aaa accepted"    30s    "username":"DEV-1"
    Wait For Sessions Established    ${subscribers}    1
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2
    Wait For IPv6 Sessions In VPP    ${up1}    1
    Wait For Log Line    ${cp}    "msg":"session committed"    10s    "access_protocol":"IPOE","service_profile":"basic","session_timeout":86400
    ${line} =    Last Log Line    ${cp}    "msg":"dhcp reply","type":5
    ${address} =    Get Regexp Matches    ${line}    "ip":"(10\\.1\\.2\\.\\d+)"    1
    Set Suite Variable    ${address}    ${address}[0]

The Request Document Carries The IPoE Arm
    [Documentation]    HTA-27, HTA-8, HTA-3 (design/http-aaa.md POST
    ...    /authenticate): version 1, the NAS identity, the policy, the
    ...    username from the remote id, the protocol, the circuit, the
    ...    MAC and the tags, the evidence with the access line's pair, the
    ...    Acct-Session-Id; no credentials (DHCP carries none and no
    ...    placeholder is invented), no subscriber profile, nothing
    ...    node-local. The server took it with the token, so the
    ...    Authorization header was there (it refuses without).
    ${doc} =    Last AAA Document    ${aaa}    AUTH    "username": "DEV-1"
    Should Be Equal As Integers    ${doc}[version]    1
    Should Be Equal    ${doc}[nas_identifier]    osvbng-lab
    Should Be Equal    ${doc}[policy]    http
    Should Be Equal    ${doc}[access_protocol]    IPOE
    Should Be Equal    ${doc}[circuit]    ac-1
    Should Be Equal As Integers    ${doc}[outer_vlan]    100
    Should Be Equal As Integers    ${doc}[inner_vlan]    7
    Should Be Equal    ${doc}[evidence][remote_id]    DEV-1
    Should Start With    ${doc}[evidence][circuit_id]    eth 0/1/1:100.7
    Should Start With    ${doc}[acct_session_id]    sess-ac-1-
    Should Match Regexp    ${doc}[client_mac]    ^[0-9a-f:]{17}$
    FOR    ${absent}    IN    credentials    subscriber_profile    user_plane    interface    nas_port
        Dictionary Should Not Contain Key    ${doc}    ${absent}    the document carries ${absent}
    END

The Reply's IPv6 Fields Become The Session's Address, Prefix And DNS
    [Documentation]    HTA-17 (design/http-aaa.md): ipv6_address is the
    ...    IA_NA, delegated_prefix the IA_PD, ipv6_dns_servers the Reply's
    ...    DNS over the profile's list; the unknown field the server
    ...    added is counted and skipped (HTA-16's stance), never a
    ...    refusal.
    Wait For Log Line    ${cp}    "msg":"dhcpv6 reply","type":"reply"    30s    "ipv6":"2001:db8:2::100","prefix":"2001:db8:100:aa00::/56"
    ${na} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    Should Start With    ${na}    2001:db8:2::100    IA_NA ${na}
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Should Be Equal    ${pd}    2001:db8:100:aa00::/56    delegated prefix ${pd}
    ${dns} =    Session Info Field    ${subscribers}    1    dhcpv6-dns1
    Should Be Equal    ${dns}    2001:db8::53    the Reply's DNS ${dns} is not the reply's
    ${dropped} =    Drop Count    ${cp}    /subscriber-management/aaa/http    unknown reply field ignored
    Should Be True    ${dropped} >= 1    the vendor's extra field was not counted
    Wait For Traffic Flowing    ${subscribers}    1    flows=6

DEV-2 Is Rejected By The Server And Refused By Name
    [Documentation]    HTA-7, HTA-28 (rule 8a): accept false is the
    ...    server's verdict, the admission is refused with the server's
    ...    reason and nothing is admitted with defaults; the server saw
    ...    DEV-2's document and the policy without accounting counted no
    ...    refusal of its own (a reject is the server's, not the policy's).
    Wait For Log Line    ${cp}    "msg":"http aaa rejected"    30s    "username":"DEV-2"
    Log Line Present    ${cp}    "msg":"http aaa rejected"    unknown subscriber
    Wait For Log Line    ${cp}    "msg":"dhcpv4 admission refused"    10s    rejected: unknown subscriber
    ${seen} =    AAA Document Count    ${aaa}    AUTH    "username": "DEV-2"
    Should Be True    ${seen} >= 1    the server never saw DEV-2
    Sessions Established Should Be    ${subscribers}    1

The Endpoint's Counters Count The Admissions
    [Documentation]    OS-38 (ADR 0044 point 7): the endpoint's state
    ...    counts the authenticate documents, the accept and the reject,
    ...    with no dead-since; the policies refused nothing (the reject is
    ...    counted on the endpoint alone).
    ${state} =    Endpoint State    ${cp}    ${endpoint}
    Should Be Equal    ${state}[url]    https://172.31.100.20:8443/v1
    Should Be Equal    ${state}[token]    lab-token    the state view's token is not the applied one: ${state}
    ${leaked} =    Count Log Lines    ${cp}    lab-token
    Should Be Equal As Integers    ${leaked}    0    the token reached the log (HTA-13)
    Dictionary Should Not Contain Key    ${state}    dead-since    the endpoint is dead: ${state}
    Should Be True    ${state}[counters][authenticate-requests] >= 2    ${state}[counters]
    Should Be True    ${state}[counters][accepts] >= 1    ${state}[counters]
    Should Be True    ${state}[counters][rejects] >= 1    ${state}[counters]
    FOR    ${absent}    IN    unauthorized    failures    timeouts    transport-errors
        Dictionary Should Not Contain Key    ${state}[counters]    ${absent}    ${state}[counters]
    END
    ${refused} =    Counter Of    ${cp}    ${policy-path}\[name=http]/http/state/counters    refused
    Should Be Equal As Integers    ${refused}    0
    ${refused} =    Counter Of    ${cp}    ${policy-path}\[name=http-noacct]/http/state/counters    refused
    Should Be Equal As Integers    ${refused}    0

Accounting Start Is Received With Authentic Remote
    [Documentation]    HTA-26 (ADR 0033 point 4; ADR 0054 point 4): the
    ...    start document leaves at Commit through the lifecycle and the
    ...    endpoint's 200 acknowledges it: version 1, the event, the
    ...    Acct-Session-Id, the accounting username the reply gave,
    ...    authentic remote (rfc2866 5.6), the Class echoed, the NAS
    ...    identity, the IPv6 address and prefix bound, no counters.
    Wait For AAA Record    ${aaa}    start
    Wait For Log Line    ${cp}    "msg":"http aaa accounting acknowledged"    30s    "event":"start"
    ${doc} =    Last AAA Document    ${aaa}    ACCT    "event": "start"
    Should Be Equal As Integers    ${doc}[version]    1
    Should Start With    ${doc}[acct_session_id]    sess-ac-1-
    Should Be Equal    ${doc}[username]    dev-1@lab
    Should Be Equal    ${doc}[authentic]    remote
    Should Be Equal    ${doc}[nas_identifier]    osvbng-lab
    Should Be Equal    ${doc}[policy]    http
    Should Be Equal    ${doc}[class]    ${{ ['bGFi'] }}
    Should Be Equal    ${doc}[ipv6_address]    2001:db8:2::100
    Should Be Equal    ${doc}[delegated_prefix]    2001:db8:100:aa00::/56
    Should Be Equal    ${doc}[evidence][remote_id]    DEV-1
    Dictionary Should Not Contain Key    ${doc}    input_octets    the start carries counters
    Dictionary Should Not Contain Key    ${doc}    terminate_cause    the start carries a cause
    Set Suite Variable    ${acct}    ${doc}[acct_session_id]
    ${ids} =    Subscriber IDs Over gNMI    ${cp}
    ${state} =    Subscriber State    ${cp}    ${ids}[0]
    ${accounting} =    Subscriber Block    ${state}    accounting
    Should Be Equal    ${accounting}[state]    STARTED
    Should Be Equal    ${accounting}[username]    dev-1@lab

The Session Forwards And bng_ipoe Counts It Both Ways
    [Documentation]    ADR 0036 points 1 and 2, the counters the interim
    ...    folds.
    Wait For Traffic Flowing    ${subscribers}    1
    ${rx}    ${tx} =    IPoE Session Counters In VPP    ${up1}    ${address}
    Should Be True    ${rx} > 0 and ${tx} > 0    bng_ipoe counted rx ${rx} tx ${tx}

An Interim Carries Nonzero Counters Within One Interval
    [Documentation]    HTA-25 (TR-459 R-96, R-99; ADR 0033 point 6): the
    ...    core's timer sends the interim from the UP's reports, the
    ...    first within 60 s plus 10 percent; input is what the subscriber
    ...    sent, output what reached it, both nonzero, the session time
    ...    counted; the IPv4 address bound after the start rides it.
    Wait For AAA Record    ${aaa}    interim    90s
    FOR    ${field}    IN    input_octets    output_octets    input_packets    output_packets    session_time
        ${max} =    AAA Record Max    ${aaa}    ${field}
        Should Be True    ${max} > 0    ${field} stayed zero across the interims
    END
    ${v4} =    AAA Record Last    ${aaa}    interim    ipv4_address
    Should Start With    ${v4}    10.1.2.    the interim's ipv4_address is ${v4}
    Sessions Established Should Be    ${subscribers}    1

A Wrong Token Is Refused As Unauthorized With No Dead Marking
    [Documentation]    HTA-5 (rfc9110 15.5.2; ADR 0054 point 3): with the
    ...    token changed by a gNMI Set the server answers 401, DEV-2's
    ...    next attempt is refused as the endpoint's credentials, counted
    ...    unauthorized and on the policy, the endpoint stays live; the
    ...    token restored, the next attempt is answered again.
    ${unauthorized} =    Count Log Lines    ${cp}    "msg":"http aaa credentials refused by the endpoint"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/wrong-token.json
    Wait For New Log Line    ${cp}    "msg":"http aaa credentials refused by the endpoint"    ${unauthorized}    60s
    Log Line Present    ${cp}    "msg":"http aaa credentials refused by the endpoint"    "status":401
    ${state} =    Endpoint State    ${cp}    ${endpoint}
    Should Be True    ${state}[counters][unauthorized] >= 1    ${state}[counters]
    Dictionary Should Not Contain Key    ${state}    dead-since    a 401 marked the endpoint dead: ${state}
    ${refused} =    Counter Of    ${cp}    ${policy-path}\[name=http-noacct]/http/state/counters    refused
    Should Be True    ${refused} >= 1    the policy did not count the refusal
    ${denied} =    AAA Document Count    ${aaa}    DENY    unauthorized
    Should Be True    ${denied} >= 1    the server saw no unauthorized request
    ${rejected} =    Count Log Lines    ${cp}    "msg":"http aaa rejected"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/right-token.json
    Wait For New Log Line    ${cp}    "msg":"http aaa rejected"    ${rejected}    60s

The Server Stopped Refuses By Name And Marks The Endpoint Dead
    [Documentation]    ADR 0054 point 3 (HTA-6): the server stopped, the
    ...    next attempt fails at the transport and marks the endpoint
    ...    dead; within the dead time every admission is refused at once
    ...    by name with no request, counted on the policy, and
    ...    dead-since is set.
    ${refused} =    Counter Of    ${cp}    ${policy-path}\[name=http-noacct]/http/state/counters    refused
    Stop AAA Server    ${aaa}
    Wait For Log Line    ${cp}    "msg":"http aaa authenticate failed"    60s
    Wait For Log Line    ${cp}    "msg":"dhcpv4 admission refused"    30s    endpoint oss is dead
    Endpoint Should Be Dead    ${cp}    ${endpoint}
    ${state} =    Endpoint State    ${cp}    ${endpoint}
    # A stopped container leaves the bridge: the dial fails at once
    # (refused) or waits out ARP (a timeout); either is the failure.
    ${failed} =    Evaluate    int($state['counters'].get('transport-errors', 0)) + int($state['counters'].get('timeouts', 0))
    Should Be True    ${failed} >= 1    ${state}[counters]
    ${now} =    Counter Of    ${cp}    ${policy-path}\[name=http-noacct]/http/state/counters    refused
    Should Be True    ${now} > ${refused}    the policy did not count the refusals while dead
    Sessions Established Should Be    ${subscribers}    1

The Server Back Returns The Endpoint To Service By The Next Attempt
    [Documentation]    ADR 0054 point 3: after the dead time the next
    ...    admission is the probe; the server back, its reply clears
    ...    dead-since and DEV-2 is answered (and rejected) again; the
    ...    interims that failed meanwhile are acknowledged on the
    ...    backoff.
    ${rejected} =    Count Log Lines    ${cp}    "msg":"http aaa rejected"
    ${acked} =    Count Log Lines    ${cp}    "msg":"http aaa accounting acknowledged"
    Start AAA Server    ${aaa}
    Wait For Log Line    ${cp}    "msg":"http aaa endpoint alive"    90s
    Wait For New Log Line    ${cp}    "msg":"http aaa rejected"    ${rejected}    60s
    Endpoint Should Be Alive    ${cp}    ${endpoint}
    Wait For New Log Line    ${cp}    "msg":"http aaa accounting acknowledged"    ${acked}    120s
    Sessions Established Should Be    ${subscribers}    1

The Client's Release Sends A Stop With Cause User-Request And The Final Counters
    [Documentation]    HTA-23, HTA-24 (TR-459 R-100, R-101; ADR 0033
    ...    point 5): the RELEASE ends the session through the one
    ...    routine, the active member's final report drives the stop
    ...    with USER_REQUEST and at least the last interim's cumulative,
    ...    and the acknowledgement deletes the record.
    ${interim} =    AAA Record Max    ${aaa}    input_octets
    Stop BNG Blaster    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"dhcp release"    30s
    Wait For Log Line    ${cp}    "msg":"accounting stop acknowledged"    60s
    Wait For AAA Record    ${aaa}    stop
    ${cause} =    AAA Record Last For    ${aaa}    ${acct}    stop    terminate_cause
    Should Be Equal    ${cause}    USER_REQUEST
    ${stop} =    AAA Record Last For    ${aaa}    ${acct}    stop    input_octets
    Should Be True    ${stop} >= ${interim}    the stop reported ${stop} octets, the last interim ${interim}
    ${baseline} =    Count Log Lines    ${cp}    "msg":"accounting stop without the final report
    Should Be Equal As Integers    ${baseline}    0    the stop went from the baseline, not the final report
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2
    Wait For IPv6 Sessions Gone From VPP    ${up1}

A Session Survives A CP Restart With Its Accounting Continuing
    [Documentation]    Rule 10 (ADR 0026; ADR 0033 point 6): DEV-1 back
    ...    under a new Acct-Session-Id, the CP restarted with the session
    ...    established, the restored CP replays the context and sends
    ...    nothing anew for a STARTED session; the interims continue after
    ...    the restart with the same id.
    ${starts} =    AAA Record Count    ${aaa}    start
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    60s    2s
    ...    AAA Record Count Should Exceed    start    ${starts}
    ${doc} =    Last AAA Document    ${aaa}    ACCT    "event": "start"
    Set Suite Variable    ${acct2}    ${doc}[acct_session_id]
    Should Not Be Equal    ${acct2}    ${acct}    the second session reused the Acct-Session-Id
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored","count":1
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    ${interims} =    AAA Record Count    ${aaa}    interim
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored","count":1    ${restores}    60s
    Wait For New Audit Clean    ${cp}    ${audits}    90s
    Sessions Established Should Be    ${subscribers}    1
    Wait Until Keyword Succeeds    120s    2s
    ...    AAA Record Count Should Exceed    interim    ${interims}
    ${id} =    AAA Record Last    ${aaa}    interim    acct_session_id
    Should Be Equal    ${id}    ${acct2}    the interim after the restart is for ${id}
    ${now} =    AAA Record Count    ${aaa}    start
    ${want} =    Evaluate    int($starts) + 1
    Should Be Equal As Integers    ${now}    ${want}    a restored STARTED session sent a start anew

A Stop Pending Across A CP Restart Is Delivered After It
    [Documentation]    HTA-26 (ADR 0033 point 5, RS-12): the server
    ...    stopped before the RELEASE, the stop cannot be acknowledged and
    ...    the context stays STOP_PENDING; the CP restarted hands the
    ...    pending stop to the provider again; the server back, the stop
    ...    arrives with its cause, the counters and a delay grown from
    ...    the ending.
    ${acked} =    Count Log Lines    ${cp}    "msg":"accounting stop acknowledged"
    Stop AAA Server    ${aaa}
    Stop BNG Blaster    ${subscribers}
    Wait For Log Line    ${cp}    "msg":"dhcp release"    30s
    Wait For Log Line    ${cp}    "msg":"http aaa accounting retry scheduled"    60s    "event":"stop"
    Wait For Sessions Gone From VPP    ${up1}    prefix=10.1.2
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    Start AAA Server    ${aaa}
    Wait For New Log Line    ${cp}    "msg":"accounting stop acknowledged"    ${acked}    120s
    ${cause} =    AAA Record Last For    ${aaa}    ${acct2}    stop    terminate_cause
    Should Be Equal    ${cause}    USER_REQUEST
    ${delay} =    AAA Record Last For    ${aaa}    ${acct2}    stop    delay
    Should Be True    ${delay} > 0    the stop after the restart carries no delay
    Wait Until Keyword Succeeds    30s    2s
    ...    No Subscribers Over gNMI    ${cp}

*** Keywords ***
Deploy HTTP AAA Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

AAA Record Count Should Exceed
    [Arguments]    ${event}    ${previous}
    ${n} =    AAA Record Count    ${aaa}    ${event}
    Should Be True    ${n} > ${previous}    no new ${event} record (still ${n})

Destroy HTTP AAA Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    25-http-aaa    ${cover-nodes}
