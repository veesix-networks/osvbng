# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A user plane on a card's virtual functions receives on every queue the
function has, whatever its worker count. It asks for a queue a worker,
and a function has fewer than a whole port: an X520's has four, or two
once its port has 32 functions or more, and an X710's sixteen. Asked for
more than that, VPP gave the port one queue and said nothing, so one
worker received everything (osvbng-vpp patch 0024).

The box is deploy/box on the first function of each port, with
${workers} workers. The peer node sends the probe's 128 flows a kind
into the port (tests/lib/spread-probe.py) and the case reads each
frame's queue from VPP's trace. What each kind did is printed: this is
also how a card's virtual function is measured for
docs/hardware/virtual-functions.md.

The node's Intel 10G card, the X520 on one node and the X710 on the
other. The ConnectX's functions have more queues than a server has cores.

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
${lab-name}         osvbng-vf-queues
${box}              ${CURDIR}/../../deploy/box
${card}             0000:37:00
${box-env}          ${CURDIR}/../67-load-steady/box-x520.env
${compose}          docker compose --env-file ${box-env} -f ${box}/docker-compose.yml -f ${box}/nic-vfio.yml
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${logical-up}       up-box-1
${vf}               ${CURDIR}/../lib/vf.sh
${peer}             ${CURDIR}/../lib/peer.sh
${probe}            ${CURDIR}/../lib/spread-probe.py
# More than an X520's function has queues.
${workers}          6

*** Test Cases ***
The Control Plane Takes A User Plane With Six Workers
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    ${text} =    Get File    ${CURDIR}/../66-load-mlx5/config/cp/config.json
    ${doc} =    Evaluate    json.loads($text)    modules=json
    Set To Dictionary    ${doc}[user-planes][user-plane][0][dataplane][config]    workers=${${workers}}
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    Create Directory    ${TEST_LOG_DIR}
    Create File    ${TEST_LOG_DIR}/${lab-name}-config.json    ${dump}
    Configure CP Should Succeed    ${cp}    ${TEST_LOG_DIR}/${lab-name}-config.json
    Host Should Succeed    ${peer} take vf-queues

A Function Of Eight Receives On Every Queue It Has
    ${queues} =    Queues Received On With Functions    8
    ${driver} =    Card Driver
    ${has} =    Set Variable If    '${driver}' == 'ixgbe'    4    ${workers}
    Should Be Equal As Integers    ${queues}    ${has}

A Function Of Thirty Two Receives On Every Queue It Has
    [Documentation]    An 82599 shares its queues out by how many
    ...    functions a port has: two each from 32 on.
    ${queues} =    Queues Received On With Functions    32
    ${driver} =    Card Driver
    ${has} =    Set Variable If    '${driver}' == 'ixgbe'    2    ${workers}
    Should Be Equal As Integers    ${queues}    ${has}

*** Keywords ***
Queues Received On With Functions
    [Documentation]    The user plane started on functions of ports that
    ...    have ${count} each. It has the lesser of its workers and what
    ...    the function offers, and IPv4 and IPv6 arrive on all of them.
    [Arguments]    ${count}
    Compose Should Succeed    rm -sf up
    ${made} =    Host Should Succeed    ${vf} take ${card} ${count}
    ${functions} =    Split To Lines    ${made}
    ${ports} =    Set Variable    access0:${functions}[-2];core0:${functions}[-1]
    ${rc}    ${out} =    Run And Return Rc And Output    OSVBNG_DPDK_PORTS="${ports}" ${compose} up -d up 2>&1
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait For UP Attached    ${up}    120s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    Host Should Succeed    ${peer} link ${card}.0 up
    Wait For Port Link    ${cp}    ${logical-up}    access0    up
    ${shown} =    Execute VPP Command    ${up}    show hardware-interfaces access0
    ${m} =    Get Regexp Matches    ${shown}    rx: queues (\\d+) \\(max (\\d+)\\)    1    2
    ${queues}    ${offered} =    Set Variable    ${m}[0]
    Should Be Equal As Integers    ${queues}    ${{min(int($workers), int($offered))}}    ${queues} queues of the ${offered} offered
    ${mac} =    Get Regexp Matches    ${shown}    Ethernet address ([0-9a-f:]{17})    1
    Execute VPP Command    ${up}    clear trace
    Execute VPP Command    ${up}    trace add dpdk-input 9000
    Host Should Succeed    ${peer} probe ${card}.0 ${mac}[0]
    ${trace} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}-${count}-trace.txt
    Host Should Succeed    docker exec ${up} vppctl -s ${VPPCTL_SOCK} show trace max 9000 > ${trace}
    # Not a verdict on every kind: a function hashes less than its port
    # and receives only the VLANs it has.
    ${rc}    ${out} =    Run And Return Rc And Output    python3 -I ${probe} read ${trace} ${queues}
    Log    \n${count} functions a port, ${queues} queues of ${offered}\n${out}    console=yes
    FOR    ${version}    IN    4    6
        ${line} =    Get Lines Containing String    ${out}    IPoE IPv${version}, untagged
        ${counts} =    Evaluate    [int(n) for n in re.search(r'\\[(.*)\\]', $line)[1].split(',')]    modules=re
        Should Be Equal As Integers    ${{sum($counts)}}    128    ${line}
        Should Be True    min($counts) > 0    a queue received nothing: ${line}
    END
    RETURN    ${queues}

Card Driver
    ${modalias} =    Host Should Succeed    cat /sys/bus/pci/devices/${card}.0/modalias
    ${driver} =    Host Should Succeed    modprobe -R ${modalias} | head -1
    RETURN    ${driver}

Compose Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Deploy Box
    ${keep} =    Lab Is Kept
    ${rc}    ${running} =    Run And Return Rc And Output    docker inspect -f '{{.State.Running}}' ${cp}
    IF    ${keep} and $running == 'true'    RETURN
    Run And Return Rc And Output    ${compose} down -v
    Run And Return Rc And Output    docker volume rm osvbng_cp-data osvbng_up-data

Destroy Box
    ${keep} =    Lab Is Kept
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${container}    IN    ${cp}    ${up}    ${redis}
        Run And Return Rc And Output    docker logs ${container} > ${TEST_LOG_DIR}/${lab-name}-${container}.log 2>&1
    END
    IF    ${keep}    RETURN
    Run And Return Rc And Output    sudo ${peer} release
    Run And Return Rc And Output    ${compose} down -v
    Host Should Succeed    ${vf} give ${card}
