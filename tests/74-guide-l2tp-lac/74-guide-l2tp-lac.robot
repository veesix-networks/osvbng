# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The L2TP LAC guide (docs/guides/l2tp-lac.md), run as an operator would
follow it: the configuration is the one the page prints, committed with
the commands under it, and every case is a claim the page makes, read
through the CLI commands its "Check it works" names. bngblaster is the
PPPoE subscribers on the three circuits and the guide's LNSs: lns-1 at
10.100.0.10, lns-2 at 10.100.0.11 with the tunnel secret, lns-3 at
10.100.0.12, and nothing at 10.100.0.99.

What a PADT, a CDN and a StopCCN do on the wire, message by message, is
tests/45-l2tp-lac's; here each is seen from where the page stands, the
subscriber list and the tunnel's own state.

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
Resource            ../guides.robot

Suite Setup         Deploy Guide Lab
Suite Teardown      Destroy Guide Lab

*** Variables ***
${lab-name}         osvbng-guide-l2tp-lac
${lab-file}         ${CURDIR}/74-guide-l2tp-lac.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${statistics}       /subscriber-management/l2tp/statistics

@{seeds}            1    2    3

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    l2tp-lac    l2tp lac

The User Plane Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

No Peer Is Dead Before Any Call
    [Documentation]    `osvbng show /subscriber-management/l2tp/dead-peers`
    ...    on a box that has called nobody answers with nothing.
    ${dead} =    Run CLI    ${cp}    show    /subscriber-management/l2tp/dead-peers
    Should Not Contain    ${dead}    10.100.0.99

A Subscriber Is Authenticated Here And Tunnelled To The LNS
    [Documentation]    "Each tunnel is ESTABLISHED with role LAC, local
    ...    address 192.0.2.1 and the LNS as peer; its sessions counts
    ...    the calls on it." The subscriber is user1 on ac-lac, a PPPoE
    ...    session with no address of ours: "the LNS gives them their
    ...    addresses". The tunnel's source is the group's local
    ...    address, and the Host Name the profile's.
    Fresh Blaster    /config/config.json
    ${before} =    Run CLI    ${cp}    show    ${statistics}
    Set Suite Variable    ${before}
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][access-protocol]    PPPOE
    Should Be Equal    ${rows}[0][status]    ESTABLISHED
    Should Be Equal    ${rows}[0][circuit]    ac-lac
    Should Be Equal    ${rows}[0][username]    user1
    Should Be Equal    ${rows}[0][ipv4-address]    -
    Set Suite Variable    ${id}    ${rows}[0][id]
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    Shown Leaf Should Be    ${tunnel}    role    LAC
    Shown Leaf Should Be    ${tunnel}    state    ESTABLISHED
    Shown Leaf Should Be    ${tunnel}    local-address    192.0.2.1
    Shown Leaf Should Be    ${tunnel}    resilience-group    srg-1
    Shown Leaf Should Be    ${tunnel}    local-host-name    bng-1-lac
    Shown Leaf Should Be    ${tunnel}    authenticated    false
    Shown Leaf Should Be    ${tunnel}    sessions    1

A Second Subscriber Is A Second Call On The Same Tunnel
    [Documentation]    "A second subscriber on the same set is a second
    ...    call on the same tunnel, not a second tunnel."
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    2
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    2
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    Shown Leaf Should Be    ${tunnel}    sessions    2
    ${now} =    Run CLI    ${cp}    show    ${statistics}
    Shown Counters Should Have Added    ${before}    ${now}    tunnels-opened    1    calls-opened    2

A Session Shows Its Tunnel, Its Ids And The Numbers Sent
    [Documentation]    "A session's l2tp state shows its tunnel, both
    ...    session ids, the Call Serial Number and the numbers sent":
    ...    the subscriber's MAC as the Calling Number, the tags as the
    ...    Called Number, the Agent-Remote-Id as the Sub-Address, and
    ...    the profile's connect speeds.
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    ${tunnel-id} =    Get Regexp Matches    ${tunnel}    (?m)^ {4}id: (\\S+)$    1
    ${l2tp} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${id}]/state/l2tp
    Shown Leaf Should Be    ${l2tp}    role    LAC
    Shown Leaf Should Be    ${l2tp}    tunnel    ${tunnel-id}[0]
    Should Match Regexp    ${l2tp}    (?m)^local-session-id: [1-9]\\d*$
    Should Match Regexp    ${l2tp}    (?m)^peer-session-id: [1-9]\\d*$
    Should Match Regexp    ${l2tp}    (?m)^call-serial-number: \\d+$
    Shown Leaf Should Be    ${l2tp}    calling-number    02:00:00:00:00:01
    Shown Leaf Should Be    ${l2tp}    called-number    100.7
    Shown Leaf Should Be    ${l2tp}    sub-address    DEV-1
    Shown Leaf Should Be    ${l2tp}    tx-connect-speed    100000000
    Shown Leaf Should Be    ${l2tp}    rx-connect-speed    20000000

The User Plane Bridges The Session's PPP Frames Into The Tunnel
    [Documentation]    "from then the user plane bridges every PPP
    ...    frame of the session into the tunnel": the LNS counts data
    ...    received and sent on its tunnel, the clients' echoes and
    ...    its answers, and no client renegotiates.
    ${rx} =    L2TP Tunnel Counter On LNS    ${subscribers}    10.100.0.10    data-packets-rx
    ${tx} =    L2TP Tunnel Counter On LNS    ${subscribers}    10.100.0.10    data-packets-tx
    Wait Until Keyword Succeeds    15s    1s    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    10.100.0.10    data-packets-rx    ${rx}
    Wait Until Keyword Succeeds    15s    1s    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    10.100.0.10    data-packets-tx    ${tx}
    Verify No Session Flaps    ${subscribers}

A Session The LNS Ends Leaves The Tunnel And The Other Session
    [Documentation]    "a CDN or StopCCN from the LNS ends the session
    ...    with a PADT to the subscriber". The first client asks its
    ...    LNS to end the link; the LNS answers with a CDN, that
    ...    subscriber leaves the list and the tunnel carries on with
    ...    one call.
    Stop Session    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][username]    user2
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    Shown Leaf Should Be    ${tunnel}    state    ESTABLISHED
    Shown Leaf Should Be    ${tunnel}    sessions    1

Clear On A Tunnel Closes It And Every Session On It
    [Documentation]    "osvbng request subscriber-management l2tp
    ...    tunnels tunnel <id> clear closes a tunnel and every session
    ...    on it."
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    ${tunnel-id} =    Get Regexp Matches    ${tunnel}    (?m)^ {4}id: (\\S+)$    1
    ${out} =    Run CLI    ${cp}    request    subscriber-management    l2tp    tunnels    tunnel    ${tunnel-id}[0]    clear
    Should Match Regexp    ${out}    (?m)^sessions-ended: 1$
    Wait Until Keyword Succeeds    15s    1s    Subscribers Shown Should Be    ${cp}    0
    Wait Until Keyword Succeeds    15s    1s    No L2TP Tunnel On LNS    ${subscribers}    10.100.0.10
    Wait Until Keyword Succeeds    15s    1s    Sessions Established Should Be    ${subscribers}    0

A Tunnel With A Secret Is Authenticated
    [Documentation]    "lns-auth's entry has the tunnel secret, so the
    ...    LAC challenges the LNS and answers its challenge": the
    ...    subscriber on ac-auth is tunnelled to 10.100.0.11 on a
    ...    tunnel that reads authenticated.
    Fresh Blaster    /config/config-auth.json
    Wait For Sessions Established    ${subscribers}    1
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][circuit]    ac-auth
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.11
    Shown Leaf Should Be    ${tunnel}    state    ESTABLISHED
    Shown Leaf Should Be    ${tunnel}    authenticated    true
    Shown Leaf Should Be    ${tunnel}    sessions    1

A Silent LNS Is Given Up On And The Next Of The Set Takes The Session
    [Documentation]    "lns-dead tries 10.100.0.99 at preference 1,
    ...    then 10.100.0.12 at preference 2", and
    ...    "max-retransmissions-not-established 2 gives up on a silent
    ...    LNS after 7 seconds instead of 47": the session on ac-dead
    ...    is up through lns-3 after the 7 seconds and well short of
    ...    47, and "10.100.0.99 is listed in dead-peers with reason
    ...    RETRANSMISSION_EXHAUSTED" for its dead time of 30 seconds.
    Fresh Blaster    /config/config-dead.json
    Wait Until Keyword Succeeds    35s    1s    Peer Should Not Be Shown Dead    10.100.0.99
    ${started} =    Get Time    epoch
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1    30s
    ${took} =    Evaluate    time.time() - ${started}    modules=time
    Should Be True    6 < ${took} < 20    the session took ${took} s, where the silent LNS costs 7
    ${rows} =    Subscribers Shown Should Be    ${cp}    1
    Should Be Equal    ${rows}[0][circuit]    ac-dead
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.12
    Shown Leaf Should Be    ${tunnel}    state    ESTABLISHED
    ${dead} =    Run CLI    ${cp}    show    /subscriber-management/l2tp/dead-peers
    Should Match Regexp    ${dead}    (?m)^ {4}address: 10\\.100\\.0\\.99\\n {4}reason: RETRANSMISSION_EXHAUSTED\\n {4}seconds-left: ([12]?\\d|30)$    ${dead}

The Next Session Goes Straight To The Live LNS
    [Documentation]    "and the next session goes straight to lns-3":
    ...    the second subscriber on ac-dead is up in a fraction of the
    ...    7 seconds the silent LNS cost the first, as a second call on
    ...    the tunnel to 10.100.0.12.
    ${started} =    Get Time    epoch
    Start Session    ${subscribers}    2
    Wait For Sessions Established    ${subscribers}    2    15s
    ${took} =    Evaluate    time.time() - ${started}    modules=time
    Should Be True    ${took} < 5    the second session took ${took} s
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.12
    Shown Leaf Should Be    ${tunnel}    sessions    2
    Stop BNG Blaster    ${subscribers}

An Engineer Typing It A Step At A Time Ends Where The Guide Does
    [Tags]    engineer
    An Engineer Ends Where The Guide Does    ${cp}    l2tp-lac    ${CURDIR}/walk.txt

An Engineer Who Mistypes, Asks, Discards And Commits Out Of Turn Ends There Too
    [Documentation]    Three engineers, a seed each: the suite's seeds.
    [Tags]    engineer    slow
    FOR    ${seed}    IN    @{seeds}
        An Engineer Ends Where The Guide Does    ${cp}    l2tp-lac    ${CURDIR}/walk.txt    ${seed}
    END

The Box The Engineer Built Tunnels A Subscriber
    [Tags]    engineer
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1
    Fresh Blaster    /config/config.json
    Start Session    ${subscribers}    1
    Wait For Sessions Established    ${subscribers}    1
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    1
    ${tunnel} =    Shown Tunnel To    ${cp}    10.100.0.10
    Shown Leaf Should Be    ${tunnel}    sessions    1
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    0
*** Keywords ***
Deploy Guide Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    74-guide-l2tp-lac    ${cover-nodes}

Fresh Blaster
    [Documentation]    A new bngblaster on a box with no subscriber: a
    ...    running one is stopped cleanly first, which ends its
    ...    sessions and closes its tunnels.
    [Arguments]    ${config}
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    IF    ${rc} == 0    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s    Blaster Should Be Gone
    Wait Until Keyword Succeeds    45s    1s    Subscribers Shown Should Be    ${cp}    0
    Start BNG Blaster In Background    ${subscribers}    ${config}

Blaster Should Be Gone
    ${rc}    ${out} =    Docker Exec    ${subscribers}    pidof bngblaster
    Should Not Be Equal As Integers    ${rc}    0    bngblaster is still running

Peer Should Not Be Shown Dead
    [Arguments]    ${address}
    ${dead} =    Run CLI    ${cp}    show    /subscriber-management/l2tp/dead-peers
    Should Not Contain    ${dead}    ${address}
