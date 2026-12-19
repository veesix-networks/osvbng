# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The IPoE guide (docs/guides/ipoe.md), run as an operator would follow
it: the configuration is the one the page prints, committed with the
commands under it, and every case is a claim the page makes, read
through the CLI commands its "Check it works" names. bngblaster is the
two subscribers on the guide's one circuit, DEV-1 and DEV-2 by their
option 82 remote id, and the core behind 10.100.0.2.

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
${lab-name}         osvbng-guide-ipoe
${lab-file}         ${CURDIR}/71-guide-ipoe.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${counters}         /subscriber-management/ipoe/statistics/state/counters

@{seeds}            1    2    3

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    [Documentation]    "Commit it whole": configure, set / with the
    ...    page's document, commit, on a box with nothing in it.
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    ipoe    IPoE

The User Plane Is Associated And Applied The Configuration
    [Documentation]    "up-1 shows associated true and last-audit-clean
    ...    true, and every component's last-diff-size is 0."
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

The Enabled User Comes Online In One Dual-Stack Session
    [Documentation]    "The entry is IPOE, ESTABLISHED, on circuit
    ...    olt1, username DEV-1, with its IPv4 address, ipv4-lease,
    ...    ipv6-lease/ia-na and ipv6-lease/ia-pd, the option 82 remote
    ...    id under dhcpv4": one row in `show subscribers` for the two
    ...    clients on the circuit, and the entry's own tree.
    ${before} =    Run CLI    ${cp}    show    ${counters}
    Set Suite Variable    ${before}
    ${refused_before} =    Count Log Lines    ${cp}    "msg":"dhcpv4 admission refused"    local user \\"DEV-2\\" is disabled
    Set Suite Variable    ${refused_before}
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][access-protocol]    IPOE
    Should Be Equal    ${rows}[0][status]    ESTABLISHED
    Should Be Equal    ${rows}[0][circuit]    olt1
    Should Be Equal    ${rows}[0][username]    DEV-1
    Should Be Equal    ${rows}[0][ipv4-address]    10.1.1.10
    Set Suite Variable    ${id}    ${rows}[0][id]
    ${entry} =    Subscriber Entry    ${cp}    ${id}
    Shown Leaf Should Be    ${entry}    access-protocol    IPOE
    Shown Leaf Should Be    ${entry}    status    ESTABLISHED
    Shown Leaf Should Be    ${entry}    circuit    olt1
    Shown Leaf Should Be    ${entry}    username    DEV-1
    Shown Leaf Should Be    ${entry}    ipv4-address    10.1.1.10
    Shown Leaf Should Be    ${entry}    agent-remote-id    DEV-1
    Should Match Regexp    ${entry}    (?m)^ {2}ipv4-lease\\n {4}address: 10\\.1\\.1\\.10\\n {4}pool: homes$
    Should Match Regexp    ${entry}    (?m)^ {4}ia-na\\n {6}address: 2001:db8:2::[0-9a-f]+\\n {6}pool: homes-na$
    Should Match Regexp    ${entry}    (?m)^ {4}ia-pd\\n {6}address: 2001:db8:1[0-9a-f]{2}:[0-9a-f:]*/56\\n {6}pool: homes-pd$

The Pools And The DHCP Counters Follow The Subscriber
    [Documentation]    "With one subscriber, homes shows 1 allocated and
    ...    89 free, and homes-pd 1 and 65535. The counters show one
    ...    dhcpv4-offers, one dhcpv4-acks and one dhcpv6-replies, and no
    ...    dhcpv4-naks."
    Pool Shown Should Hold    ${cp}    homes    1    89
    Pool Shown Should Hold    ${cp}    homes-na    1
    Pool Shown Should Hold    ${cp}    homes-pd    1    65535
    ${now} =    Run CLI    ${cp}    show    ${counters}
    Shown Counters Should Have Added    ${before}    ${now}    dhcpv4-offers    1    dhcpv4-acks    1    dhcpv6-replies    1    dhcpv4-naks    0

The Disabled User Is Refused And The Log Says Why
    [Documentation]    "The refusal of DEV-2 is in the control plane's
    ...    log as dhcpv4 admission refused, with the reason local user
    ...    "DEV-2" is disabled", and nothing was offered to it.
    Wait Until Keyword Succeeds    30s    1s    DEV-2 Was Refused Again
    Subscribers Shown Should Be    ${cp}    1

The Subscriber's Traffic Forwards And Its Counters Rise
    [Documentation]    The diagram's core is reached both ways in both
    ...    families and from the delegated prefix (six flows), and the
    ...    entry's "counters rising every 10 seconds while it passes
    ...    traffic": a later read holds a later collection and more
    ...    packets.
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    ${first} =    Wait Until Keyword Succeeds    30s    1s    Subscriber Counters Later Than    ${cp}    ${id}    ${EMPTY}    0
    Wait Until Keyword Succeeds    30s    1s    Subscriber Counters Later Than    ${cp}    ${id}    ${first}[0]    ${first}[1]

Clear Subscriber Ends The Session
    [Documentation]    "To end a session from the control plane":
    ...    `osvbng clear subscriber <id> -m "test"`, after which the
    ...    list is empty and the pools are whole.
    ${out} =    Run CLI    ${cp}    clear    subscriber    ${id}    -m    test
    Should Contain    ${out}    DELETED
    Wait Until Keyword Succeeds    10s    1s    Subscribers Shown Should Be    ${cp}    0
    Pool Shown Should Hold    ${cp}    homes    0    90
    Pool Shown Should Hold    ${cp}    homes-pd    0    65536
    Stop BNG Blaster    ${subscribers}

An Engineer Typing It A Step At A Time Ends Where The Guide Does
    [Tags]    engineer
    An Engineer Ends Where The Guide Does    ${cp}    ipoe    ${CURDIR}/walk.txt

An Engineer Who Mistypes, Asks, Discards And Commits Out Of Turn Ends There Too
    [Documentation]    Three engineers, a seed each: the suite's seeds.
    [Tags]    engineer    slow
    FOR    ${seed}    IN    @{seeds}
        An Engineer Ends Where The Guide Does    ${cp}    ipoe    ${CURDIR}/walk.txt    ${seed}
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
    Harvest Coverage    71-guide-ipoe    ${cover-nodes}

DEV-2 Was Refused Again
    ${refused} =    Count Log Lines    ${cp}    "msg":"dhcpv4 admission refused"    local user \\"DEV-2\\" is disabled
    Should Be True    ${refused} > ${refused_before}    no refusal of DEV-2 since the subscribers started
