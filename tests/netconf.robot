# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The lab's NETCONF client (ADR 0061 point 14): ncclient
...                 through lib/netconf.py, one keyword per operation with
...                 the session alias first, and the assertions a suite
...                 makes on a reply: ok, or refused with the error-tag the
...                 server chose (rfc6241 Appendix A). netopeer2-cli in the
...                 sysrepo/netopeer2 image is the second client, scripted
...                 through its stdin (lib: Netopeer2 Script).
Library             OperatingSystem
Library             String
Library             Collections
Library             Process
Library             ${CURDIR}/lib/netconf.py

*** Keywords ***
Reply Should Be Ok
    [Documentation]    The operation was answered with ok or data.
    [Arguments]    ${result}    ${what}=operation
    Should Be True    ${result}[ok]    ${what} refused: ${result}

Reply Should Be Refused
    [Documentation]    The operation drew an rpc-error with the tag, and
    ...    the app tag when one is named; returns the error.
    [Arguments]    ${result}    ${tag}    ${app_tag}=${EMPTY}
    Should Not Be True    ${result}[ok]    the server accepted what it should have refused: ${result}
    Should Be Equal    ${result}[tag]    ${tag}    error-tag ${result}[tag], want ${tag}: ${result}
    IF    '${app_tag}' != ''
        Should Be Equal    ${result}[app_tag]    ${app_tag}    error-app-tag ${result}[app_tag], want ${app_tag}: ${result}
    END
    RETURN    ${result}

Running Leaf Over Netconf
    [Documentation]    One leaf's text from a get-config of running
    ...    filtered to its top-level container.
    [Arguments]    ${alias}    ${filter}    ${leaf}
    ${result} =    Netconf Get Config    ${alias}    running    ${filter}
    Reply Should Be Ok    ${result}    get-config
    ${value} =    Xml Text    ${result}[xml]    ${leaf}
    RETURN    ${value}

Netopeer2 Script
    [Documentation]    Runs netopeer2-cli in the second client's container
    ...    with the commands on its stdin, the host key from the suite's
    ...    known_hosts and the key user's key; returns the output.
    [Arguments]    ${container}    ${commands}
    ${script} =    Netopeer2 Script Head    ${commands}
    ${result} =    Run Process    docker    exec    -i    ${container}    sh    -c    mkdir -p /root/.ssh && cp /ssh/known_hosts /root/.ssh/known_hosts && netopeer2-cli
    ...    stdin=${script}\ndisconnect\nexit    stderr=STDOUT    timeout=120s
    Log    ${result.stdout}
    RETURN    ${result.stdout}

Netopeer2 Script Head
    [Documentation]    The commands every netopeer2-cli script starts
    ...    with: key authentication, strict host checking, then the
    ...    caller's commands.
    [Arguments]    ${commands}
    ${script} =    Catenate    SEPARATOR=\n
    ...    auth pref publickey 3
    ...    auth pref password 0
    ...    auth pref interactive 0
    ...    auth keys add /ssh/client_key.pub /ssh/client_key
    ...    knownhosts --mode strict
    ...    ${commands}
    RETURN    ${script}

Start Netopeer2 Subscribed
    [Documentation]    Starts netopeer2-cli in the background: it connects
    ...    (loading every module through get-schema first, twenty
    ...    seconds on the lab), runs the subscribe or establish-push
    ...    command, holds the session open for the seconds given while
    ...    the notifications it receives print (to stdout, or to
    ...    /tmp/notifications.out when the command says --out, which is
    ...    printed after the cli ends; the cli's establish-push cannot
    ...    write to an --out file, subscribe can), then
    ...    disconnects. The commands reach the cli one at a time from a
    ...    shell script with sleeps between them (a pipe fed whole is
    ...    read whole); the handle is for Wait For Netopeer2 Output.
    [Arguments]    ${container}    ${connect}    ${subscribe}    ${hold}
    ${head} =    Netopeer2 Script Head    ${connect}
    ${script} =    Catenate    SEPARATOR=\n
    ...    mkdir -p /root/.ssh && cp /ssh/known_hosts /root/.ssh/known_hosts && rm -f /tmp/notifications.out
    ...    (printf '%s\\n' "$(cat /tmp/netopeer2-head)"; sleep 40; printf '%s\\n' '${subscribe}'; sleep ${hold}; printf 'disconnect\\nexit\\n') | netopeer2-cli
    ...    echo NOTIFICATIONS FOLLOW
    ...    cat /tmp/notifications.out 2>/dev/null
    Run Process    docker    exec    -i    ${container}    sh    -c    cat > /tmp/netopeer2-head    stdin=${head}
    Run Process    docker    exec    -i    ${container}    sh    -c    cat > /tmp/netopeer2-run.sh    stdin=${script}
    ${handle} =    Start Process    docker    exec    ${container}    sh    /tmp/netopeer2-run.sh    stderr=STDOUT
    RETURN    ${handle}

Wait For Netopeer2 Output
    [Documentation]    Waits for the background netopeer2-cli to finish and
    ...    returns everything it printed.
    [Arguments]    ${handle}    ${timeout}=180s
    ${result} =    Wait For Process    ${handle}    timeout=${timeout}    on_timeout=kill
    Log    ${result.stdout}
    RETURN    ${result.stdout}
