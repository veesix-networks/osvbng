# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The reconnect storm (issue #279; design/cp-performance-and-logging.md,
Measurement): v0 lost most of its session-setup rate to lock
contention and logging that only block and mutex profiles showed, so
this suite is the rig that keeps osvbng honest. A dual-stack IPoE wave of
${sessions} subscribers comes up at bngblaster's start rate, is
released, and comes up again while the CP's and the agent's block,
mutex and CPU profiles are captured over the reconnect wave. Every
session must establish in both waves and each wave's release must
leave the dataplane within 5 s of the stop; the setup rates and the
profiles' top tables land in the suite's output for the PR that moves
them. The wave is 1000 setups a second on the product's defaults,
under the UP's DHCP punt policers (bng_punt, 20000 packets a second,
two DHCPv4 messages a session) and well inside what one CP carries on
this box (24 cores shared with other work): 8000 sessions at 3000 a
second came up at 1259 a second on average with the policers raised
(vbng #279's follow-up). A bigger box raises the count here and in
the blaster config together.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Storm Lab
Suite Teardown      Destroy Storm Lab

*** Variables ***
${lab-name}         osvbng-reconnect-storm
${lab-file}         ${CURDIR}/19-reconnect-storm.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
# Paired with sessions.count in config/subscribers/config-ipoe.json.
${sessions}         4000
${FETCH_PROFILES}   ${CURDIR}/../lib/fetch-profiles.sh
${PROFILE_SECONDS}    30

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The Dataplane Restarts With Room For The Wave
    [Documentation]    The wave's DHCP and ND in flight need a 1G heap and
    ...    65536 buffers. They are the UP's launch settings (ADR 0048),
    ...    committed after the UP's first sync, so they take effect
    ...    with the dataplane's restart, the operator's step.
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/launch-settings.json    dataplane-restart
    ${pending} =    Set Variable    /user-planes/user-plane[name=up-lab-1]/state/pending-dataplane-restart
    Wait For State Leaf    ${cp}    ${pending}    True
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    Wait For State Leaf    ${cp}    ${pending}    False
    ${conf} =    Docker Exec Should Succeed    ${up1}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    memory { main-heap-size 1024M }
    Should Contain    ${conf}    buffers { buffers-per-numa 65536 }

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

The First Wave Establishes Every Session
    [Documentation]    With every session up, the show of them is the
    ...    bounded one (A Show Of The Subscribers Is Bounded).
    ${rate} =    Run Wave    check=A Show Of The Subscribers Is Bounded
    Log    first wave: ${sessions} sessions at ${rate} CPS    console=yes

The Reconnect Wave Establishes Every Session With Profiles Captured
    [Documentation]    The same subscribers again on a CP that has
    ...    held and ended them: the profiles cover the wave from its
    ...    first DISCOVER, as deltas, so the first wave's cost is not
    ...    in them.
    ${dir} =    Profile Directory
    ${cp-prof} =    Start Process    ${FETCH_PROFILES}    ${cp}    6060    ${PROFILE_SECONDS}    ${dir}    cp
    ...    stdout=${dir}/cp-fetch.log    stderr=STDOUT
    ${up-prof} =    Start Process    ${FETCH_PROFILES}    ${up1}    6060    ${PROFILE_SECONDS}    ${dir}    up
    ...    stdout=${dir}/up-fetch.log    stderr=STDOUT
    ${rate} =    Run Wave
    Log    reconnect wave: ${sessions} sessions at ${rate} CPS    console=yes
    ${r} =    Wait For Process    ${cp-prof}    timeout=90s
    Should Be Equal As Integers    ${r.rc}    0    cp profiles: ${r.stdout}
    ${r} =    Wait For Process    ${up-prof}    timeout=90s
    Should Be Equal As Integers    ${r.rc}    0    up profiles: ${r.stdout}
    FOR    ${name}    IN    cp-block    cp-mutex    cp-profile    up-block    up-mutex    up-profile
        ${top} =    Get File    ${dir}/${name}.txt
        Log    ${name}:\n${top}    console=yes
    END

The Same Wave On One Circuit With A C-VLAN A Home
    [Documentation]    osvbng #867 (ADR 0129): an S-VLAN full of homes,
    ...    each on a C-VLAN of its own, on one circuit that matches any.
    ...    The wave is the one above and passes the same checks, and the
    ...    user plane has what is each home's: a session on its line and
    ...    a Router Advertisement of its own.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/any-inner-vlan.json
    Wait For Component Converged    ${cp}    access    3
    ${rate} =    Run Wave    /config/lines.json    Every Home Has Its Line
    Log    a c-vlan a home: ${sessions} sessions at ${rate} CPS    console=yes

*** Keywords ***
A Show Of The Subscribers Is Bounded
    [Documentation]    osvbng #785 (YCLI-9): `show subscribers` prints
    ...    the first thousand rows of the list and says how many it
    ...    holds and how to see the rest; `-all` prints every one, a
    ...    page at a time, each session once; `-where` is the control
    ...    plane's filter, by a leaf's value and by how it begins; and a
    ...    gNMI Get of the list still answers it whole. What each costs
    ...    the control plane here is logged, the first screen beside
    ...    the whole list.
    ${out} =    Run CLI    ${cp}    show    subscribers
    ${lines} =    Split To Lines    ${out}
    Length Should Be    ${lines}    1002    the header, a thousand rows and the line under them
    Should Be Equal    ${lines}[-1]    1000 of ${sessions} rows; -where <leaf> <value> narrows the list, -all prints every row
    ${all} =    Run CLI    ${cp}    show    subscribers    -all
    ${ids} =    Evaluate    [l.split()[0] for l in $all.splitlines()[1:]]
    Length Should Be    ${ids}    ${sessions}    -all printed ${{len($ids)}} rows
    ${unique} =    Evaluate    len(set($ids))
    Should Be Equal As Integers    ${unique}    ${sessions}    -all printed a session twice
    Should Be Equal    ${ids}    ${{sorted($ids)}}    the rows are not in the order of their ids
    Should Be Equal    ${lines}[1:1001]    ${{$all.splitlines()[1:1001]}}    the first screen is not the list's first thousand rows
    ${one} =    Run CLI    ${cp}    show    subscribers    -where    id    ${ids}[2500]
    ${rows} =    Split To Lines    ${one}
    Length Should Be    ${rows}    2    -where id: ${one}
    Should Start With    ${rows}[1]    ${ids}[2500]${SPACE}
    ${some} =    Run CLI    ${cp}    show    subscribers    -where    id    ${{$ids[2500][:-1]}}*    -all
    ${count} =    Evaluate    len([i for i in $ids if i.startswith($ids[2500][:-1])])
    Length Should Be    ${{$some.splitlines()[1:]}}    ${count}    -where id that begins: ${some}
    ${many} =    Run CLI    ${cp}    show    subscribers    -where    access-protocol    IPOE
    Should End With    ${many.strip()}    the first 1000 rows that match, of ${sessions} in the list; -all prints every one that matches
    ${none} =    Run CLI    ${cp}    show    subscribers    -where    access-protocol    PPPOE
    Length Should Be    ${{$none.splitlines()}}    1    -where a value no session has: ${none}
    ${whole} =    Get State    ${cp}    /subscriber-management/subscribers/subscriber
    Should Be Equal As Integers    ${{$whole.count('"access-protocol"')}}    ${sessions}    a Get of the list is not the whole list
    FOR    ${name}    ${flags}    IN    the first screen    ${EMPTY}    every row    -all
        ${rc}    ${cost} =    Run And Return Rc And Output    sudo python3 ${CURDIR}/../lib/show-cost.py ${cp} 3 ${flags} 2>&1
        Log    a show of the subscribers, ${name}: ${cost}    console=yes
    END
    # Where the control plane spends a show of every row: its CPU
    # profile over ten of them.
    ${dir} =    Profile Directory
    ${prof} =    Start Process    ${FETCH_PROFILES}    ${cp}    6060    10    ${dir}    show
    ...    stdout=${dir}/show-fetch.log    stderr=STDOUT
    ${rc}    ${cost} =    Run And Return Rc And Output    sudo python3 ${CURDIR}/../lib/show-cost.py ${cp} 6 -all 2>&1
    ${r} =    Wait For Process    ${prof}    timeout=60s
    ${top} =    Get File    ${dir}/show-profile.txt
    Log    the control plane over shows of every row:\n${top}    console=yes
    # And what it allocates for them, which is what its collector then
    # has to clear: the allocations over ten more.
    ${ip} =    Run    docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ${cp}
    ${allocs} =    Start Process    curl    -sf    -o    ${dir}/show-allocs.pb.gz    http://${ip}:6060/debug/pprof/allocs?seconds\=10
    ${rc}    ${cost} =    Run And Return Rc And Output    sudo python3 ${CURDIR}/../lib/show-cost.py ${cp} 6 -all 2>&1
    ${r} =    Wait For Process    ${allocs}    timeout=60s
    ${rc}    ${top} =    Run And Return Rc And Output    go tool pprof -sample_index=alloc_space -top -cum -nodecount=60 ${dir}/show-allocs.pb.gz 2>&1
    Log    what the control plane allocated over shows of every row:\n${top}    console=yes

Every Home Has Its Line
    ${out} =    Execute VPP Command    ${up1}    show bng_ipoe sessions
    ${lines} =    Evaluate    len(set(re.findall(r' c-vlan (\\d+)', $out)))    modules=re
    Should Be Equal As Integers    ${lines}    ${sessions}    ${lines} C-VLANs with a session
    ${out} =    Execute VPP Command    ${up1}    show bng srg ra
    ${links} =    Evaluate    $out.count(' ether ')
    Should Be Equal As Integers    ${links}    ${sessions}    ${links} homes with an RA of their own

Run Wave
    [Documentation]    One wave: bngblaster up at its start rate, every
    ...    session established, then its clean stop releases them all
    ...    and writes the report whose setup rate is the wave's CPS.
    ...    The blaster is stopped whether or not the wave completed, so
    ...    the next wave never shares the access port with this one, and
    ...    its counters are logged either way. A check named runs with
    ...    every session up.
    [Arguments]    ${config}=${BLASTER_CONFIG}    ${check}=No Operation
    ${released-before} =    DHCPv4 Releases Counted    ${cp}
    ${dropped-before} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    no_session
    Start BNG Blaster In Background    ${subscribers}    ${config}
    ${complete} =    Run Keyword And Return Status
    ...    Wait For Sessions Established    ${subscribers}    ${sessions}    timeout=300s
    ${rc}    ${counters} =    BNG Blaster CLI Command    ${subscribers}    session-counters
    Log    ${counters}    console=yes
    IF    not ${complete}
        ${rc}    ${pending} =    BNG Blaster CLI Command    ${subscribers}    sessions-pending
        Log    ${pending}    console=yes
    ELSE
        Run Keyword    ${check}
    END
    # Where a session that did not come up stopped: the CP's own
    # counters and drops lists, and the dataplane's punt errors.
    # An empty drops list is absent (NotFound), which is not an error.
    FOR    ${path}    IN    /subscriber-management/statistics    /subscriber-management/drops
    ...    /subscriber-management/ipoe/statistics    /subscriber-management/ipoe/drops
        ${status}    ${state} =    Run Keyword And Ignore Error    Get State    ${cp}    ${path}
        Log    ${path}: ${state}    console=yes
    END
    ${errors} =    Execute VPP Command    ${up1}    show errors
    Log    ${errors}    console=yes
    Stop BNG Blaster    ${subscribers}
    ${summary} =    Report Field    ${subscribers}    {k: v for k, v in $r.items() if k.startswith(("sessions", "setup", "dhcp"))}
    Log    ${summary}    console=yes
    # The release leaves the dataplane within seconds of the stop: the
    # agent answered each live batch with a flush and a synced write of
    # its own, and 2600 of 4000 were still programmed a second after the
    # stop, the last gone after 9 s (vbng #287); with one flush per
    # group of batches none is left after 2 s. A window of 4 batches
    # still left the drain at the release rate, up to 2830 programmed at
    # the stop; at 32 none is (vbng #304, ADR 0010 point 13).
    Sleep    5s    five seconds after the release, as the comment above has it
    ${left} =    Sessions In VPP    ${up1}    10.1
    Log    ${left} sessions still programmed 5 s after the release    console=yes
    # A RELEASE is sent once (rfc2131 4.4.6: the client sends it and
    # forgets the lease), so one lost holds its session until the lease
    # ends. The UP's punt queues shed 50 to 100 of 8000 at 3000 a second
    # (vbng #301); every one the blaster sent must reach the CP.
    ${released} =    DHCPv4 Releases Counted    ${cp}
    ${released} =    Evaluate    ${released} - ${released-before}
    ${punt} =    UP Punt Queue Should Not Have Shed    ${cp}    up-lab-1
    Log    ${released} RELEASEs counted, the UP's punt leg ${punt}    console=yes
    ${drops} =    Count Log Lines    ${cp}    "msg":"bus subscriber queue full
    Should Be Equal As Integers    ${drops}    0    the cp's bus dropped events in the wave
    # Nothing a subscriber sends from its own address meets a missing
    # session: a family leaving is one upsert in bng_ipoe, so the
    # family that stays forwards throughout, and the RELEASE that the
    # delete and add's gap dropped as "no session" passes (vbng #304,
    # ADR 0047).
    ${dropped} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input    no_session
    Should Be Equal As Integers    ${dropped}    ${dropped-before}    bng-ipoe-input dropped packets from no session in the wave
    Should Be True    ${complete}    the wave did not establish all ${sessions} sessions in 300 s
    Should Be Equal As Integers    ${released}    ${sessions}    the cp counted ${released} of ${sessions} RELEASEs
    Should Be True    ${left} <= ${sessions} / 100    ${left} sessions still programmed 5 s after the release
    ${rate} =    Report Field    ${subscribers}    $r.get("setup-rate-cps-avg", 0)
    RETURN    ${rate}

Profile Directory
    ${dir} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "19-reconnect-storm-profiles")    modules=os
    Create Directory    ${dir}
    RETURN    ${dir}

Deploy Storm Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy Storm Lab
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    19-reconnect-storm    ${cover-nodes}
