# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 33-pppoe-opdb-restore on the CUPS pair, the CP restart flavour
(ADR 0026, ADR 0031, RS-5, PP-86, PP-87; research/pppoe.md Exit): pppd,
a second PPP oracle beside bngblaster, comes online by CHAP on a dot1q
circuit with its echo failure tightened to three misses at two seconds.
The CP restarts with the session established: the UP keeps forwarding
and answering pppd's echoes throughout, so pppd never renegotiates (one
authentication for the whole suite), a ping running across the restart
loses nothing, the restored CP replays the session context and
re-asserts the entity with the same magics, and pppd's own close
afterwards ends the session through the one routine. VPP recovery is
suite 02's; v0's 2b and 2c flavours have no case here.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot

Suite Setup         Deploy Restart Lab
Suite Teardown      Destroy Restart Lab

*** Variables ***
${lab-name}         osvbng-pppoe-cp-restart
${lab-file}         ${CURDIR}/09-pppoe-cp-restart.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${gateway}          10.1.1.1
${core-address}     10.100.0.2

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

pppd Comes Online By CHAP
    [Documentation]    pppd retries discovery on its own schedule until
    ...    the circuit is up; the policy's $peer-id$ names user1, CHAP
    ...    succeeds once (rfc1994 4.1) and the session is installed.
    Wait Until Keyword Succeeds    90s    3s
    ...    pppd Has An Address
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${auths} =    pppd Authentications
    Should Be Equal As Integers    ${auths}    1    pppd authenticated ${auths} times

The Gateway And The Core Answer Pings Through The Session
    Subscriber Can Ping    ${gateway}
    Subscriber Can Ping    ${core-address}

The UP Answers pppd's Echoes And Generates Its Own
    [Documentation]    PP-84, PP-86 with a second client: pppd's
    ...    Echo-Requests every 2 s are answered in the dataplane and
    ...    ours leave on the profile's interval.
    Wait Until Keyword Succeeds    30s    2s
    ...    PPPoE Echoes Flow In VPP    ${up1}

A CP Restart Leaves The Session Established And The Pings Running
    [Documentation]    ADR 0026, RS-5: the UP needs nothing from the CP
    ...    for an installed session; a ping across the restart loses no
    ...    packet, pppd's echoes keep being answered (a CP-side answer
    ...    path would have missed three in 6 s and pppd would have
    ...    re-established), the restored CP replays one session context
    ...    and re-asserts the entity with the magics the plugin already
    ...    holds (PP-87), and installs nothing anew.
    ${magics} =    PPPoE Session Magics    ${up1}
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored","count":1
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Start Background Ping    ${core-address}    30
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored","count":1    ${restores}    60s
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    ${loss} =    Wait For Background Ping
    Should Be Equal    ${loss}    0% packet loss    the ping saw loss across the restart (${loss})
    ${auths} =    pppd Authentications
    Should Be Equal As Integers    ${auths}    1    pppd re-established across the restart
    ${now} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Should Be Equal As Integers    ${now}    ${installed}    the restored CP installed a session anew
    PPPoE Sessions In VPP Should Be    ${up1}    1
    ${after} =    PPPoE Session Magics    ${up1}
    Should Be Equal    ${after}    ${magics}    the magics changed across the restart
    Subscriber Can Ping    ${gateway}

pppd's Close Ends The Session Through The Routine
    [Documentation]    rfc1661 5.5, rfc2516 5.5: pppd's Terminate-Request
    ...    on its own close ends the session with User Request and the
    ...    plugin's entry goes.
    ${ended} =    Count Log Lines    ${cp}    "msg":"pppoe session ended"
    Docker Exec Should Succeed    ${subscribers}    kill -TERM 1
    Wait For New Log Line    ${cp}    "msg":"pppoe session ended"    ${ended}    30s
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    5s    "cause":1
    Wait For PPPoE Sessions Gone From VPP    ${up1}

*** Keywords ***
Deploy Restart Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Restart Lab
    # pppd's log is the client's side of the story; keep it with the
    # container logs (the container may already have exited).
    Run Keyword And Ignore Error    Run Process    sh    -c    docker exec ${subscribers} cat /var/log/pppd.log > ${TEST_LOG_DIR}/${subscribers}-pppd.log
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    09-pppoe-cp-restart    ${cover-nodes}

pppd Has An Address
    ${out} =    Docker Exec Should Succeed    ${subscribers}    ip -4 addr show dev ppp0
    Should Contain    ${out}    inet    no IPv4 on ppp0 yet

pppd Authentications
    [Documentation]    Establishments in pppd's log, one "local IP
    ...    address" line per IPCP up; a count above one is a
    ...    renegotiation. (pppd 2.4.9 logs "CHAP authentication
    ...    succeeded" twice per success, so that line is no count.)
    ${rc}    ${count} =    Docker Exec    ${subscribers}    grep -cE "local +IP address" /var/log/pppd.log || true
    RETURN    ${count}

Subscriber Can Ping
    [Arguments]    ${target}
    Wait Until Keyword Succeeds    30s    2s
    ...    Docker Exec Should Succeed    ${subscribers}    ping -c 3 -W 2 -I ppp0 ${target}

Start Background Ping
    [Documentation]    A ping in the subscriber at 5 per second for the
    ...    given seconds, its summary read by Wait For Background Ping.
    [Arguments]    ${target}    ${seconds}
    Docker Exec Should Succeed    ${subscribers}    rm -f /tmp/ping.log
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${subscribers} sh -c "ping -i 0.2 -w ${seconds} -I ppp0 ${target} > /tmp/ping.log 2>&1"
    Should Be Equal As Integers    ${rc}    0    ${out}

Wait For Background Ping
    Wait Until Keyword Succeeds    60s    2s
    ...    Docker Exec Should Succeed    ${subscribers}    grep -q "packet loss" /tmp/ping.log
    ${out} =    Docker Exec Should Succeed    ${subscribers}    cat /tmp/ping.log
    Log    ${out}
    ${loss} =    Get Regexp Matches    ${out}    [\\d.]+% packet loss
    RETURN    ${loss}[0]
