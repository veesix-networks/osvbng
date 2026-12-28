# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Load: what a box forwards, and what its hardware lets it (ADR 0112,
research/load-imix.md ledger LOAD, design/load.md). The box is
deploy/box's compose file on this node with both ports of the
ConnectX-5 under DPDK; the generator is TRex on the peer node, on the
far ends of the two 100G links, bringing IPoE subscribers up itself
and offering a mix of packet sizes through the box both ways at once.

Every case is one run of tests/lib/load/run.sh with a spec from
specs/: the generator's trials, the box's own counters sampled from
VPP's statistics through the run, and the two nodes' facts, merged
into one result file with its report under tests/out/load/<profile>/.
A run is the box's figure only where the generator, the box's ports
and the box's graph agree where every frame went; a case fails on a
run that is not valid before it looks at any figure.

The figures belong to the hardware as much as to the software, which
is what the suite is for: run on another box it qualifies that box.
What a case asserts is therefore what must hold anywhere (a rate the
suite's own ramp starts at is forwarded without loss, a search ends
with a confirmed trial); the rates are the spec files', and the page
docs/hardware/throughput.md is written from the result files.

Run by hand, never on a schedule, as tests/55 is:

    make lab suite=66-load-mlx5 ROBOT_ARGS="-v workers:8"

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot
Resource            ../hw.robot

Suite Setup         Deploy Box
Suite Teardown      Destroy Box

*** Variables ***
${lab-name}         osvbng-load-mlx5
${box}              ${CURDIR}/../../deploy/box
# The card at both ends (tests/lib/load/run.sh) and what goes with it.
# The node's X520, with the generator on the peer's X710 (osvbng #726):
# -v card:0000:37:00 -v box-env:$PWD/tests/67-load-steady/box-x520.env
# -v overlay:nic-vfio.yml -v qinq:qinq-10g
${card}             0000:12:00
${box-env}          ${CURDIR}/box.env
${overlay}          nic-mlx5.yml
${qinq}             qinq
${compose}          docker compose --env-file ${box-env} -f ${box}/docker-compose.yml -f ${box}/${overlay}
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${logical-up}       up-box-1
${load}             ${CURDIR}/../lib/load
${peer}             ${CURDIR}/../lib/peer.sh
# The user plane's CPUs, as box.env has them, and how many of them
# forward; one more is VPP's main thread.
${cpus}             1-13
${workers}          8
# The workers' sibling hyperthreads: idle as the node keeps them, or
# offline for the run with -v siblings:siblings-off.
${siblings}         ${EMPTY}
# A lab node boots with no CPU kept from the kernel, so the suite
# clears the user plane's CPUs itself (node.sh). On a host prepared at
# boot (isolcpus, nohz_full and rcu_nocbs on those CPUs, as `osvbng
# install` writes) that is not wanted: -v prepare:no.
${prepare}          yes
# The half-hour soak is asked for by name: -v soak:yes.
${soak}             no
# The share of the search's half percent rate the soak holds for half
# an hour with nothing lost. Measured on the lab's nodes on 2026-12-20,
# where that rate is 42 Gb/s each way: at 30 Gb/s the ports discarded
# in three soaks of five; at 20.5, none in two.
${soak-share}       0.5

*** Test Cases ***
The Box Comes Up On Both Ports With Nothing Set For Its Buffers
    [Documentation]    ADR 0052 amendment of 2026-12-15, osvbng #690 and
    ...    #692: the user plane's CPUs are cleared before it starts
    ...    (node.sh), it launches VPP once with the workers asked for
    ...    and a buffer pool sized beside the two ports' receive and
    ...    transmit rings (osvbng #713),
    ...    and each worker has a CPU of its own.
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    ${config} =    Config With Workers
    Configure CP Should Succeed    ${cp}    ${config}
    IF    '${prepare}' == 'yes'
        Host Should Succeed    ${load}/node.sh isolate ${cpus} ${siblings}
    ELSE
        # Isolated at boot: what the kernel command line cannot keep
        # off those CPUs is moved by the run (node.sh cpus-away).
        Host Should Succeed    ${load}/node.sh cpus-away ${cpus}
    END
    # Whatever isolated the CPUs, nothing else's memory shares the
    # user plane's node while a run lasts (node.sh memory-away).
    Host Should Succeed    ${load}/node.sh memory-away ${cpus}
    Host Should Succeed    LOAD_CARD=${card} ${load}/node.sh take-card
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    120s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    ${launched} =    Count Log Lines    ${up}    "msg":"vpp launched"
    Should Be Equal As Integers    ${launched}    1    VPP was launched ${launched} times
    ${pool} =    Evaluate    16384 + 2 * ${workers} * 8192 + 2 * (${workers} + 1) * 1024
    Log Line Present    ${up}    "msg":"vpp launch settings"    "workers":${workers},"packet_buffers":${pool}
    ${threads} =    Execute VPP Command    ${up}    show threads
    ${lcores} =    Get Regexp Matches    ${threads}    vpp_wk_\\d+\\s+workers\\s+\\d+\\s+\\S+ \\(\\d+\\)\\s+(\\d+)    1
    Length Should Be    ${lcores}    ${workers}
    ${distinct} =    Remove Duplicates    ${lcores}
    Length Should Be    ${distinct}    ${workers}    two workers share a CPU: ${lcores}

The Generator Takes Both Links At 100G
    [Documentation]    LOAD-13's ground: TRex on the peer node with both
    ...    ports of its ConnectX-5 up at 100G.
    Host Should Succeed    ${peer} take load-mlx5
    Host Should Succeed    LOAD_CARD=${card} ${load}/run.sh generator-up

IMIX Held Steady Loses Nothing
    [Documentation]    LOAD-1, LOAD-7, LOAD-8, LOAD-11, LOAD-18: a
    ...    thousand IPoE subscribers bound by the generator, the mix at
    ...    10 Gb/s each way for five minutes. Nothing is lost by the
    ...    ports' count or by the probes', the box's ports missed
    ...    nothing, and every worker carried its share to within a
    ...    tenth of the mean.
    [Tags]    slow
    ${r} =    Load Run    steady
    Trial Should Lose Nothing    ${r}[phases][0]
    Workers Should Share The Load    ${r}

IMIX Held Steady With A Limit And A Shaper On Every Subscriber
    [Documentation]    osvbng #906: the same thousand subscribers with
    ...    what a home product has, a rate limit up and a shaper down,
    ...    given to each by the control plane as it binds them. Every
    ...    packet is counted, and queued on its way down, by the worker
    ...    that has the subscriber. Each is far over what the subscriber
    ...    sends, so nothing is lost here either, and none was dropped
    ...    for its limit.
    [Tags]    slow
    ${path} =    Config With Workers
    ${doc} =    Evaluate    json.load(open($path))    modules=json
    Evaluate    $doc.update(qos={'policers': {'policer': [{'config': {'name': 'home-up', 'cir': 1000000000, 'pir': 1000000000, 'bc': 12500000, 'be': 12500000}}]}, 'scheduler-profiles': {'scheduler-profile': [{'config': {'name': 'home-down', 'burst': 1000000, 'queue-limit': 4000000}}]}})
    Evaluate    [p for p in $doc['subscriber-management']['service-profiles']['service-profile'] if p['config']['name'] == 'basic'][0].update(qos={'config': {'upstream-policer': 'home-up', 'downstream-scheduler': 'home-down', 'downstream-rate': 1000000000}})
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    Create File    ${path}.served    ${dump}
    Configure CP Should Succeed    ${cp}    ${path}.served
    ${r} =    Load Run    served
    ${policers} =    Execute VPP Command    ${up}    show bng_qos policers
    ${shapers} =    Execute VPP Command    ${up}    show bng_qos schedulers
    # The service is taken away again, for the cases that follow
    # measure a subscriber without one. A Set of the first document
    # would leave it: an update merges, and removes nothing. And a
    # session keeps the profile it was admitted with (design/qos.md),
    # so the sessions are ended as an operator ends them, and the next
    # run binds them anew.
    Delete CP Config Should Succeed    ${cp}    /subscriber-management/service-profiles/service-profile[name=basic]/qos
    Delete CP Config Should Succeed    ${cp}    /qos
    ${cleared} =    CLI Action    ${cp}    clear    circuit    ac-ipoe
    Should Be Equal As Integers    ${cleared}[sessions-ended]    ${r}[subscribers][bound]
    ${left} =    Execute VPP Command    ${up}    show bng_qos policers
    Should Start With    ${left}    0 policer(s)    the limits outlived their sessions
    ${left} =    Execute VPP Command    ${up}    show bng_qos schedulers
    Should Start With    ${left}    0 scheduler(s)    the shapers outlived their sessions
    Trial Should Lose Nothing    ${r}[phases][0]
    ${counted} =    Evaluate    sum(int(n) for n in re.findall(r'(?:conform|exceed): \\w+, (\\d+) packets', $policers))    modules=re
    ${refused} =    Evaluate    sum(int(n) for n in re.findall(r'violate: \\w+, (\\d+) packets', $policers))    modules=re
    ${sent} =    Evaluate    sum(int(n) for n in re.findall(r' dequeued (\\d+)/', $shapers))    modules=re
    Log    ${counted} packets counted by the limits, ${sent} sent by the shapers    console=yes
    Should Be True    ${counted} > 100000000 and ${sent} > 100000000    the subscribers had no service: ${counted} counted, ${sent} shaped
    Should Be Equal As Integers    ${refused}    0    a limit dropped ${refused}

QinQ IMIX Held Steady Loses Nothing And Every Worker Takes Its Share
    [Documentation]    osvbng #726: the same mix behind two tags, on a
    ...    circuit of one S-VLAN and any C-VLAN. A card that does not
    ...    read past the second tag gives every upstream frame to one
    ...    queue, and one worker then receives the port whatever the
    ...    worker count, which nothing here showed while every profile
    ...    had one tag.
    [Tags]    slow
    ${held} =    Addresses Held
    ${r} =    Load Run    ${qinq}
    # The generator sends no probe behind two tags (osvbng #1001):
    # upstream is judged by the ports' counts, downstream by both.
    Trial Should Lose Nothing    ${r}[phases][0]    downstream
    Workers Should Share The Load    ${r}
    # This circuit's subscribers are no other run's. The run releases
    # them, and the box has them back before the population that fills
    # its pool and its session table is brought up.
    Wait Until Keyword Succeeds    15s    1s    Addresses Held Should Be    ${held}

IMIX Stepped Up A Minute A Step
    [Documentation]    LOAD-2, LOAD-9: 10, 20, 30, 40 and 45 Gb/s each
    ...    way, a minute each. The first step loses nothing; what the
    ...    later ones lose is the result, read from the report.
    [Tags]    slow
    ${r} =    Load Run    ramp
    Trial Should Lose Nothing    ${r}[phases][0]

The Throughput Search Ends On A Confirmed Trial
    [Documentation]    LOAD-1, LOAD-3, LOAD-4, LOAD-9: a binary search
    ...    for the highest rate with no loss and for the highest within
    ...    half a percent, each answer confirmed by a trial of a full
    ...    minute.
    [Tags]    slow
    ${r} =    Load Run    search
    FOR    ${goal}    IN    @{r}[search]
        Should Be True    ${goal}[throughput_gbps] > 0    no rate held for the loss goal ${goal}[loss_goal]
        Should Be True    ${goal}[confirmed_by][passed]    the answer for ${goal}[loss_goal] was not confirmed
    END
    Should Be True    ${r}[search][1][throughput_gbps] >= ${r}[search][0][throughput_gbps]

Full-Size Frames Stepped Up
    [Documentation]    The other end of the range from the mix: frames
    ...    of 1518 octets at 10, 30, 40, 45 and 50 Gb/s each way, forty
    ...    seconds each. What each step loses is the result, logged
    ...    step by step and read by whoever releases (Brandon,
    ...    2026-12-21), not a bar: on the lab's nodes the platform
    ...    itself loses some of it. Both ports of one ConnectX
    ...    bursting full-size frames into a PCIe 3.0 slot discard at
    ...    the card, and DPDK's testpmd in place of the user plane, the
    ...    same queues, rings and streams, discarded in 3 runs of 8 at
    ...    30 Gb/s, 603 frames, where osvbng discarded in 5 of 8, 291
    ...    (osvbng #845, design/load.md). What is held at the last step,
    ...    past what the slot carries, is that the box loses what it
    ...    cannot carry and no more: the buffer pool is not run dry
    ...    (osvbng #713).
    [Tags]    slow
    ${r} =    Load Run    large
    FOR    ${phase}    IN    @{r}[phases]
        Log    ${phase}[name]: lost ${phase}[upstream][lost] up and ${phase}[downstream][lost] down, the box's ports discarded ${phase}[upstream][box_missed] and ${phase}[downstream][box_missed]    console=yes
    END
    ${last} =    Set Variable    ${r}[phases][-1]
    ${no-buffers} =    Evaluate    (lambda a, b: sum(b["interfaces"][n]["rx_no_buf"] - a["interfaces"][n]["rx_no_buf"] for n in b["interfaces"]))([s for s in $r["box"]["samples"] if s["t"] <= $last["t_start"]][-1], [s for s in $r["box"]["samples"] if s["t"] >= $last["t_end"]][0])
    Should Be Equal As Integers    ${no-buffers}    0    the box's ports found no buffer for ${no-buffers} frames

IMIX Held Across A Large Population
    [Documentation]    LOAD-11: sixty-five thousand subscribers, the
    ...    configuration's whole address pool, bound by the generator,
    ...    every one carrying traffic, the mix at 10 and at 20 Gb/s each
    ...    way for two minutes each with nothing lost.
    [Tags]    slow
    ${r} =    Load Run    subscribers
    Should Be Equal As Integers    ${r}[subscribers][bound]    65000
    Trial Should Lose Nothing    ${r}[phases][0]
    Trial Should Lose Nothing    ${r}[phases][1]

IMIX Held While Subscribers Come And Go
    [Documentation]    LOAD-14: the mix at 10 Gb/s each way for a
    ...    minute alone and a minute while other subscribers are bound
    ...    and released, a hundred a second. Every one asked for is
    ...    bound, and the subscribers carrying traffic lose nothing by
    ...    the probes' count or the box's ports'. TRex passes DHCP to
    ...    its services beside the load only in its software mode, so
    ...    the generator is restarted in it for this case.
    [Tags]    slow
    [Setup]    Host Should Succeed    TREX_FLAGS=--software LOAD_CARD=${card} ${load}/run.sh generator-up
    [Teardown]    Host Should Succeed    LOAD_CARD=${card} ${load}/run.sh generator-up
    ${r} =    Load Run    churn
    ${churned} =    Set Variable    ${r}[phases][1][churn]
    Should Be True    ${churned}[cycles] > 0    no subscriber was churned: ${churned}
    Should Be Equal As Integers    ${churned}[bound]    ${churned}[asked]    ${churned}
    FOR    ${phase}    IN    @{r}[phases]
        FOR    ${direction}    IN    upstream    downstream
            # TRex in software mode does not count the probe that
            # arrives tagged (downstream); the box's ports are the
            # count there.
            ${probe} =    Set Variable    ${phase}[${direction}][probe]
            IF    'uncounted' not in $probe
                Should Be Equal As Integers    ${probe}[lost]    0    ${phase}[name] ${direction}: probes lost
            END
            Should Be Equal As Integers    ${phase}[${direction}][box_missed]    0    ${phase}[name] ${direction}: the box's ports missed frames
        END
    END

IMIX Held For Half An Hour
    [Documentation]    The soak, asked for by name (-v soak:yes): the mix
    ...    for thirty minutes with nothing lost, at ${soak-share} of the
    ...    rate this box held within half a percent in this run's
    ...    throughput search. The rate is the box's own, never a number written
    ...    here: 30 Gb/s each way was, and on the lab's nodes it sat at
    ...    three quarters of what the search finds and inside the range
    ...    where both ports of the ConnectX press on the one PCIe 3.0
    ...    link they share (osvbng #845, design/load.md), so the soak
    ...    measured the server. A host with more room soaks at more,
    ...    with nothing edited. The search is run first when this run
    ...    has not held one. Its half percent answer, not its zero loss
    ...    one: the zero loss trials fail on a single control frame the
    ...    box rightly consumed (osvbng #832), which put that answer at
    ...    17.9 Gb/s in one run and 41 in another on the same box, while
    ...    the half percent one read 42.2 to 42.9 in every run.
    [Tags]    slow
    Skip If    '${soak}' != 'yes'    asked for with -v soak:yes
    ${out} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "load")    modules=os
    ${found}    ${text} =    Run Keyword And Ignore Error    Get File    ${out}/search/result.json
    IF    '${found}' == 'PASS'
        ${search} =    Evaluate    json.loads($text)    modules=json
    ELSE
        ${search} =    Load Run    search
    END
    ${limit} =    Evaluate    [g["throughput_gbps"] for g in $search["search"] if g["loss_goal"] == 0.005][0]
    Should Be True    ${limit} > 0    the search held no rate within half a percent, so there is nothing to soak at
    ${rate} =    Evaluate    round(${soak-share} * ${limit}, 2)
    ${spec} =    Evaluate    json.dumps({"name": "IMIX held for half an hour, %s Gb/s each way, %s of the %s the search held" % ($rate, ${soak-share}, round(${limit}, 2)), "profile": "steady", "subscribers": 1000, "vlans": [200], "mix": "imix", "phases": [{"name": "soak", "gbps": $rate, "seconds": 1800}]})    modules=json
    Create File    ${out}/soak.json    ${spec}
    ${r} =    Load Run    soak    ${out}/soak.json
    Trial Should Lose Nothing    ${r}[phases][0]

*** Keywords ***
Config With Workers
    [Documentation]    The suite's configuration with the worker count
    ...    asked for, written beside the run's output.
    ${out} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "load")    modules=os
    Create Directory    ${out}
    ${text} =    Get File    ${CURDIR}/config/cp/config.json
    ${doc} =    Evaluate    json.loads($text)    modules=json
    Set To Dictionary    ${doc}[user-planes][user-plane][0][dataplane][config]    workers=${${workers}}
    ${path} =    Set Variable    ${out}/config.json
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    Create File    ${path}    ${dump}
    RETURN    ${path}

Load Run
    [Documentation]    One run of a profile: its result file as a
    ...    dictionary, after the run itself was judged valid (the three
    ...    counts agree and the generator kept every rate it was asked
    ...    for, except where a profile's later steps are meant to pass
    ...    what it can offer).
    [Arguments]    ${profile}    ${spec}=${CURDIR}/specs/${profile}.json
    ${out} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "load", $profile)    modules=os
    ${rc}    ${log} =    Run And Return Rc And Output    sudo LOAD_CARD=${card} ${load}/run.sh run ${spec} ${out} ${up} 2>&1
    Should Be Equal As Integers    ${rc}    0    the ${profile} run failed: ${log}
    ${text} =    Get File    ${out}/result.json
    ${r} =    Evaluate    json.loads($text)    modules=json
    Should Be True    ${r}[valid][ok]    the ${profile} run is not the box's figure: ${r}[valid][reason]
    Log    report: ${out}/report.html    console=yes
    RETURN    ${r}

Trial Should Lose Nothing
    [Documentation]    Both directions by the ports' counts and by the
    ...    probe stream. A profile behind two tags names the one
    ...    direction it has a probe in (loadrig.py, load_streams).
    [Arguments]    ${phase}    @{probed}
    IF    not $probed
        @{probed} =    Create List    upstream    downstream
    END
    FOR    ${direction}    IN    upstream    downstream
        Should Be True    ${phase}[${direction}][lost] <= 0    ${phase}[name] ${direction}: ${phase}[${direction}][lost] frames lost
        IF    $direction in $probed
            Should Be Equal As Integers    ${phase}[${direction}][probe][lost]    0    ${phase}[name] ${direction}: probes lost
        END
        Should Be Equal As Integers    ${phase}[${direction}][box_missed]    0    ${phase}[name] ${direction}: the box's ports missed frames
    END

Addresses Held
    [Documentation]    How many addresses of the subscribers' pool are
    ...    leased, as the control plane's state has it.
    ${out} =    Get State    ${cp}    /subscriber-management/ipv4-pools/ipv4-pool[name=homes]/state
    ${m} =    Should Match Regexp    ${out}    "allocated": (\\d+)
    RETURN    ${{ int($m[1]) }}

Addresses Held Should Be
    [Arguments]    ${expected}
    ${held} =    Addresses Held
    Should Be Equal As Integers    ${held}    ${expected}    the pool holds ${held} leases, ${expected} before the run

Workers Should Share The Load
    [Documentation]    LOAD-8: the NIC's hash spread the flows, so each
    ...    worker took in a share of the packets within a tenth of the
    ...    mean over the trial.
    [Arguments]    ${r}
    ${shares} =    Evaluate    (lambda a, b: [b["threads"][t]["rx_packets"] - a["threads"][t]["rx_packets"] for t in b["threads"] if t != "0"])([s for s in $r["box"]["samples"] if s["t"] <= $r["phases"][0]["t_start"]][-1], [s for s in $r["box"]["samples"] if s["t"] >= $r["phases"][0]["t_end"] + 2][0])
    ${mean} =    Evaluate    sum($shares) / len($shares)
    FOR    ${share}    IN    @{shares}
        Should Be True    abs(${share} - ${mean}) <= 0.1 * ${mean}    a worker took ${share} packets, the mean is ${mean}: ${shares}
    END

Compose Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Deploy Box
    # A standing box (KEEP_LAB, ADR 0063) is left as it stands, so a
    # case run by itself with lab-case finds the box the last run left.
    # The suite has no topology for Lab Is Standing: the box's user
    # plane running is the standing lab.
    ${keep} =    Lab Is Kept
    ${rc}    ${running} =    Run And Return Rc And Output    docker inspect -f '{{.State.Running}}' ${up}
    IF    ${keep} and $running == 'true'    RETURN
    Run And Return Rc And Output    ${compose} down -v
    Run And Return Rc And Output    docker volume rm osvbng_cp-data osvbng_up-data
    Run And Return Rc And Output    sudo ${load}/node.sh restore

Destroy Box
    ${keep} =    Lab Is Kept
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${container}    IN    ${cp}    ${up}    ${redis}
        Run And Return Rc And Output    docker logs ${container} > ${TEST_LOG_DIR}/${lab-name}-${container}.log 2>&1
    END
    IF    ${keep}    RETURN
    Run And Return Rc And Output    sudo LOAD_CARD=${card} ${load}/run.sh generator-down
    Run And Return Rc And Output    sudo ${peer} release
    Run And Return Rc And Output    ${compose} down -v
    Host Should Succeed    LOAD_CARD=${card} ${load}/node.sh give-card
    Run And Return Rc And Output    sudo ${load}/node.sh restore
