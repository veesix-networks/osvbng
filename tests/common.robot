# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       Lab plumbing shared by every suite: containerlab
...                 deploy and destroy, container logs, VPP CLI, log
...                 waits and the coverage harvest (ADR 0027). Product
...                 keywords live in osvbng.robot, blaster ones in
...                 bngblaster.robot. v0's tests/common.robot is the
...                 structural reference; nothing here is osvbng's.
Library             OperatingSystem
Library             String
Library             Process
Library             Collections

*** Variables ***
# containerlab needs root; docker does not on the build host.
${CLAB_BIN}             sudo containerlab
# A deploy holds one lock for the whole host, whoever runs it, and is
# bounded. The hw run 47805353742 (2026-12-07) sat four hours in a
# containerlab deploy that never returned, started while a session's
# lab stood on the same host: the lock was a file per user in /tmp
# (fs.protected_regular refuses opening another user's file there), so
# the runner's deploy and the session's never excluded each other. The
# lock is root's now, in /run, which is not sticky; exit 75 is flock's
# wait running out, 124 the deploy's.
${CLAB_DEPLOY}          sudo --preserve-env=OSVBNG_LAB_CPUSET,OSVBNG_LAB_FAULT_WINDOW flock -w 300 -E 75 /run/osvbng-clab-deploy.lock timeout -k 30 900 containerlab deploy
${VPPCTL_SOCK}          /run/vpp/cli.sock
# The CP journal and configuration, bound from the host by every
# topology so a suite can wipe or keep parts of it (the CP image is
# distroless; nothing inside can).
${CP_DATA}              /tmp/vbng-lab/cp-data
${TEST_LOG_DIR}         ${CURDIR}/out/logs
${COVER_SCRIPT}         ${CURDIR}/lib-cover.sh
${RADIUS_DETAIL_SCRIPT}    ${CURDIR}/lib/radius-detail.sh

*** Keywords ***
Lab Is Kept
    [Documentation]    True under KEEP_LAB (tests/rf-run.sh --keep, ADR
    ...    0063): the run leaves its topology standing and the suite-
    ...    level fixtures leave the lab's processes alone.
    ${keep} =    Get Environment Variable    KEEP_LAB    ${EMPTY}
    RETURN    ${{ $keep != '' }}

Lab Cpuset
    [Documentation]    The CPUs a topology pins a user plane to where it
    ...    proves VPP's placement inside a cpuset (ADR 0050 point 8;
    ...    tests/01's topology and the suites that deploy it): three
    ...    CPUs without CPU 0, so a main core counted from the set's
    ...    first CPU is told from one counted from the host's. 2,12,14
    ...    on a host that has them, which also keeps the set from being
    ...    a run of neighbours; 1,2,3 on a smaller one, since a set
    ...    naming a CPU the host lacks is refused by Docker and every
    ...    case of four suites failed at deploy on a 4-CPU host (osvbng
    ...    #829). OSVBNG_LAB_CPUSET names another. The topology reads
    ...    the same variable, with 2,12,14 where it is unset.
    ${given} =    Get Environment Variable    OSVBNG_LAB_CPUSET    ${EMPTY}
    IF    '${given}' != ''    RETURN    ${given}
    ${cpus} =    Evaluate    os.cpu_count()    modules=os
    ${set} =    Set Variable If    ${cpus} >= 15    2,12,14    1,2,3
    RETURN    ${set}

Lab Is Standing
    [Documentation]    True when the run is kept and the topology's
    ...    containers are already running: a later run on the standing
    ...    lab, whose setup skips what the first run made. A setup
    ...    keyword that does more than deploy asks this and returns.
    [Arguments]    ${topology}
    ${keep} =    Lab Is Kept
    IF    not ${keep}    RETURN    ${False}
    ${rc}    ${count} =    Run And Return Rc And Output
    ...    ${CLAB_BIN} inspect -t ${topology} --format json 2>/dev/null | python3 -c "import sys,json; d=json.load(sys.stdin); cs=d['containers'] if 'containers' in d else [c for labs in d.values() for c in labs]; print(len(cs))" 2>/dev/null || echo 0
    RETURN    ${{ $rc == 0 and $count.strip().isdigit() and int($count) > 0 }}

In A Test
    [Documentation]    False in a suite setup or teardown, where Robot
    ...    defines no test name; the suite-level fixtures of a kept lab
    ...    use it to tell their own call from a case's.
    ${name} =    Get Variable Value    ${TEST NAME}    ${EMPTY}
    RETURN    ${{ $name != '' }}

Deploy Topology
    [Documentation]    Fresh CP data directory, then deploy under a
    ...    host-wide lock (concurrent deploys race each other's
    ...    network setup). On a standing lab (KEEP_LAB and the
    ...    containers running) neither: the CP keeps its journal.
    ...    A topology with no CP node says fresh_cp=${False}: the
    ...    directory is one path for the whole host, and removing it
    ...    takes the journal and the configuration from under whatever
    ...    lab is running beside this one (tests/56 did that to a
    ...    nightly's suites 35 and 46 on 2026-12-09).
    ...    The argument must not be named after the directory: Robot
    ...    reads a variable's name without case or underscores, so an
    ...    argument called cp_data was ${CP_DATA} inside this keyword,
    ...    the wipe ran `rm -rf True`, and every suite after the first on
    ...    a host started on the suite before's journal (#563; found on
    ...    the mlx5 host, where tests/20, 22 and 32 failed at their
    ...    first commit). The directory is checked empty so a wipe that
    ...    did not happen fails here, by name.
    ...    fault_window is the fault window of both sides, for a
    ...    topology that reads OSVBNG_LAB_FAULT_WINDOW and a case whose
    ...    subject is the window; every other deploy has the product's.
    [Arguments]    ${topology}    ${fresh_cp}=${True}    ${fault_window}=${EMPTY}
    ${standing} =    Lab Is Standing    ${topology}
    IF    ${standing}
        Log    lab standing, deploy skipped (KEEP_LAB)    console=yes
        RETURN
    END
    IF    ${fresh_cp}
        ${rc}    ${out} =    Run And Return Rc And Output    sudo rm -rf ${CP_DATA} && sudo mkdir -p ${CP_DATA} && sudo ls -A ${CP_DATA}
        Should Be Equal As Integers    ${rc}    0    the CP data directory ${CP_DATA} was not made fresh: ${out}
        Should Be Empty    ${out}    the CP data directory ${CP_DATA} is not empty after the wipe: ${out}
    END
    # containerlab lists every container on the host and inspects each;
    # another project's container removed in between fails the deploy
    # with "Could not list containers: container ... cannot be found"
    # (seen while other stacks churned on the build host; containerlab
    # wraps the line, so the match is on its start). That one error is
    # retried; any other fails at once.
    # The cpuset a topology gives a user plane is the host's to have
    # (Lab Cpuset): containerlab reads it from its environment, which
    # sudo passes on for this one name (${CLAB_DEPLOY}).
    ${cpuset} =    Lab Cpuset
    FOR    ${attempt}    IN RANGE    3
        ${rc}    ${output} =    Run And Return Rc And Output
        ...    OSVBNG_LAB_CPUSET=${cpuset} OSVBNG_LAB_FAULT_WINDOW=${fault_window} ${CLAB_DEPLOY} -t ${topology} --reconfigure
        Log    ${output}
        IF    ${rc} == 0 or 'Could not list containers' not in $output    BREAK
        Log    deploy raced a container removal, retrying    console=yes
    END
    # flock's own exit on a lock it waited 300 s for is told apart from
    # containerlab's (the first nightly read a lock another suite's
    # stray deploy held as forty "deploy failed" without a word of why).
    Should Not Be Equal As Integers    ${rc}    75    another containerlab deploy held the deploy lock for over 300 s
    Should Not Be Equal As Integers    ${rc}    124    containerlab deploy did not return in 900 s (another lab standing on this host?)
    Should Be Equal As Integers    ${rc}    0    containerlab deploy failed

Destroy Topology
    [Documentation]    Stops the instrumented nodes first (SIGTERM
    ...    writes their coverage counters; a plain destroy kills
    ...    them), captures every container's log, then destroys. A
    ...    kept lab is left standing with its logs captured.
    [Arguments]    ${topology}    @{stop_first}
    ${keep} =    Lab Is Kept
    IF    ${keep}
        Capture Container Logs    ${topology}
        Log    lab kept standing (KEEP_LAB); make lab-down destroys it    console=yes
        RETURN
    END
    FOR    ${container}    IN    @{stop_first}
        Run And Return Rc And Output    docker stop -t 15 ${container}
    END
    Capture Container Logs    ${topology}
    ${rc}    ${output} =    Run And Return Rc And Output
    ...    ${CLAB_BIN} destroy -t ${topology} --cleanup
    Log    ${output}

Capture Container Logs
    [Arguments]    ${topology}
    Create Directory    ${TEST_LOG_DIR}
    ${rc}    ${containers} =    Run And Return Rc And Output
    ...    ${CLAB_BIN} inspect -t ${topology} --format json 2>/dev/null | python3 -c "import sys,json; d=json.load(sys.stdin); cs=d['containers'] if 'containers' in d else [c for labs in d.values() for c in labs]; print(' '.join(c['name'] for c in cs))" 2>/dev/null || true
    IF    '${containers}' != ''
        @{list} =    Split String    ${containers}
        FOR    ${container}    IN    @{list}
            ${result} =    Run Process    docker    logs    ${container}
            ...    stdout=${TEST_LOG_DIR}/${container}.log    stderr=STDOUT
            Log    container log for ${container} at ${TEST_LOG_DIR}/${container}.log (rc=${result.rc})    console=yes
            # FreeRADIUS's accounting detail is what an accounting case
            # failed against, and it lives only in the container: a
            # directory per client by default, one file for every
            # client where a suite replaced the module (tests/29).
            IF    'freeradius' in '${container}'
                Run Process    docker    exec    ${container}    sh    -c    cat /var/log/freeradius/radacct/*/detail-* /var/log/freeradius/radacct/detail-* 2>/dev/null
                ...    stdout=${TEST_LOG_DIR}/${container}.detail    stderr=STDOUT
            END
            # bngblaster's own log and last report carry the session's
            # and each flow's timing a traffic case failed on; they too
            # live only in the container (bngblaster.robot's paths).
            IF    'subscribers' in '${container}'
                Run Process    docker    exec    ${container}    cat    /tmp/bngblaster.log
                ...    stdout=${TEST_LOG_DIR}/${container}.bngblaster.log    stderr=STDOUT
                Run Process    docker    exec    ${container}    cat    /tmp/report.json
                ...    stdout=${TEST_LOG_DIR}/${container}.report.json    stderr=STDOUT
            END
        END
    END

Docker Exec
    [Documentation]    Runs a shell command in a container; returns rc
    ...    and output. Assertions on the rc are the caller's.
    [Arguments]    ${container}    ${command}
    ${rc}    ${output} =    Run And Return Rc And Output
    ...    docker exec ${container} sh -c '${command}'
    RETURN    ${rc}    ${output}

Docker Exec Should Succeed
    [Arguments]    ${container}    ${command}
    ${rc}    ${output} =    Docker Exec    ${container}    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command} in ${container}: ${output}
    RETURN    ${output}

Netns Exec
    [Documentation]    Runs a host command inside a container's network
    ...    namespace (nsenter on its init process): iproute2, ss and
    ...    iptables for images that carry none, the distroless CP and
    ...    FreeRADIUS among them. Returns rc and output.
    [Arguments]    ${container}    ${command}
    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${container}
    ${rc}    ${output} =    Run And Return Rc And Output
    ...    sudo nsenter -t ${pid}[1] -n sh -c '${command}'
    RETURN    ${rc}    ${output}

Netns Exec Should Succeed
    [Arguments]    ${container}    ${command}
    ${rc}    ${output} =    Netns Exec    ${container}    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command} in ${container}'s namespace: ${output}
    RETURN    ${output}

Count Log Lines
    [Documentation]    Fixed-string count of a pattern (and optionally a
    ...    second string on the same line) in a container's log; the CP
    ...    and UP log JSON, so patterns carry their quotes.
    [Arguments]    ${container}    ${pattern}    ${also}=${EMPTY}
    ${rc}    ${count} =    Run And Return Rc And Output
    ...    docker logs ${container} 2>&1 | grep -F -- '${pattern}' | grep -cF -- '${also}' || true
    RETURN    ${count}

Log Line Number
    [Documentation]    The n-th line (from 1) matching pattern and a
    ...    second string, empty when there are fewer; with a count taken
    ...    before an action it is the first line the action caused.
    [Arguments]    ${container}    ${pattern}    ${n}    ${also}=${EMPTY}
    ${rc}    ${line} =    Run And Return Rc And Output
    ...    docker logs ${container} 2>&1 | grep -F -- '${pattern}' | grep -F -- '${also}' | sed -n '${n}p'
    RETURN    ${line}

Log Line Present
    [Arguments]    ${container}    ${pattern}    ${also}=${EMPTY}
    ${rc}    ${output} =    Run And Return Rc And Output
    ...    docker logs ${container} 2>&1 | grep -F -- '${pattern}' | grep -qF -- '${also}'
    Should Be Equal As Integers    ${rc}    0    no "${pattern}" ${also} in ${container} yet

Wait For Log Line
    [Documentation]    Waits for a line with pattern (and optionally a
    ...    second string on the same line) in the container's log.
    [Arguments]    ${container}    ${pattern}    ${timeout}=60s    ${also}=${EMPTY}
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Log Line Present    ${container}    ${pattern}    ${also}

Log Count Exceeds
    [Arguments]    ${container}    ${pattern}    ${previous}
    ${count} =    Count Log Lines    ${container}    ${pattern}
    Should Be True    ${count} > ${previous}    no new "${pattern}" in ${container} (still ${count})

Wait For New Log Line
    [Documentation]    Waits for the pattern's count to pass a count
    ...    taken before the action; docker logs survive restarts, so a
    ...    plain presence wait would match the previous life.
    [Arguments]    ${container}    ${pattern}    ${previous}    ${timeout}=60s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Log Count Exceeds    ${container}    ${pattern}    ${previous}

Last Log Line
    [Documentation]    The most recent line matching pattern (and a
    ...    second string), empty when none.
    [Arguments]    ${container}    ${pattern}    ${also}=${EMPTY}
    ${rc}    ${line} =    Run And Return Rc And Output
    ...    docker logs ${container} 2>&1 | grep -F -- '${pattern}' | grep -F -- '${also}' | tail -1
    RETURN    ${line}

Execute VPP Command
    [Arguments]    ${container}    ${command}
    ${rc}    ${output} =    Run And Return Rc And Output
    ...    docker exec ${container} vppctl -s ${VPPCTL_SOCK} ${command} | tr -d '\\r'
    RETURN    ${output}

Reset Coverage
    [Documentation]    No reset on a kept lab: the development cycle
    ...    measures no coverage (ADR 0063), and a reset would remove
    ...    the running processes' counter directories. The directories
    ...    the topology binds are still made, or a kept lab's first
    ...    deploy fails on a node name the box has not run before.
    [Arguments]    ${nodes}
    ${keep} =    Lab Is Kept
    ${command} =    Set Variable If    ${keep}    ensure    reset
    ${result} =    Run Process    ${COVER_SCRIPT}    ${command}    ${nodes}
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout} ${result.stderr}

Harvest Coverage
    [Arguments]    ${suite}    ${nodes}
    ${keep} =    Lab Is Kept
    IF    ${keep}    RETURN
    ${result} =    Run Process    ${COVER_SCRIPT}    harvest    ${suite}    ${nodes}
    Log    ${result.stdout} ${result.stderr}    console=yes

Start Bridge Capture
    [Documentation]    tcpdump on a host bridge: the bridge device sees
    ...    every frame the bridge floods, which is where an access
    ...    network's broadcast lands. Epoch timestamps and link-layer
    ...    addresses on every line; filter in tcpdump's own syntax.
    [Arguments]    ${bridge}    ${filter}    ${file}
    Remove File    ${file}
    ${handle} =    Start Process    sudo    tcpdump    -i    ${bridge}    -l    -tt    -nn    -e    ${filter}    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}

Stop Bridge Capture
    [Documentation]    Interrupts the capture so tcpdump flushes, then
    ...    returns what it wrote.
    [Arguments]    ${handle}    ${bridge}    ${file}
    Run And Return Rc And Output    sudo pkill -INT -f "tcpdump -i ${bridge}"
    Wait For Process    ${handle}    timeout=10s
    ${out} =    Get File    ${file}
    RETURN    ${out}

File Should Contain
    [Arguments]    ${file}    ${text}
    ${content} =    Get File    ${file}
    Should Contain    ${content}    ${text}

Create Host Bridge
    [Documentation]    A containerlab bridge node is a host Linux
    ...    bridge that must exist before deploy. On a kept lab a bridge
    ...    that exists is the standing lab's access network and stays.
    [Arguments]    ${name}
    ${keep} =    Lab Is Kept
    ${rc}    ${out} =    Run And Return Rc And Output    ip link show ${name}
    IF    ${keep} and ${rc} == 0    RETURN
    Run And Return Rc And Output    sudo ip link del ${name}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo ip link add ${name} type bridge && sudo ip link set ${name} up
    Should Be Equal As Integers    ${rc}    0    ${out}

Stop A Background Deploy
    [Documentation]    Ends a containerlab deploy a suite started in the
    ...    background and no longer wants. The deploy runs under sudo,
    ...    so the process Robot holds is not the suite's user's to
    ...    signal: Terminate Process ended nothing, and a failed
    ...    tests/48 left its deploy holding the host's deploy lock for
    ...    its fifteen minutes, which the next two suites waited out and
    ...    failed on (the release cycle of 2026-12-23). containerlab
    ...    cancels its work on SIGTERM and the lock goes with it.
    [Arguments]    ${process}    ${topology}
    Run And Return Rc And Output    sudo pkill -TERM -f "containerlab deploy -t ${topology}"
    Wait For Process    ${process}    timeout=60s    on_timeout=kill

Delete Host Bridge
    [Arguments]    ${name}
    ${keep} =    Lab Is Kept
    IF    ${keep}    RETURN
    Run And Return Rc And Output    sudo ip link del ${name}

Forget MAC On Bridge
    [Documentation]    Deletes the bridge's learned entry for a MAC on
    ...    one port, so the next frame to it floods to every port, as an
    ...    access network does before it learns a MAC or after it ages
    ...    one out. An entry that is not there is not an error.
    [Arguments]    ${port}    ${mac}
    Run And Return Rc And Output    sudo bridge fdb del ${mac} dev ${port} master

Bridge Should Hold MAC On
    [Documentation]    The host bridge's learned entry for a MAC names
    ...    the port given: where the access network now sends frames
    ...    addressed to it.
    [Arguments]    ${bridge}    ${mac}    ${port}
    # The table is read first and on its own: a `bridge` that did not
    # run (it lives in /usr/sbin, which a PATH handed to sudo by hand
    # can lack) is a suite that cannot see, never a MAC on the wrong
    # port. Read through a pipe, its failure was an empty answer, and
    # this case was red on a lab node for two days for that reason.
    ${rc}    ${table} =    Run And Return Rc And Output    bridge fdb show br ${bridge}
    Should Be Equal As Integers    ${rc}    0    the bridge tool did not read ${bridge} (is /usr/sbin on the PATH?): ${table}
    ${out} =    Evaluate    (lambda table, mac: '\\n'.join(l for l in table.splitlines() if mac in l.lower() and 'permanent' not in l))($table, $mac.lower())
    Should Match Regexp    ${out}    (?m)^\\S+ dev ${port} master    ${bridge} holds ${mac} elsewhere than ${port}: ${out}
    Should Not Match Regexp    ${out}    (?m)^\\S+ dev (?!${port} )\\S+ master    ${bridge} holds ${mac} on a second port: ${out}

Set Bridge Port Link
    [Documentation]    Brings one port of the host bridge up or down:
    ...    the bridge side of the veth to a member's access port, so the
    ...    member's kernel interface loses or regains its carrier
    ...    (NO-CARRIER on a veth whose peer is down). This is the lab's
    ...    access network signalling a logical port's state (TR-459
    ...    4.4.7, 4.5.47.4), the only signal a host port has.
    [Arguments]    ${port}    ${state}
    ${rc}    ${out} =    Run And Return Rc And Output    sudo ip link set ${port} ${state}
    Should Be Equal As Integers    ${rc}    0    ${out}

Log Line Time
    [Documentation]    The epoch time of a JSON log line's "time" field,
    ...    for ordering events across containers on one host.
    [Arguments]    ${line}
    ${stamp} =    Get Regexp Matches    ${line}    "time":"([^"]+)"    1
    ${t} =    Evaluate    datetime.datetime.fromisoformat($stamp[0]).timestamp()    modules=datetime
    RETURN    ${t}
