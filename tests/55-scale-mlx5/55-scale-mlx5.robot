# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The scale characterisation of one box: how many subscribers it holds,
how fast they come up, and what each costs in memory. v0 was fixed for
DHCP and PPPoE storms on the rig, so this measures the new code on real
hardware before it claims a number: deploy/box's compose file on the
mlx5 host, access0 the ConnectX-5's port 0 through DPDK, bngblaster on
the access bridge beside port 1 (tests/49-box-compose's shape), the
product's defaults for every timer.

IPoE (dual stack: DHCPv4, DHCPv6 IA_NA and IA_PD) and PPPoE (CHAP,
IPCP, IP6CP, DHCPv6 IA_PD) each ramp through ${waves} subscribers at
${rate} a second. A wave holds when every session establishes within
its window and is gone from the dataplane within the stop window of
the end of bngblaster's stop; the ramp stops at the first that does
not, which is the ceiling it records. Each wave records the time to
full, bngblaster's average setup rate, the time from the stop to the
last session gone,
and the memory of the CP, Redis, the UP's agent, VPP and FRR with the
journal's bytes, before, at full and after the release (what does not
come back is a leak). The figures land in scale-results.json beside
the log and on the console.

With -v aaa:radius every subscriber authenticates and is accounted
through FreeRADIUS (config/cp/radius.json over the base): the wave
holds only when the server logged one Start and one Stop per
subscriber, and each wave records the counts.

Run by hand, never by a schedule: make lab suite=55-scale-mlx5
ROBOT_ARGS="-v waves:5000_10000_20000_50000 -v rate:1000" on the
mlx5 host, with -v aaa:radius for the RADIUS waves.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot
Resource            ../hw.robot
Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-scale-mlx5
${lab-file}         ${CURDIR}/55-scale-mlx5.clab.yml
${box}              ${CURDIR}/../../deploy/box
${compose}          docker compose --env-file ${CURDIR}/box.env -f ${box}/docker-compose.yml -f ${box}/nic-mlx5.yml
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-scl
${hw}               ${CURDIR}/../lib/hw-mlx5.sh
${sample}           ${CURDIR}/../lib/scale-memory.sh
${logical-up}       up-box-1
${waves}            5000 10000 20000 50000
${rate}             1000
# IPoE and PPPoE together: bngblaster shares the sessions between its
# two access interfaces, so 100000 is 50,000 of each held at once.
${mixed}            100000
# local: the base configuration's ACCEPT_ALL and LOCAL policies;
# radius: FreeRADIUS for both (config/cp/radius.json).
${aaa}              local
# bngblaster's sessions in setup at once (its own default, 800): the
# setup rate is at most this over one session's setup time, so a wave
# that should find the box's ceiling and not the tool's raises it.
${outstanding}      800
${freeradius}       clab-${lab-name}-freeradius

*** Test Cases ***
The CP And Redis Come Up From The Compose File
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    # The RADIUS server is on containerlab's management network; the
    # CP joins it at the address the server's clients.conf admits.
    ${rc}    ${out} =    Run And Return Rc And Output    docker network connect --ip 172.31.100.10 osvbng-clab ${cp} 2>&1
    Should Be True    ${rc} == 0 or 'already exists' in $out    the CP did not join the management network: ${out}

Configuration Commits Over gNMI Before The UP Exists
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    IF    '${aaa}' == 'radius'
        Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/radius.json
    END

The UP Comes Up, Attaches And Converges
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    90s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}

IPoE Subscribers Ramp Until A Wave Does Not Hold
    [Tags]    slow
    Ramp    ipoe

PPPoE Subscribers Ramp Until A Wave Does Not Hold
    [Tags]    slow
    Ramp    pppoe

IPoE And PPPoE Subscribers Held Together
    [Documentation]    One wave of ${mixed} dual-stack subscribers, half
    ...    IPoE and half PPPoE, up at once: the box as an ISP runs it,
    ...    both access protocols sharing the control plane, the punt
    ...    path and the dataplane.
    [Tags]    slow
    ${result} =    Wave    mixed    ${mixed}
    Record Result    ${result}
    Should Be True    ${result}[held]    ${mixed} IPoE and PPPoE subscribers together did not hold

*** Keywords ***
Ramp
    [Documentation]    Every wave of ${waves} in turn until one does not
    ...    hold; the results of each, held or not, in the results file.
    ...    The case passes when the first wave holds: a ceiling above it
    ...    is a measurement, not a failure.
    [Arguments]    ${protocol}
    # Spaces or underscores: make's ROBOT_ARGS does not carry a quoted
    # space through.
    @{counts} =    Split String    ${waves.replace("_", " ")}
    ${held} =    Create List
    FOR    ${count}    IN    @{counts}
        ${result} =    Wave    ${protocol}    ${count}
        Record Result    ${result}
        IF    not ${result}[held]    BREAK
        Append To List    ${held}    ${count}
    END
    Should Not Be Empty    ${held}    no ${protocol} wave held, the first was ${counts}[0]
    Log    ${protocol}: held ${held}    console=yes

Wave
    [Documentation]    One wave of ${count} subscribers at ${rate} a
    ...    second: its configuration written for bngblaster, the memory
    ...    sampled before, at full and after the release.
    [Arguments]    ${protocol}    ${count}
    ${template} =    Get File    ${CURDIR}/config/subscribers/${protocol}.json
    ${config} =    Replace String    ${template}    @COUNT@    ${count}
    ${config} =    Replace String    ${config}    @RATE@    ${rate}
    ${config} =    Replace String    ${config}    @OUTSTANDING@    ${outstanding}
    Create File    ${CURDIR}/waves/${protocol}-${count}.json    ${config}
    ${before} =    Memory Sample
    ${acct0} =    Accounting Counts
    # The window: the wave at its rate six times over, and two minutes
    # for the last retries. Holding means every session establishes; the
    # time it took is the measurement, and at 50,000 the rate has fallen
    # to about half what was offered.
    ${window} =    Evaluate    int(${count} / ${rate} * 6) + 120
    ${start} =    Get Time    epoch
    Start BNG Blaster In Background    ${subscribers}    /waves/${protocol}-${count}.json
    ${complete} =    Run Keyword And Return Status
    ...    Wait For Sessions Established    ${subscribers}    ${count}    timeout=${window}s
    ${full_at} =    Get Time    epoch
    ${established} =    BNG Blaster Counter    ${subscribers}    sessions-established
    ${full} =    Memory Sample
    ${heap} =    Execute VPP Command    ${up}    show memory main-heap
    Log    ${protocol} ${count}: VPP main heap at full:\n${heap}    console=yes
    IF    not ${complete}
        ${rc}    ${counters} =    BNG Blaster CLI Command    ${subscribers}    session-counters
        Log    ${protocol} ${count} did not complete: ${counters}    console=yes
        ${errors} =    Execute VPP Command    ${up}    show errors
        Log    ${errors}    console=yes
    END
    # The clean stop releases every session at the stop rate before it
    # writes the report: the wave at its rate twice over, and two
    # minutes. Past that it is killed, so the next wave starts on a
    # free access port, and the wave has no setup rate of its own.
    ${stop-window} =    Evaluate    int(${count} / ${rate} * 2) + 120
    ${stop_at} =    Get Time    epoch
    ${stopped} =    Run Keyword And Return Status    Stop BNG Blaster    ${subscribers}    ${stop-window}s
    IF    not ${stopped}
        Log    ${protocol} ${count}: bngblaster's clean stop did not finish in ${stop-window} s, killed    console=yes
        Docker Exec    ${subscribers}    sh -c "kill -9 $(pidof bngblaster) 2>/dev/null; true"
    END
    ${setup_rate} =    Run Keyword If    ${stopped}    Report Field    ${subscribers}    $r.get("setup-rate-cps-avg", 0)
    ...    ELSE    Set Variable    ${None}
    # The release window is the stop window again from the clean stop's
    # end: every release has reached the CP by then, and the dataplane
    # drains what the CP deleted at the UP's apply rate (the time it
    # took is the measurement).
    ${released} =    Run Keyword And Return Status    Wait For Release    ${protocol}    ${stop-window}s
    ${released_at} =    Get Time    epoch
    ${seconds_to_released} =    Evaluate    ${released_at} - ${stop_at} if ${released} else None
    # With RADIUS, every subscriber has one Start and one Stop at the
    # server (rfc2866 5.1) by the end of the release window.
    ${accounted} =    Set Variable    ${True}
    IF    '${aaa}' == 'radius'
        ${accounted} =    Run Keyword And Return Status    Wait Until Keyword Succeeds    ${stop-window}s    5s
        ...    Accounting Should Have Grown By    ${acct0}    ${count}
    END
    ${acct} =    Accounting Counts
    Sleep    10s    the CP's journal and Redis settle after the last release
    ${after} =    Memory Sample
    ${seconds} =    Evaluate    ${full_at} - ${start}
    # Each figure in bytes: the KiB of a resident set times 1024.
    ${per} =    Evaluate    {k.rsplit("_", 1)[0]: round(($full[k] - $before[k]) * (1024 if k.endswith("_kib") else 1) / max(int($established), 1)) for k in $full}
    ${kept} =    Evaluate    {k.rsplit("_", 1)[0]: ($after[k] - $before[k]) * (1024 if k.endswith("_kib") else 1) for k in $after}
    ${held} =    Evaluate    bool($complete and $released and $accounted)
    ${starts} =    Evaluate    $acct[0] - $acct0[0]
    ${stops} =    Evaluate    $acct[1] - $acct0[1]
    ${result} =    Create Dictionary    protocol=${protocol}    count=${count}    rate=${rate}    aaa=${aaa}    outstanding=${outstanding}
    ...    accounting_starts=${starts}    accounting_stops=${stops}
    ...    held=${held}    established=${established}    released=${released}
    ...    seconds_to_full=${seconds}    setup_rate_cps_avg=${setup_rate}
    ...    seconds_to_released=${seconds_to_released}
    ...    before=${before}    full=${full}    after=${after}
    ...    per_subscriber_bytes=${per}    not_returned_bytes=${kept}
    Log    ${protocol} ${count}: ${result}    console=yes
    RETURN    ${result}

Wait For Release
    [Documentation]    Every session of the wave gone from the dataplane
    ...    within ${window} of the end of bngblaster's stop.
    [Arguments]    ${protocol}    ${window}
    IF    '${protocol}' in ('pppoe', 'mixed')
        Wait For PPPoE Sessions Gone From VPP    ${up}    ${window}
    END
    IF    '${protocol}' in ('ipoe', 'mixed')
        Wait Until Keyword Succeeds    ${window}    2s    No IPoE Sessions In VPP
    END

No IPoE Sessions In VPP
    ${rc}    ${n} =    Run And Return Rc And Output
    ...    docker exec ${up} sh -c "vppctl -s ${VPPCTL_SOCK} show bng_ipoe sessions | grep -c ' 100\\.64\\.' || true"
    Should Be Equal As Integers    ${n.strip()}    0    ${n.strip()} IPoE sessions still in VPP

Accounting Counts
    [Documentation]    The Starts and the Stops in FreeRADIUS's detail
    ...    files, two zeros when the waves run without RADIUS.
    IF    '${aaa}' != 'radius'    RETURN    ${{ (0, 0) }}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec ${freeradius} sh -c "cat /var/log/freeradius/radacct/*/detail-* 2>/dev/null | grep -c 'Acct-Status-Type = Start'; cat /var/log/freeradius/radacct/*/detail-* 2>/dev/null | grep -c 'Acct-Status-Type = Stop'"
    @{n} =    Split To Lines    ${out}
    RETURN    ${{ (int($n[0]), int($n[1])) }}

Accounting Should Have Grown By
    [Arguments]    ${base}    ${count}
    ${now} =    Accounting Counts
    ${starts} =    Evaluate    $now[0] - $base[0]
    ${stops} =    Evaluate    $now[1] - $base[1]
    Should Be True    ${starts} >= ${count} and ${stops} >= ${count}    ${starts} Starts and ${stops} Stops for ${count} subscribers

Memory Sample
    ${out} =    Host Should Succeed    ${sample} ${cp} ${redis} ${up}
    ${mem} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${mem}

Record Result
    [Arguments]    ${result}
    ${path} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "scale-results.json")    modules=os
    ${exists} =    Run Keyword And Return Status    File Should Exist    ${path}
    ${results} =    Run Keyword If    ${exists}    Evaluate    json.load(open($path))    modules=json
    ...    ELSE    Create List
    Append To List    ${results}    ${result}
    Evaluate    json.dump($results, open($path, "w"), indent=2)    modules=json

Compose Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    Run And Return Rc And Output    ${compose} down -v
    Host Should Succeed    ${hw} reset
    Create Directory    ${CURDIR}/waves
    Create Host Bridge    ${bridge}
    Host Should Succeed    ${hw} segment ${bridge}
    Deploy Topology    ${lab-file}

Destroy Box
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    ${keep} =    Lab Is Kept
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${container}    IN    ${cp}    ${up}    ${redis}
        Run And Return Rc And Output    docker logs ${container} > ${TEST_LOG_DIR}/${lab-name}-${container}.log 2>&1
    END
    IF    not ${keep}    Run And Return Rc And Output    ${compose} down -v
    Destroy Topology    ${lab-file}
    Delete Host Bridge    ${bridge}
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
