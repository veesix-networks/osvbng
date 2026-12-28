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

One Flow's Worker Is Found From Osvbng's Own State
    [Documentation]    ADR 0134 (osvbng #912): 200,000 packets of one
    ...    flow, and `show workers` names the queue they came by and the
    ...    worker that reads it, on its own CPU, with nothing asked of
    ...    VPP. Every worker is there with a queue of the port each. What
    ...    the state counted is what VPP counts for that worker.
    ${mac} =    Access Port MAC
    ${before} =    Access Queues
    Length Should Be    ${before}    ${${workers}}    a queue each: ${before}
    Host Should Succeed    ${peer} flow ${card}.${port} ${mac} 200000
    ${after} =    Access Queues
    ${rise} =    Evaluate    {q: ($after[q][1] - $before[q][1], $after[q][0]) for q in $after}
    Log    packets and worker of each queue: ${rise}    console=yes
    ${full} =    Evaluate    [q for q, (n, w) in $rise.items() if n >= 200000]
    Length Should Be    ${full}    1    one queue has the flow: ${rise}
    ${rest} =    Evaluate    sum(n for q, (n, w) in $rise.items() if q != ${full}[0])
    Should Be True    ${rest} < 1000    ${rest} packets on the other queues: ${rise}
    ${rows} =    CLI Table    ${cp}    workers
    Length Should Be    ${rows}    ${${workers}}
    ${cpus} =    Evaluate    {r['cpu'] for r in $rows}
    Length Should Be    ${cpus}    ${${workers}}    a CPU each: ${rows}
    ${worker} =    Evaluate    int($rise[${full}[0]][1])
    ${placement} =    Execute VPP Command    ${up}    show interface rx-placement
    ${thread} =    Evaluate    [int(part.split()[1]) for part in re.split(r'(?m)^(?=Thread )', $placement) if 'access0 queue ${full}[0] ' in part]    modules=re
    ${want} =    Evaluate    [${worker} + 1]
    Should Be Equal    ${thread}    ${want}    VPP has the queue on another worker: ${placement}

An Overloaded Worker Is Found From Osvbng's Own State
    [Documentation]    osvbng #912's exit: one flow, which a card can only
    ...    give to one queue, at more than a worker takes. The state alone
    ...    says that packets are lost, that they are lost for a full queue
    ...    and not for want of buffers, which queue and which worker it
    ...    is, and that the others have nothing to do.
    ${mac} =    Access Port MAC
    ${losses_before} =    Access Losses
    ${before} =    Access Queues
    ${flood} =    Start Process    ${peer} flood ${card}.${port} ${mac} 30    shell=True    stderr=STDOUT
    # VPP puts what a worker does in its statistics every ten seconds
    Sleep    22s    a whole interval is the flood's
    ${workers-table} =    Run CLI    ${cp}    show    workers    -over    3s
    ${rows} =    CLI Table    ${cp}    workers
    Process Should Be Running    ${flood}    the flood ended before it was looked at
    ${sent} =    Wait For Process    ${flood}    timeout=60s
    Should Be Equal As Integers    ${sent.rc}    0    ${sent.stdout}
    ${after} =    Access Queues
    ${losses} =    Access Losses
    Log    ${sent.stdout} packets sent\n${workers-table}    console=yes
    ${rise} =    Evaluate    {q: ($after[q][1] - $before[q][1], $after[q][0]) for q in $after}
    ${busiest} =    Evaluate    max((n, q) for q, (n, w) in $rise.items())[1]
    ${worker} =    Evaluate    int($rise[$busiest][1])
    ${rest} =    Evaluate    sum(n for q, (n, w) in $rise.items() if q != ${busiest})
    Should Be True    ${rest} * 1000 < ${rise}[${busiest}][0]    the flow is on more than one queue: ${rise}
    ${lost} =    Evaluate    int($losses['queue-full-drops']) - int($losses_before['queue-full-drops'])
    ${driver} =    Card Driver
    # A ConnectX also discards what it has no room to keep until a queue
    # takes it, which its kernel interface alone counts (osvbng #910).
    IF    '${driver}' == 'mlx5'
        ${card_says} =    Host Should Succeed    ethtool -S $(ls /sys/bus/pci/devices/${card}.${port}/net) | grep -w rx_discards_phy
        ${card_says} =    Evaluate    $card_says.split()[-1]
        Should Be Equal As Integers    ${losses}[port-buffer-drops]    ${card_says}    the state has not the card's own count
    END
    IF    ${lost} == 0 and '${driver}' != 'mlx5'
        Skip    one worker took all this 10G port gave, ${rise}[${busiest}][0] packets, so none was overloaded
    END
    Should Be True    ${lost} > 0    no worker was overloaded: ${sent.stdout} packets were sent, ${rise}
    Should Be Equal As Integers    ${losses}[no-buffer-drops]    ${losses_before}[no-buffer-drops]
    # 119 on a ConnectX-5, where an idle worker has 1
    ${full} =    Evaluate    [int(r['index']) for r in $rows if int(r['packets-per-poll']) >= 64]
    ${want} =    Evaluate    [${worker}]
    Should Be Equal    ${full}    ${want}    the state names ${full} as full and queue ${busiest} is worker ${worker}'s: ${rows}
    ${others} =    Evaluate    [r for r in $rows if int(r['index']) != ${worker} and int(r['packets-per-poll']) > 10]
    Should Be Empty    ${others}    other workers were busy: ${others}
    ${out} =    Get State    ${cp}    /user-planes/user-plane[name=${logical-up}]/load/buffer-pools
    Should Match Regexp    ${out}    "used": "[1-9]    the state has no buffer in use: ${out}

A Support Capture Under Traffic Loses No Packet
    [Documentation]    ADR 0134: the state twice and the user plane's own
    ...    show, taken while a flow arrives. All of the flow is received
    ...    and none dropped for a worker held up, the capture has the
    ...    card, the settings and the counters, and no secret of the
    ...    configuration.
    ${mac} =    Access Port MAC
    ${before} =    Access Queues
    ${flow} =    Start Process    ${peer} flow ${card}.${port} ${mac} 2000000    shell=True    stderr=STDOUT
    ${said} =    Run CLI    ${cp}    support-capture    -times    3    -every    1s    /data/capture-${lab-name}.tar.gz
    Process Should Be Running    ${flow}    the flow ended before the capture did
    ${sent} =    Wait For Process    ${flow}    timeout=60s
    Should Be Equal As Integers    ${sent.rc}    0    ${sent.stdout}
    ${after} =    Access Queues
    ${rise} =    Evaluate    sum(n for w, n in $after.values()) - sum(n for w, n in $before.values())
    Log    ${rise} of 2000000 received while the capture was taken    console=yes
    Should Be True    ${rise} >= 2000000    ${rise} of 2000000 were received
    # A capture's files are their owner's alone (mode 0600), and root
    # extracted them: they are read as root, whoever runs the suite,
    # and unpacked in the lab's scratch directory, since the log
    # directory is uploaded whole by an account that cannot open them
    # (#999).
    ${dir} =    Set Variable    /tmp/vbng-lab/${lab-name}-capture
    Host Should Succeed    rm -rf ${dir} && mkdir -p ${dir} && docker cp ${cp}:/data/capture-${lab-name}.tar.gz ${dir}/c.tar.gz && tar xzf ${dir}/c.tar.gz -C ${dir}
    ${up-show} =    Host Should Succeed    cat ${dir}/osvbng-support/${logical-up}/support.json
    FOR    ${want}    IN    startup_conf    firmware    slot_most    /interfaces/access0/rx
        Should Contain    ${up-show}    ${want}
    END
    ${rc}    ${found} =    Run And Return Rc And Output    sudo grep -rlE '"(secret-key|password)": "[^(]' ${dir}/osvbng-support
    Should Be Equal As Integers    ${rc}    1    a secret is in ${found}
    Should Contain    ${said}    Nothing was sent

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
    ${want} =    Set Variable If    '${driver}' == 'ixgbe'    ${{ ['MPLS'] }}    ${{ [] }}
    Software Shares Out    ${want}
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
    Software Shares Out    ${{ ['TWO_TAGS'] }}
    Execute VPP Command    ${up}    delete sub-interface access0.3999
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Not Contain    ${features}    dpdk-spread    the node stayed on the port with the circuit gone
    Execute VPP Command    ${up}    bng_l2gw line access0 outer 101 last 101 transparent handoff core0
    ${lines} =    Execute VPP Command    ${up}    show bng_l2gw
    Should Contain    ${lines}    1 line(s)
    Kinds Are Shared Out    'L2 line*tag*' 'One MAC pair*'
    Software Shares Out    ${{ ['L2_LINES'] }}
    Execute VPP Command    ${up}    bng_l2gw line del access0 outer 101 transparent
    ${features} =    Execute VPP Command    ${up}    show interface access0 features
    Should Not Contain    ${features}    dpdk-spread    the node stayed on the port with the line gone

The Workers Follow The Machine
    [Documentation]    ADR 0136 (osvbng #933): the user plane is given the
    ...    CPUs of both sockets, then few, then few with a number asked
    ...    for. Each start finds what there is with nothing set again:
    ...    the workers are on the card's socket alone, as many as it has
    ...    CPUs for, and fewer than configured is said and not refused.
    ${near} =    Socket CPUs    ${{0}}
    ${far} =    Socket CPUs    ${{1}}
    Skip If    not $far    this machine has one socket
    User Plane Starts With    AUTO    ${near}[1]-${far}[-1]
    Workers Should Be On    ${near}[2:]
    ${found} =    Host Findings
    Should Not Contain    ${found}    workers-and-ports-on-other-sockets
    User Plane Starts With    AUTO    ${near}[1]-${near}[4]
    Workers Should Be On    ${near}[2:4]
    User Plane Starts With    ${{6}}    ${near}[1]-${near}[4]
    Workers Should Be On    ${near}[2:5]
    ${found} =    Host Findings
    Should Contain    ${found}    fewer-workers-than-configured

A Port In Each Socket Is Read By That Socket's Workers
    [Documentation]    ADR 0136: core0 is said to be in the other socket,
    ...    where the lab has no card, so this proves who reads which port
    ...    and nothing of what it is worth.
    ${near} =    Socket CPUs    ${{0}}
    ${far} =    Socket CPUs    ${{1}}
    Skip If    not $far    this machine has one socket
    ${other} =    Evaluate    '0' if $port == '1' else '1'
    Create File    ${TEST_LOG_DIR}/other-socket    1\n
    User Plane Starts With    ${{6}}    ${near}[1]-${far}[-1]    OTHER_SOCKET_FILE=${TEST_LOG_DIR}/other-socket OTHER_SOCKET_PORT=${card}.${other}    -f ${CURDIR}/other-socket.yml
    ${on} =    Evaluate    $near[2:5] + $far[:3]
    Workers Should Be On    ${on}
    ${access} =    Port Workers    access0
    Should Be Equal    ${access}    ${{[0, 1, 2]}}
    ${core} =    Port Workers    core0
    Should Be Equal    ${core}    ${{[3, 4, 5]}}
    ${found} =    Host Findings
    Should Not Contain    ${found}    workers-and-ports-on-other-sockets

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

Software Shares Out
    [Documentation]    The state names what software shares out for the
    ...    access port, and nothing else (ADR 0134).
    [Arguments]    ${want}
    ${out} =    Get State    ${cp}    /user-planes/user-plane[name=${logical-up}]/load/receive-spreads
    ${found} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${kinds} =    Evaluate    [s['state'].get('software', []) for k, l in $found.items() if k.endswith('receive-spread') for s in l if s['port'] == 'access0'][0]
    Should Be Equal    ${kinds}    ${want}    the state says software shares out ${kinds}

Access Queues
    [Documentation]    The access port's receive queues from the state,
    ...    each with its worker and the packets it received.
    ${out} =    Get State    ${cp}    /user-planes/user-plane[name=${logical-up}]/load/receive-queues
    ${found} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${queues} =    Evaluate    {q['queue']: (q['state']['worker'], int(q['state']['counters']['in-packets'])) for k, l in $found.items() if k.endswith('receive-queue') for q in l if q['port'] == 'access0'}
    RETURN    ${queues}

Socket CPUs
    [Documentation]    The first thread of each core of a CPU socket, or
    ...    none when the machine has not that socket.
    [Arguments]    ${node}
    ${rc}    ${out} =    Run And Return Rc And Output    lscpu -p=CPU,CORE,NODE | grep -v '^#'
    ${cpus} =    Evaluate    sorted({c: int(cpu) for cpu, c, n in reversed([l.split(',') for l in $out.splitlines()]) if n == str(${node})}.values())
    RETURN    ${cpus}

User Plane Starts With
    [Documentation]    The worker count committed and the user plane made
    ...    again over these CPUs, as a machine that was given more or
    ...    fewer has it.
    [Arguments]    ${count}    ${cpus}    ${env}=${EMPTY}    ${more}=${EMPTY}
    ${text} =    Get File    ${TEST_LOG_DIR}/${lab-name}-config.json
    ${doc} =    Evaluate    json.loads($text)    modules=json
    Set To Dictionary    ${doc}[user-planes][user-plane][0][dataplane][config]    workers=${count}
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    Create File    ${TEST_LOG_DIR}/${lab-name}-workers.json    ${dump}
    Configure CP Acknowledging Should Succeed    ${cp}    ${TEST_LOG_DIR}/${lab-name}-workers.json    dataplane-restart
    ${rc}    ${out} =    Run And Return Rc And Output    ${env} OSVBNG_CPUS=${cpus} ${compose} ${more} up -d --force-recreate up 2>&1
    Should Be Equal As Integers    ${rc}    0    ${out}
    Wait For UP Attached    ${up}    120s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}

Workers Should Be On
    [Arguments]    ${cpus}
    ${rows} =    CLI Table    ${cp}    workers
    # the CLI has worker 10 before worker 2
    ${on} =    Evaluate    [int(r['cpu']) for r in sorted($rows, key=lambda r: int(r['index']))]
    Should Be Equal    ${on}    ${cpus}    the workers are on CPUs ${on}, want ${cpus}

Port Workers
    [Documentation]    The workers that read a port's queues.
    [Arguments]    ${name}
    ${out} =    Get State    ${cp}    /user-planes/user-plane[name=${logical-up}]/load/receive-queues
    ${found} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${workers} =    Evaluate    sorted({q['state']['worker'] for k, l in $found.items() if k.endswith('receive-queue') for q in l if q['port'] == '${name}'})
    RETURN    ${workers}

Host Findings
    [Documentation]    As the operator reads them, "-" for none.
    ${rows} =    CLI Table    ${cp}    user-planes
    RETURN    ${rows}[0][host-findings]

Access Losses
    [Documentation]    What the access port lost, by the state's reasons.
    ${out} =    Get State    ${cp}    /user-planes/user-plane[name=${logical-up}]/load/port-losses
    ${found} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    ${losses} =    Evaluate    [p['state']['counters'] for k, l in $found.items() if k.endswith('port-loss') for p in l if p['port'] == 'access0'][0]
    RETURN    ${losses}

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
