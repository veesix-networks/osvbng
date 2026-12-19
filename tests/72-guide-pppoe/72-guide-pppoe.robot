# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The PPPoE guide (docs/guides/pppoe.md), run as an operator would follow
it: the configuration is the one the page prints, committed with the
commands under it, and every case is a claim the page makes, read
through the CLI commands its "Check it works" names. bngblaster is
user1 on the guide's circuit, by CHAP, by PAP and with a wrong
password, and the core behind 10.100.0.2.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../guides.robot

Suite Setup         Deploy Guide Lab
Suite Teardown      Destroy Guide Lab

*** Variables ***
${lab-name}         osvbng-guide-pppoe
${lab-file}         ${CURDIR}/72-guide-pppoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${counters}         /subscriber-management/pppoe/statistics/state/counters

@{seeds}            1    2    3

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    [Documentation]    "Commit it whole": configure, set / with the
    ...    page's document, commit, on a box with nothing in it.
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    pppoe    PPPoE

The User Plane Is Associated And Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

A CHAP Client Comes Online Dual Stack
    [Documentation]    "The session is PPPOE, ESTABLISHED, username
    ...    user1, with its IPv4 address. Under pppoe it shows the PPPoE
    ...    session id, the authentication protocol and ACCEPTED, both
    ...    MRUs, ipcp-opened and ipv6cp-opened true, and both IPv6CP
    ...    interface identifiers; under ipv6-lease/ia-pd the delegated
    ...    /56." CHAP is what the profile asks for first; our interface
    ...    identifier is the one derived from the group's virtual MAC,
    ...    02:00:5e:00:01:01.
    ${before} =    Run CLI    ${cp}    show    ${counters}
    Set Suite Variable    ${before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][access-protocol]    PPPOE
    Should Be Equal    ${rows}[0][status]    ESTABLISHED
    Should Be Equal    ${rows}[0][username]    user1
    Should Be Equal    ${rows}[0][ipv4-address]    10.1.1.10
    Set Suite Variable    ${id}    ${rows}[0][id]
    Set Suite Variable    ${established}    ${rows}[0][established-at]
    ${entry} =    Wait Until Keyword Succeeds    20s    1s    Entry With The Delegated Prefix
    Should Match Regexp    ${entry}    (?m)^ {4}session-id: [1-9]\\d*$
    Shown Leaf Should Be    ${entry}    authentication-protocol    CHAP
    Shown Leaf Should Be    ${entry}    authentication-outcome    ACCEPTED
    Shown Leaf Should Be    ${entry}    local-mru    1492
    Shown Leaf Should Be    ${entry}    peer-mru    1492
    Shown Leaf Should Be    ${entry}    ipcp-opened    true
    Shown Leaf Should Be    ${entry}    ipv6cp-opened    true
    Shown Leaf Should Be    ${entry}    local-interface-id    00005efffe000101
    Should Match Regexp    ${entry}    (?m)^ {4}peer-interface-id: [0-9a-f]{16}$

The Pools And The PPPoE Counters Follow The Session
    [Documentation]    "homes-slaac and homes-pd each show one
    ...    allocated. The PPPoE counters show the PADO and PADS sent,
    ...    sessions-installed, ipv6cp-opened and the DHCPv6 Reply over
    ...    PPP." The IPv4 address is the pool's first, 10.1.1.10.
    Pool Shown Should Hold    ${cp}    homes    1    89
    Pool Shown Should Hold    ${cp}    homes-slaac    1
    Pool Shown Should Hold    ${cp}    homes-pd    1
    ${now} =    Run CLI    ${cp}    show    ${counters}
    Shown Counters Should Have Added    ${before}    ${now}    pado-sent    1    pads-sent    1
    ...    sessions-installed    1    ipv6cp-opened    1    dhcpv6-replies    some

The Session's Traffic Forwards Both Ways In Both Families
    [Documentation]    The diagram's core is reached from the IPv4
    ...    address, the SLAAC address and the delegated prefix, and
    ...    back: six flows.
    Wait For Traffic Flowing    ${subscribers}    1    flows=6

The Echoes Keep The Session
    [Documentation]    "The user plane answers and sends the LCP
    ...    echoes": an Echo-Request every 5 seconds and the session
    ...    ended after 3 unanswered, and the client ends it the same
    ...    way after its own. Past that long the session is the one
    ...    that came up, never renegotiated.
    Wait Until Keyword Succeeds    15s    1s    Session Is Older Than    15
    ${rows} =    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][established-at]    ${established}    the session was re-established
    Verify No Session Flaps    ${subscribers}

The Client's Terminate-Request Ends The Session
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0
    Pool Shown Should Hold    ${cp}    homes    0    90
    Pool Shown Should Hold    ${cp}    homes-slaac    0
    Pool Shown Should Hold    ${cp}    homes-pd    0

A Client That Asks For PAP Gets PAP
    [Documentation]    "authentication is left at CHAP_THEN_PAP: CHAP
    ...    is requested, and a client that asks for PAP gets PAP."
    Start BNG Blaster In Background    ${subscribers}    /config/config-pap.json
    Wait For Sessions Established    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    ${entry} =    Subscriber Entry    ${cp}    ${rows}[0][id]
    Shown Leaf Should Be    ${entry}    username    user1
    Shown Leaf Should Be    ${entry}    authentication-protocol    PAP
    Shown Leaf Should Be    ${entry}    authentication-outcome    ACCEPTED
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0

A Wrong Password Is Refused And Nothing Is Installed
    [Documentation]    "A wrong password is refused at authentication
    ...    and nothing is installed": no entry, no address bound, no
    ...    session installed.
    ${before} =    Run CLI    ${cp}    show    ${counters}
    ${refusals} =    Count Log Lines    ${cp}    "msg":"pppoe admission refused"
    Start BNG Blaster In Background    ${subscribers}    /config/config-wrong-password.json
    Wait For New Log Line    ${cp}    "msg":"pppoe admission refused"    ${refusals}    30s
    Sessions Established Should Be    ${subscribers}    0
    Subscribers Shown Should Be    ${cp}    0
    Pool Shown Should Hold    ${cp}    homes    0    90
    ${now} =    Run CLI    ${cp}    show    ${counters}
    Shown Counters Should Have Added    ${before}    ${now}    sessions-installed    0
    Stop BNG Blaster    ${subscribers}

An Engineer Typing It A Step At A Time Ends Where The Guide Does
    [Tags]    engineer
    An Engineer Ends Where The Guide Does    ${cp}    pppoe    ${CURDIR}/walk.txt

An Engineer Who Mistypes, Asks, Discards And Commits Out Of Turn Ends There Too
    [Documentation]    Three engineers, a seed each: the suite's seeds.
    [Tags]    engineer    slow
    FOR    ${seed}    IN    @{seeds}
        An Engineer Ends Where The Guide Does    ${cp}    pppoe    ${CURDIR}/walk.txt    ${seed}
    END

The Box The Engineer Built Serves Its Subscriber
    [Tags]    engineer
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0
*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    72-guide-pppoe    ${cover-nodes}

Entry With The Delegated Prefix
    [Documentation]    The entry once DHCPv6 inside the session has
    ...    delegated the /56, which follows IPv6CP by a moment.
    ${entry} =    Subscriber Entry    ${cp}    ${id}
    Should Match Regexp    ${entry}    (?m)^ {4}ia-pd\\n {6}address: 2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56\\n {6}pool: homes-pd$
    RETURN    ${entry}

Session Is Older Than
    [Arguments]    ${seconds}
    ${age} =    Evaluate    (datetime.datetime.now(datetime.timezone.utc) - datetime.datetime.fromisoformat($established[:26] + '+00:00')).total_seconds()    modules=datetime
    Should Be True    ${age} > ${seconds}    the session is ${age} s old
