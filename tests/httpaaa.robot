# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The scripted HTTP AAA server (lib/http-aaa-server.py)
...                 as the operator's API in the lab (design/http-aaa.md
...                 The lab): what it logged (every document as one JSON
...                 line) and the accounting records it kept, read out of
...                 its container, and the endpoint's state over gNMI.
Library             OperatingSystem
Library             String
Library             Collections
Resource            common.robot
Resource            gnmi.robot

*** Variables ***
${AAA_RECORDS_SCRIPT}    ${CURDIR}/lib/http-aaa-records.sh
${AAA_RECORDS}           /tmp/accounting.jsonl

*** Keywords ***
AAA Server Ready
    [Documentation]    The server's own line once its listener is up.
    [Arguments]    ${aaa}    ${timeout}=60s
    Wait For Log Line    ${aaa}    listening on    ${timeout}

AAA Document Count
    [Documentation]    Documents of one kind (AUTH, ACCT, DENY) the
    ...    server logged carrying a fixed string.
    [Arguments]    ${aaa}    ${kind}    ${pattern}=${EMPTY}
    ${n} =    Count Log Lines    ${aaa}    ${kind}${SPACE}    ${pattern}
    RETURN    ${n}

Last AAA Document
    [Documentation]    The last document of one kind carrying a fixed
    ...    string, as a dictionary.
    [Arguments]    ${aaa}    ${kind}    ${pattern}=${EMPTY}
    ${line} =    Last Log Line    ${aaa}    ${kind}${SPACE}    ${pattern}
    Should Not Be Empty    ${line}    no ${kind} document with ${pattern} yet
    ${doc} =    Evaluate    json.loads($line.split(' ', 1)[1])    modules=json
    RETURN    ${doc}

AAA Record Count
    [Arguments]    ${aaa}    ${event}
    ${result} =    Run Process    ${AAA_RECORDS_SCRIPT}    ${aaa}    ${AAA_RECORDS}    count    ${event}
    Should Be Equal As Integers    ${result.rc}    0    records read failed: ${result.stderr}
    RETURN    ${result.stdout}

AAA Record Should Exist
    [Arguments]    ${aaa}    ${event}
    ${n} =    AAA Record Count    ${aaa}    ${event}
    Should Be True    ${n} > 0    no ${event} record yet

Wait For AAA Record
    [Arguments]    ${aaa}    ${event}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    2s
    ...    AAA Record Should Exist    ${aaa}    ${event}

AAA Record Max
    [Documentation]    The largest value of one field across the
    ...    records: the highest cumulative the CP ever sent.
    [Arguments]    ${aaa}    ${field}
    ${result} =    Run Process    ${AAA_RECORDS_SCRIPT}    ${aaa}    ${AAA_RECORDS}    max    ${field}
    Should Be Equal As Integers    ${result.rc}    0    records read failed: ${result.stderr}
    RETURN    ${result.stdout}

AAA Record Last
    [Documentation]    One field of the last record of one event.
    [Arguments]    ${aaa}    ${event}    ${field}
    ${result} =    Run Process    ${AAA_RECORDS_SCRIPT}    ${aaa}    ${AAA_RECORDS}    last    ${event}    ${field}
    Should Be Equal As Integers    ${result.rc}    0    records read failed: ${result.stderr}
    RETURN    ${result.stdout}

AAA Record Last For
    [Documentation]    One field of the last record of one event for one
    ...    acct_session_id.
    [Arguments]    ${aaa}    ${acct}    ${event}    ${field}
    ${result} =    Run Process    ${AAA_RECORDS_SCRIPT}    ${aaa}    ${AAA_RECORDS}    last-for    ${acct}    ${event}    ${field}
    Should Be Equal As Integers    ${result.rc}    0    records read failed: ${result.stderr}
    RETURN    ${result.stdout}

Endpoint State
    [Documentation]    An HTTP AAA endpoint's state (OS-38): the counters
    ...    it has moved, dead-since while it is dead.
    [Arguments]    ${cp}    ${name}
    ${state} =    State Container    ${cp}    /subscriber-management/aaa/http/endpoints/endpoint[name=${name}]/state
    RETURN    ${state}

Endpoint Should Be Dead
    [Arguments]    ${cp}    ${name}
    ${state} =    Endpoint State    ${cp}    ${name}
    Dictionary Should Contain Key    ${state}    dead-since    ${name} has no dead-since: ${state}

Endpoint Should Be Alive
    [Arguments]    ${cp}    ${name}
    ${state} =    Endpoint State    ${cp}    ${name}
    Dictionary Should Not Contain Key    ${state}    dead-since    ${name} is dead: ${state}

Stop AAA Server
    [Arguments]    ${aaa}
    ${rc}    ${out} =    Run And Return Rc And Output    docker stop ${aaa}
    Should Be Equal As Integers    ${rc}    0    ${out}

Start AAA Server
    [Documentation]    The container back on the same address; docker
    ...    logs carry on, so a presence wait would match the previous
    ...    life and the caller counts lines before the stop.
    [Arguments]    ${aaa}
    ${rc}    ${out} =    Run And Return Rc And Output    docker start ${aaa}
    Should Be Equal As Integers    ${rc}    0    ${out}
