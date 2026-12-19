# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The L2TP LNS guide (docs/guides/l2tp-lns.md), run as an operator would
follow it: the configuration is the one the page prints, committed with
the commands under it, and every case is a claim the page makes, read
through the CLI commands its "Check it works" names. The partner's LACs
are xl2tpd with pppd as the subscriber, as in tests/46-l2tp-lns: lac1 at
10.100.0.11, and lac2 at 10.100.0.12 holding the tunnel secret and
challenging the LNS. A second call on one tunnel is something xl2tpd
cannot place, so the raw sender places it from lac1's address under
lac1's Host Name before xl2tpd starts there.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot
Resource            ../l2tp.robot
Resource            ../guides.robot

Suite Setup         Deploy Guide Lab
Suite Teardown      Destroy Guide Lab

*** Variables ***
${lab-name}         osvbng-guide-l2tp-lns
${lab-file}         ${CURDIR}/75-guide-l2tp-lns.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${lac1}             clab-${lab-name}-lac1
${lac2}             clab-${lab-name}-lac2
${core}             clab-${lab-name}-core
${cover-nodes}      cp up1
${statistics}       /subscriber-management/l2tp/statistics
${SEND}             /lib/l2tp-send.py

@{seeds}            1    2    3

*** Test Cases ***
The User Plane Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The Guide's Configuration Commits Whole
    Quiet LACs
    Empty The Box    ${cp}
    Commit The Guide    ${cp}    l2tp-lns    l2tp lns

The User Plane Applied The Configuration
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1

A Second Call On An Established Tunnel Is A Second Session On It
    [Documentation]    "A second call on an established tunnel is a
    ...    second session on the same tunnel": lac1's tunnel with two
    ...    calls placed on it reads two sessions, and its StopCCN ends
    ...    the tunnel and both. The Assigned Tunnel ID is new each
    ...    run: the LNS keeps a closed tunnel for a retransmission
    ...    cycle (rfc2661 5.7), and an SCCRQ that names the same id
    ...    from the same LAC inside it is that tunnel's retransmission.
    ${tunnel-id} =    Evaluate    random.randint(1000, 65000)    modules=random
    ${before} =    Run CLI    ${cp}    show    ${statistics}
    Docker Exec Should Succeed    ${lac1}    : > /tmp/l2tp-calls.json
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${lac1} sh -c "python3 ${SEND} --src 10.100.0.11 --dst 192.0.2.1 --host-name lac1 --tunnel-id ${tunnel-id} --calls 2 --wait 10 > /tmp/l2tp-calls.json"
    Should Be Equal As Integers    ${rc}    0    the sender did not start: ${out}
    Wait Until Keyword Succeeds    10s    1s    Tunnel Should Carry    10.100.0.11    2
    ${now} =    Run CLI    ${cp}    show    ${statistics}
    Shown Counters Should Have Added    ${before}    ${now}    tunnels-accepted    1    calls-accepted    2
    Wait Until Keyword Succeeds    25s    1s    No Tunnel Shown To    ${cp}    10.100.0.11

Each LAC's Tunnel Is Established, And The One With The Secret Authenticated
    [Documentation]    "Each LAC's tunnel is ESTABLISHED with role LNS,
    ...    local address 192.0.2.1 and the LAC as peer; lac2's shows
    ...    authenticated." lac1 sends Host Name lac1 and no challenge;
    ...    lac2 sends lac2, challenges us and answers our challenge
    ...    with the tunnel secret. Our Host Name is the tunnel
    ...    profile's.
    Start xl2tpd    ${lac1}
    Start xl2tpd    ${lac2}
    LAC Places A Call    ${lac1}    plain
    LAC Places A Call    ${lac2}    auth
    ${first} =    Wait Until Keyword Succeeds    45s    1s    Tunnel Should Carry    10.100.0.11    1
    ${second} =    Wait Until Keyword Succeeds    45s    1s    Tunnel Should Carry    10.100.0.12    1
    FOR    ${tunnel}    IN    ${first}    ${second}
        Shown Leaf Should Be    ${tunnel}    role    LNS
        Shown Leaf Should Be    ${tunnel}    circuit    tg-partner
        Shown Leaf Should Be    ${tunnel}    local-address    192.0.2.1
        Shown Leaf Should Be    ${tunnel}    local-host-name    bng-1-lns
    END
    Shown Leaf Should Be    ${first}    peer-host-name    lac1
    Shown Leaf Should Be    ${first}    authenticated    false
    Shown Leaf Should Be    ${second}    peer-host-name    lac2
    Shown Leaf Should Be    ${second}    authenticated    true
    Should Not Contain    ${second}    tunnel-secret    the secret is in the tunnel's state
    ${id} =    Get Regexp Matches    ${first}    (?m)^ {4}id: (\\S+)$    1
    Set Suite Variable    ${lac1_tunnel}    ${id}[0]

Each Subscriber Is An L2TP Session The LNS Authenticated Itself
    [Documentation]    "Each subscriber is a session of access protocol
    ...    L2TP with its IPv4 address", and "its l2tp state shows the
    ...    tunnel, the session ids and that proxy LCP and proxy
    ...    authentication were RENEGOTIATED": the LNS negotiated LCP
    ...    and checked user1 against the local users itself. pppd
    ...    holds the address the entry shows, with the loopback's as
    ...    its peer.
    ${rows} =    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    2
    FOR    ${row}    IN    @{rows}
        Should Be Equal    ${row}[access-protocol]    L2TP
        Should Be Equal    ${row}[status]    ESTABLISHED
        Should Be Equal    ${row}[circuit]    tg-partner
        Should Be Equal    ${row}[username]    user1
        Should Start With    ${row}[ipv4-address]    10.1.1.
    END
    ${mine} =    Evaluate    [r for r in $rows if $lac1_tunnel in r['id']]
    Length Should Be    ${mine}    1    no subscriber of ${lac1_tunnel} in ${rows}
    Set Suite Variable    ${id}    ${mine}[0][id]
    ${l2tp} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${id}]/state/l2tp
    Shown Leaf Should Be    ${l2tp}    role    LNS
    Shown Leaf Should Be    ${l2tp}    tunnel    ${lac1_tunnel}
    Should Match Regexp    ${l2tp}    (?m)^local-session-id: [1-9]\\d*$
    Should Match Regexp    ${l2tp}    (?m)^peer-session-id: [1-9]\\d*$
    Shown Leaf Should Be    ${l2tp}    proxy-lcp    RENEGOTIATED
    Shown Leaf Should Be    ${l2tp}    proxy-authentication    RENEGOTIATED
    ${local}    ${peer} =    pppd IPv4 Addresses    ${lac1}    ppp0
    Should Be Equal    ${local}    ${mine}[0][ipv4-address]
    Should Be Equal    ${peer}    10.1.1.1

A Subscriber Has SLAAC, An IA_NA Address And A Delegated Prefix
    [Documentation]    "IPv6 with SLAAC, an IA_NA address and a
    ...    delegated prefix over DHCPv6 inside the PPP link": the
    ...    subscriber's kernel makes an address in a /64 of
    ...    homes-slaac from the link's advertisement, dhcp6c is given
    ...    an address of homes6 and a /56 of homes-pd, and the entry
    ...    shows "its IPv6 address and its delegated prefix".
    Wait Until Keyword Succeeds    20s    1s    dhcp6c Address    ${lac1}    2001:db8:3:
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    2001:db8:2:
    Should Match Regexp    ${prefix}    ^2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56$
    ${entry} =    Subscriber Entry    ${cp}    ${id}
    Should Match Regexp    ${entry}    (?m)^ {4}ia-na\\n {6}address: ${address}\\n {6}pool: homes6$    ${entry}
    Should Match Regexp    ${entry}    (?m)^ {4}ia-pd\\n {6}address: ${prefix}\\n {6}pool: homes-pd$    ${entry}

The Subscribers Reach The Core In Both Families
    [Documentation]    Each LAC's subscriber reaches the host behind
    ...    the core through its session, lac1's in IPv6 too from its
    ...    SLAAC address.
    Pings Through    ${lac1}    10.100.0.2
    Pings Through    ${lac2}    10.100.0.2
    Pings Through    ${lac1}    2001:db8:ffff::2

A Source The Tunnel Group Does Not List Is Never Answered
    [Documentation]    "A first message from any other source is
    ...    dropped on the user plane and never answered": three SCCRQs
    ...    from 10.100.0.99 get nothing back, the user plane counts
    ...    them as refused and no tunnel is accepted.
    ${refused} =    VPP Node Error Count    ${cp}    up-1    bng-l2tp-input4    peer_refused
    ${before} =    Run CLI    ${cp}    show    ${statistics}
    ${out} =    Docker Exec Should Succeed    ${core}    python3 ${SEND} --src 10.100.0.99 --dst 192.0.2.1 --tunnel-id 4601 --count 3 --rate 5 --wait 3
    ${report} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal As Integers    ${report}[sent]    3
    Should Be Empty    ${report}[received]    an SCCRQ from outside the peers was answered: ${report}
    Wait Until Keyword Succeeds    20s    1s    Refused Count Should Reach    ${{ $refused + 3 }}
    ${now} =    Run CLI    ${cp}    show    ${statistics}
    Shown Counters Should Have Added    ${before}    ${now}    tunnels-accepted    0
    No Tunnel Shown To    ${cp}    10.100.0.99

The User Plane Sends The Echo Every 30 Seconds
    [Documentation]    "The LCP echo is generated by the user plane
    ...    every 30 seconds, and three misses end the session": past
    ...    one interval the user plane has sent the subscriber an
    ...    Echo-Request, pppd has answered it and the session stands.
    [Tags]    slow
    ${l2tp} =    Run CLI    ${cp}    show    /subscriber-management/subscribers/subscriber[id=${id}]/state/l2tp
    ${local} =    Get Regexp Matches    ${l2tp}    (?m)^local-session-id: (\\d+)$    1
    ${peer} =    Get Regexp Matches    ${l2tp}    (?m)^peer-session-id: (\\d+)$    1
    Wait Until Keyword Succeeds    70s    2s    Echo Should Have Been Answered    ${local}[0]    ${peer}[0]
    Subscribers Shown Should Be    ${cp}    2

A LAC That Disconnects Takes Its Tunnel And Its Subscriber
    [Documentation]    xl2tpd closes a section's tunnel with a StopCCN:
    ...    the tunnel and its subscriber leave, the other LAC's stay.
    Stop dhcp6c    ${lac1}
    LAC Disconnects    ${lac1}    plain
    ${rows} =    Wait Until Keyword Succeeds    20s    1s    Subscribers Shown Should Be    ${cp}    1
    Should Not Contain    ${rows}[0][id]    ${lac1_tunnel}
    No Tunnel Shown To    ${cp}    10.100.0.11
    Tunnel Should Carry    10.100.0.12    1
    LAC Disconnects    ${lac2}    auth
    Wait Until Keyword Succeeds    20s    1s    Subscribers Shown Should Be    ${cp}    0
    Pool Shown Should Hold    ${cp}    homes    0    90

An Engineer Typing It A Step At A Time Ends Where The Guide Does
    [Tags]    engineer
    An Engineer Ends Where The Guide Does    ${cp}    l2tp-lns    ${CURDIR}/walk.txt

An Engineer Who Mistypes, Asks, Discards And Commits Out Of Turn Ends There Too
    [Documentation]    Three engineers, a seed each: the suite's seeds.
    [Tags]    engineer    slow
    FOR    ${seed}    IN    @{seeds}
        An Engineer Ends Where The Guide Does    ${cp}    l2tp-lns    ${CURDIR}/walk.txt    ${seed}
    END

The Box The Engineer Built Serves A LAC's Subscriber
    [Tags]    engineer
    Wait Until Keyword Succeeds    90s    2s    The User Plane Applied It    ${cp}    up-1
    Quiet LACs
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    Wait Until Keyword Succeeds    45s    1s    Tunnel Should Carry    10.100.0.11    1
    Pings Through    ${lac1}    10.100.0.2
    LAC Disconnects    ${lac1}    plain
    Wait Until Keyword Succeeds    20s    1s    Subscribers Shown Should Be    ${cp}    0
*** Keywords ***
Deploy Guide Lab
    [Documentation]    The deploy plus one idempotent step: the host's
    ...    kernel modules for lac2's data path.
    Reset Coverage    ${cover-nodes}
    Load L2TP Kernel Modules
    Deploy Topology    ${lab-file}

Destroy Guide Lab
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${lac}    IN    ${lac1}    ${lac2}
        Run Keyword And Ignore Error    Run Process    sh    -c    docker exec ${lac} sh -c "tail -n +1 /var/log/xl2tpd.log /var/log/pppd-*.log /var/log/dhcp6c.log" > ${TEST_LOG_DIR}/${lac}-xl2tpd.log 2>&1
    END
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    75-guide-l2tp-lns    ${cover-nodes}

Quiet LACs
    [Documentation]    No xl2tpd, pppd or dhcp6c in either LAC, and no
    ...    tunnel or subscriber an earlier run left on a standing lab:
    ...    a tunnel whose LAC went without a word is cleared as an
    ...    operator would clear it.
    FOR    ${lac}    IN    ${lac1}    ${lac2}
        Docker Exec    ${lac}    pkill -KILL -x dhcp6c
        Stop xl2tpd    ${lac}
    END
    ${left} =    Established L2TP Tunnels    ${cp}
    FOR    ${tunnel}    IN    @{left}
        Run Keyword And Ignore Error    Clear L2TP Tunnel    ${cp}    ${tunnel}[id]
    END
    Wait Until Keyword Succeeds    30s    1s    Subscribers Shown Should Be    ${cp}    0

Tunnel Should Carry
    [Arguments]    ${peer}    ${sessions}
    ${tunnel} =    Shown Tunnel To    ${cp}    ${peer}
    Shown Leaf Should Be    ${tunnel}    sessions    ${sessions}
    RETURN    ${tunnel}

Pings Through
    [Documentation]    Three pings out of the LAC's pppd interface to
    ...    an address, answered.
    [Arguments]    ${lac}    ${target}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac}    ping -c 3 -i 0.3 -W 2 -I ppp0 ${target}

Refused Count Should Reach
    [Arguments]    ${want}
    ${now} =    VPP Node Error Count    ${cp}    up-1    bng-l2tp-input4    peer_refused
    Should Be True    ${now} >= ${want}    peer_refused stands at ${now}, want ${want}

Echo Should Have Been Answered
    [Arguments]    ${local}    ${peer}
    ${echo} =    L2TP Session Echo In VPP    ${up1}    ${local}    ${peer}
    Should Be True    ${echo}[sent] >= 1    no Echo-Request sent yet: ${echo}
    Should Be True    ${echo}[missed] <= 1 and not ${echo}[timed-out]    the echoes are not answered: ${echo}
