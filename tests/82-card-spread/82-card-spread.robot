# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
A card gives each kind of frame osvbng carries to every worker, itself
(osvbng #726). A worker polls one receive queue of a port and the card
picks the queue from what it reads in a frame. As VPP configured the
cards that was the IP header alone, so PPPoE, IP behind two tags on
some cards and whatever an L2 line carries all arrived on queue 0, and
one worker received a port's whole upstream. The user plane now tells
a card that can to spread those by their MAC addresses, in its own
hardware (osvbng-vpp patch 0018), and an 82599 to read IP behind two
tags (patch 0019).

The box is deploy/box on one card of an osvbng-dut node, as tests/66
and tests/67 run it, with ${workers} workers. The peer node sends 128
flows of each kind into the access port (tests/lib/spread-probe.py),
VPP traces every frame it receives, and the case reads which queue
each arrived on. Nothing here is a rate: a frame's queue is the card's
choice, the same at one frame a second and at line rate.

A kind a card is known not to spread is named in @{one-queue}, with
why, and is reported, not hidden. A kind not named there that arrives
on one queue, or loses a frame, fails the case.

The ConnectX-5 by default. The node's 10G card (the X520 on one node,
the X710 on the other; like slots, so one address):

    make lab suite=82-card-spread ROBOT_ARGS="-v card:0000:37:00 -v box-env:$PWD/tests/67-load-steady/box-x520.env -v overlay:nic-vfio.yml"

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
${lab-name}         osvbng-card-spread
${box}              ${CURDIR}/../../deploy/box
${card}             0000:12:00
# The function of the card the box's env file gives access0.
${port}             0
${box-env}          ${CURDIR}/../66-load-mlx5/box.env
${overlay}          nic-mlx5.yml
${compose}          docker compose --env-file ${box-env} -f ${box}/docker-compose.yml -f ${box}/${overlay}
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${logical-up}       up-box-1
${load}             ${CURDIR}/../lib/load
${peer}             ${CURDIR}/../lib/peer.sh
${probe}            ${CURDIR}/../lib/spread-probe.py
${workers}          6
# What each driver is known to deliver to one queue, as globs over a
# kind's name and tags:
# - every call of one L2TP tunnel that is not the box's is one UDP flow
#   to any card; one that ends at the box is spread by its session ids
#   (#882), on an X710 behind two tags for the outer TPID of the port's
#   circuits (0x8100 here), and on an 82599 a call at a time, once it
#   holds the calls: this probe has none, so there it is tests/67's;
# - one pair of MAC addresses whose frames differ in the C-VLAN alone
#   has nothing a card here hashes;
# - the X710 family does not read IP behind two tags, so IP from one
#   MAC pair behind two tags has the pair's hash;
# - the 82599 hashes IP alone, behind two tags only in its double VLAN
#   mode and then for one outer TPID (0x8100 here, the circuits'), and
#   has no hash for PPPoE, MPLS or an unknown ethertype (#883). A
#   worker shares those out on a port that has them, the cases after
#   (#908, #909).
@{one-queue-all}    L2TP, one tunnel*    One MAC pair*
@{one-queue-i40e}    L2TP, a tunnel a flow, two tags*    L2TP to the box*two tags 0x88a8
@{one-queue-ixgbe}    L2TP to the box*    PPPoE*    L2 line*    MPLS*    *two tags 0x88a8

*** Test Cases ***
The Box Comes Up On The Card With Its Workers
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    ${text} =    Get File    ${CURDIR}/../66-load-mlx5/config/cp/config.json
    ${doc} =    Evaluate    json.loads($text)    modules=json
    Set To Dictionary    ${doc}[user-planes][user-plane][0][dataplane][config]    workers=${${workers}}
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    ${config} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}-config.json
    Create Directory    ${TEST_LOG_DIR}
    Create File    ${config}    ${dump}
    Configure CP Should Succeed    ${cp}    ${config}
    Host Should Succeed    LOAD_CARD=${card} ${load}/node.sh take-card
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    120s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    Host Should Succeed    ${peer} take card-spread

The Card Is Told To Spread What It Does Not Hash
    [Documentation]    osvbng-vpp patches 0018 and 0019: a ConnectX and
    ...    an X710 are given rules for the frames they find no IP in,
    ...    each of their ${workers} queues named; an 82599 has no such
    ...    hash and is put in its double VLAN mode by the circuits with
    ...    two tags. No rule was refused.
    ${driver} =    Card Driver
    ${log} =    Execute VPP Command    ${up}    show logging
    Should Not Contain    ${log}    was refused
    IF    '${driver}' == 'ixgbe'
        Should Contain    ${log}    double VLAN mode on, outer TPID 0x8100
    ELSE
        Should Contain    ${log}    frames the device does not hash are spread over its ${workers} receive queues
        # With its rule tables a ConnectX spreads by both addresses,
        # which the box's SYS_RAWIO is for (ADR 0130 point 5).
        IF    '${driver}' == 'mlx5'    Should Contain    ${log}    receive queues by MAC address
    END

Frames Of Every Kind Arrive On Every Worker
    [Documentation]    128 flows of each kind from the peer node, each
    ...    frame's receive queue read from VPP's trace of dpdk-input.
    ...    IPoE, PPPoE and an unknown ethertype behind no tag, one and
    ...    two of either TPID, what an L2 line hands back, L2TP, MPLS
    ...    and IP from the core: none lost, and none on one queue but
    ...    the kinds this card is known not to spread.
    ${driver} =    Card Driver
    ${known} =    Create List    @{one-queue-all}
    IF    '${driver}' == 'i40e'    Append To List    ${known}    @{one-queue-i40e}
    IF    '${driver}' == 'ixgbe'    Append To List    ${known}    @{one-queue-ixgbe}
    ${mac} =    Access Port MAC
    # An L2 line's frames back to subscribers are for their MAC
    # addresses, not the port's.
    # The far end's port may have been down: frames sent while the
    # link trains are lost, so the box has to report its link first.
    Host Should Succeed    ${peer} link ${card}.${port} up
    Wait For Port Link    ${cp}    ${logical-up}    access0    up
    Execute VPP Command    ${up}    set interface promiscuous on access0
    Execute VPP Command    ${up}    clear trace
    Execute VPP Command    ${up}    trace add dpdk-input 9000
    Host Should Succeed    ${peer} probe ${card}.${port} ${mac}
    ${trace} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}-trace.txt
    Host Should Succeed    docker exec ${up} vppctl -s ${VPPCTL_SOCK} show trace max 9000 > ${trace}
    Execute VPP Command    ${up}    set interface promiscuous off access0
    ${globs} =    Evaluate    " ".join("'%s'" % g for g in $known)
    ${rc}    ${out} =    Run And Return Rc And Output    python3 -I ${probe} read ${trace} ${workers} ${globs}
    Log    ${out}    console=yes
    Should Be Equal As Integers    ${rc}    0    a kind of frame arrived on one queue or lost frames:\n${out}

MPLS Is Shared Out Where The Card Does Not Hash It
    [Documentation]    osvbng #908: with MPLS on for the port, the
    ...    eight MPLS kinds of the probe (128 flows each) are handed
    ...    over from the one worker they arrive on, to every other, and
    ...    a card that hashes MPLS never has the node.
    ${driver} =    Card Driver
    # MPLS goes on only where the default table exists, and a refusal is
    # text on the CLI, so the case reads back that it is on.
    Execute VPP Command    ${up}    mpls table add 0
    Execute VPP Command    ${up}    set interface mpls access0 enable
    ${on} =    Execute VPP Command    ${up}    show mpls interface
    Should Contain    ${on}    access0    MPLS is not on for the port
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    IF    '${driver}' != 'ixgbe'
        Should Not Contain    ${features}    dpdk-spread
    ELSE
        Should Contain    ${features}    dpdk-spread
        Kinds Are Shared Out    'MPLS*'
    END
    Execute VPP Command    ${up}    set interface mpls access0 disable
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Not Contain    ${features}    dpdk-spread    the node stayed on the port with MPLS off
    Execute VPP Command    ${up}    mpls table del 0

Circuits And Lines The Card Cannot Hash Are Shared Out
    [Documentation]    osvbng #909, an 82599: IP behind an outer tag of
    ...    0x88a8, on a port that reads 0x8100, and all that a layer 2
    ...    line carries. Each is handed over once the port has such a
    ...    circuit or line, and the node goes with the last of them.
    ${driver} =    Card Driver
    Skip If    '${driver}' != 'ixgbe'    the card spreads them itself
    Execute VPP Command    ${up}    create sub-interfaces access0 3999 dot1ad 101 inner-dot1q 5 exact-match
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Contain    ${features}    dpdk-spread
    Kinds Are Shared Out    'IPoE*two tags 0x88a8'
    Execute VPP Command    ${up}    delete sub-interface access0.3999
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Not Contain    ${features}    dpdk-spread    the node stayed on the port with the circuit gone
    Execute VPP Command    ${up}    bng_l2gw line access0 outer 101 last 101 transparent handoff core0
    ${lines} =    Execute VPP Command    ${up}    show bng_l2gw
    Should Contain    ${lines}    1 line(s)
    Kinds Are Shared Out    'L2 line*tag*' 'One MAC pair*'
    Execute VPP Command    ${up}    bng_l2gw line del access0 outer 101 transparent
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Not Contain    ${features}    dpdk-spread    the node stayed on the port with the line gone

The Card Goes Back As It Was Found
    [Documentation]    A stopped user plane ends its VPP through its
    ...    main loop, so the devices are closed: an 82599 is out of
    ...    its double VLAN mode (CTRL_EXT bit 26), which it would keep
    ...    through every reset short of a power cycle and which stops
    ...    the port's virtual functions receiving two tags.
    ${keep} =    Lab Is Kept
    Skip If    ${keep}    the box is kept standing
    Compose Should Succeed    stop up
    Host Should Succeed    LOAD_CARD=${card} ${load}/node.sh give-card
    ${driver} =    Card Driver
    Skip If    '${driver}' != 'ixgbe'    only the 82599 has the mode
    ${dev} =    Host Should Succeed    ls /sys/bus/pci/devices/${card}.${port}/net
    ${reg} =    Host Should Succeed    ethtool -d ${dev} | grep CTRL_EXT | grep -oE '0x[0-9a-fA-F]+$'
    Should Be True    (int('${reg}', 16) & 0x04000000) == 0    ${dev} is still in double VLAN mode: CTRL_EXT ${reg}

*** Keywords ***
Card Driver
    [Documentation]    The card's family, as the kernel driver for its
    ...    device id, whichever driver holds the port now.
    ${modalias} =    Host Should Succeed    cat /sys/bus/pci/devices/${card}.0/modalias
    ${driver} =    Host Should Succeed    modprobe -R ${modalias} | head -1
    ${driver} =    Set Variable If    '${driver}' == 'mlx5_core'    mlx5    ${driver}
    RETURN    ${driver}

Kinds Are Shared Out
    [Documentation]    The kinds the globs name, sent and traced: each
    ...    handed whole to every worker but the one that receives.
    [Arguments]    ${globs}
    ${mac} =    Access Port MAC
    Execute VPP Command    ${up}    set interface promiscuous on access0
    Execute VPP Command    ${up}    clear trace
    Execute VPP Command    ${up}    trace add dpdk-input 9000
    Host Should Succeed    ${peer} probe ${card}.${port} ${mac}
    ${trace} =    Set Variable    ${TEST_LOG_DIR}/${lab-name}-shared-trace.txt
    Host Should Succeed    docker exec ${up} vppctl -s ${VPPCTL_SOCK} show trace max 9000 > ${trace}
    Execute VPP Command    ${up}    set interface promiscuous off access0
    ${rc}    ${out} =    Run And Return Rc And Output    python3 -I ${probe} shared ${trace} ${{int($workers) - 1}} ${globs}
    Log    \n${out}    console=yes
    Should Be Equal As Integers    ${rc}    0    a kind was not shared out:\n${out}

Access Port MAC
    ${shown} =    Execute VPP Command    ${up}    show hardware-interfaces access0
    ${mac} =    Get Regexp Matches    ${shown}    Ethernet address ([0-9a-f:]{17})    1
    RETURN    ${mac}[0]

Compose Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

Deploy Box
    ${keep} =    Lab Is Kept
    ${rc}    ${running} =    Run And Return Rc And Output    docker inspect -f '{{.State.Running}}' ${up}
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
    Run And Return Rc And Output    sudo LOAD_CARD=${card} ${load}/node.sh give-card
