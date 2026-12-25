# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
One box without Kubernetes (ADR 0088 point 4, ADR 0086, issue #607):
the CP, Redis and one UP brought up by deploy/box's compose file as an
operator runs it, on the ConnectX-5 of an osvbng-dut node (ADR 0107,
context design/test-hosts.md), run by hw.yml on a nic-cx5 runner.
Nothing of the
product is a containerlab node here: the topology beside this file is
what stands around the box: bngblaster and a core router.

The UP is on the host's network namespace with the capabilities of
the compose file and its ConnectX overlay and no privilege. Its access0 is the card's port 0
(0000:12:00.0) through DPDK's mlx5_pci, named in the box's settings by
its PCI address with no device plugin, the device left on mlx5_core;
its cable goes to the peer node, which patches it to the 10G link
back to this node's 10G port 1, a port of the access bridge beside
bngblaster (tests/lib/peer.sh). Its core0 is af_packet over a veth whose other end
is the core router's, reached by the box's static default routes, with
bngblaster's network side behind it. The buffers are on the host's 2 MiB
hugepages and VPP's threads are on the CPUs the settings name.

The order is the operator's (deploy/box/README.md): the CP and Redis
first, the configuration committed, then the UP, which launches VPP
with the workers the configuration holds. One IPoE subscriber on a
single tag and one PPPoE subscriber on a QinQ circuit, both dual
stack, come online through the port with every flow verified, and
each container is then restarted by itself: the CP with the dataplane
forwarding throughout, and the UP, whose VPP dies with it and whose
sessions the CP gives it again inside a CPE's echo tolerance
(bngblaster gives a PPP session up after 3 unanswered echoes 10 s
apart).

Not proven here: a port on vfio-pci under compose (an X520 node), and
a second box (the pair's CP failover is vbng #591).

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
# the node's virtual functions of the port, given back at the end
${cx5-vfs}          ${EMPTY}
${lab-name}         osvbng-box-compose
${lab-file}         ${CURDIR}/49-box-compose.clab.yml
${box}              ${CURDIR}/../../deploy/box
${compose}          docker compose --env-file ${CURDIR}/box.env -f ${box}/docker-compose.yml -f ${box}/nic-mlx5.yml
# The compose project's containers.
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc-box
${hw}               ${CURDIR}/../lib/hw-mlx5.sh
${logical-up}       up-box-1
${port-pci}         0000:12:00.0
# box.env's OSVBNG_CPUS, 4-6: the main thread's, then the two workers'.
@{cpus}             4    5    6
# The compose file's capabilities and their bits in CapEff: NET_ADMIN
# 12, NET_RAW 13, IPC_LOCK 14, SYS_ADMIN 21, SYS_NICE 23, and the
# ConnectX overlay's SYS_RAWIO 17 (ADR 0130 point 5).
@{capability-bits}  12    13    14    21    23    17
# Paired with config/subscribers/config.json: one IPoE (session 1) and
# one PPPoE (session 2), six flows each.
${sessions}         2
${flows}            6

*** Test Cases ***
The CP And Redis Come Up From The Compose File
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s

Configuration Commits Over gNMI Before The UP Exists
    [Documentation]    The operator's order: the UP's launch settings
    ...    (two workers, and the packet buffers their receive rings on
    ...    an mlx5 port need, MLX-15) are in the running configuration
    ...    before its first VPP starts, so no dataplane restart is owed.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The ConnectX Port Sends And Obeys Pause Frames Before The UP Takes It
    [Documentation]    The ground of the next flow control case: the
    ...    kernel's mlx5 driver brings a port up with flow control on,
    ...    and the suite puts it there whatever the last run left.
    ${dev} =    Host Should Succeed    ls /sys/bus/pci/devices/0000:12:00.0/net
    Set Suite Variable    ${cx5-dev}    ${dev.strip()}
    Host Should Succeed    sudo ethtool -A ${cx5-dev} autoneg off rx on tx on || true
    Port Flow Control Should Be    on

The ConnectX Port Has RDMA On And No Virtual Function Before The UP Takes It
    [Documentation]    The ground of the RDMA case (osvbng #939): on is how
    ...    the kernel brings the card up. A port with virtual functions is
    ...    left alone, so the node's are taken from it for the suite.
    ${vfs} =    Host Should Succeed    cat /sys/bus/pci/devices/0000:12:00.0/sriov_numvfs
    Set Suite Variable    ${cx5-vfs}    ${vfs.strip()}
    Host Should Succeed    echo 0 > /sys/bus/pci/devices/0000:12:00.0/sriov_numvfs
    Host Should Succeed    devlink dev param set pci/0000:12:00.0 name enable_roce value true cmode driverinit && devlink dev reload pci/0000:12:00.0
    RDMA Should Be    true

The UP Comes Up And Attaches To Its Dataplane
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    90s

The Card Keeps No UDP Port For RDMA Once The UP Has It
    [Documentation]    osvbng #939: with RDMA on the card keeps what is sent
    ...    to UDP port 4791 and the dataplane never has it. The user plane
    ...    turned it off before VPP opened the port, by the compose file's
    ...    capabilities, and the status has nothing to say of it.
    RDMA Should Be    false
    ${out} =    Compose Should Succeed    logs up
    ${times} =    Get Count    ${out}    "msg":"rdma turned off"
    Should Be Equal As Integers    ${times}    1
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    ${rows} =    CLI Table    ${cp}    user-planes
    Should Not Contain    ${rows}[0][host-findings]    rdma-keeps-udp-4791

The UP's Shared Memory Holds Its Punt Region
    [Documentation]    VPP's threads write the punt region a slot at a
    ...    time, 8.4 MB a thread and as much again for the agent's way
    ...    back, and one larger than its filesystem kills VPP with a
    ...    bus error when a ring reaches a page that is not there:
    ...    eight workers' in Docker's 64 MB, on tests/67-load-steady.
    ...    The compose file gives 512 MB and the region is inside it.
    ${mb} =    Docker Exec Should Succeed    ${up}    df -m --output=size /dev/shm
    ${size} =    Evaluate    int($mb.split()[-1])
    Should Be True    ${size} >= 512    /dev/shm is ${size} MB
    ${region} =    Docker Exec Should Succeed    ${up}    stat -c %s /dev/shm/osvbng-punt
    Should Be True    ${region} < ${size} * 1024 * 1024    the punt region is ${region} bytes in ${size} MB

The UP Is On The Host's Network With The Compose File's Capabilities And No Privilege
    ${mode} =    Host Should Succeed    docker inspect -f "{{.HostConfig.NetworkMode}} {{.HostConfig.Privileged}}" ${up}
    Should Be Equal    ${mode}    host false
    ${eff} =    Docker Exec Should Succeed    ${up}    awk "/^CapEff:/ {print \\$2}" /proc/1/status
    ${held} =    Evaluate    int($eff.strip(), 16)
    FOR    ${bit}    IN    @{capability-bits}
        Should Be True    ${held} >> ${bit} & 1    capability bit ${bit} is not held: ${eff}
    END
    # CAP_SYS_MODULE 16, CAP_SYS_BOOT 22: what a privileged container
    # holds and this one does not.
    FOR    ${bit}    IN    16    22
        Should Be True    not (${held} >> ${bit} & 1)    capability bit ${bit} is held: ${eff}
    END

The UP Says What Its Host Lacks For Its Workers
    [Documentation]    HOST-13 (ADR 0113 point 5): the user plane asked
    ...    its kernel about the CPUs its workers poll on when its
    ...    dataplane started. On a host booted with those CPUs
    ...    adaptive-tick it found nothing; on any other, which is how a
    ...    lab node boots, it warned in its log and the control plane
    ...    shows the finding as its state.
    ${nohz} =    Host Should Succeed    cat /sys/devices/system/cpu/nohz_full 2>/dev/null || true
    ${warned} =    Count Log Lines    ${up}    "msg":"host not prepared"
    IF    '${nohz.strip()}' in ('', '(null)')
        Should Be True    ${warned} > 0    no warning in the user plane's log
        Wait Until Keyword Succeeds    30s    2s    The CP Shows The Finding    cpus-not-adaptive-tick
    ELSE
        Log    this host is booted with nohz_full=${nohz}: the finding depends on the CPUs given
    END

VPP Takes The Port By Its PCI Address Without A Bind Pass, Named By Role
    [Documentation]    ADR 0088 point 4 with ADR 0052 points 2 and 7:
    ...    the settings name the device, no PCIDEVICE_ variable exists,
    ...    the render names the port by its role, and the device is
    ...    still on mlx5_core.
    ${rc}    ${env} =    Docker Exec    ${up}    sh -c "env | grep -c ^PCIDEVICE_"
    Should Be Equal As Strings    ${env.strip()}    0
    ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    dev ${port-pci} { name access0
    Log Line Present    ${up}    "msg":"dpdk port","port":"access0","pci":"${port-pci}"
    ${driver} =    Host Should Succeed    basename $(readlink /sys/bus/pci/devices/${port-pci}/driver)
    Should Be Equal    ${driver}    mlx5_core

The Buffer Pool Is On The Host's Hugepages
    ${physmem} =    Execute VPP Command    ${up}    show physmem
    Should Match Regexp    ${physmem}    arena 'buffers-numa-0' pages \\d+ subpage-size 2M
    ${fallbacks} =    Count Log Lines    ${up}    falling back to non-hugepage
    Should Be Equal As Integers    ${fallbacks}    0

VPP's Threads Are On The CPUs The Settings Name
    [Documentation]    The compose file's cpuset is the container's, the
    ...    main thread takes its first CPU and the configuration's two
    ...    workers the rest.
    ${main} =    VPP Thread CPU    ${up}    vpp_main
    Should Be Equal As Strings    ${main}    ${cpus}[0]
    ${wk0} =    VPP Thread CPU    ${up}    vpp_wk_0
    ${wk1} =    VPP Thread CPU    ${up}    vpp_wk_1
    ${workers} =    Create List    ${wk0}    ${wk1}
    Sort List    ${workers}
    Should Be Equal    ${workers}    ${cpus}[1:]

The Agent Shares The Main Thread's CPU When The Workers Leave None
    [Documentation]    ADR 0102: the settings name three CPUs and the
    ...    configuration two workers, so no CPU is spare and the agent
    ...    stays on the main thread's, at the lowest priority (ADR 0101
    ...    point 6).
    Wait Until Keyword Succeeds    30s    2s    Agent Threads Should Run On    ${up}    ${cpus}[0]    19

The UP Converges And The CLI Shows It
    [Documentation]    The operator's read: `docker compose exec cp osvbng
    ...    show user-planes` on the CP's loopback listener.
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${logical-up}]/state/associated    True
    State Leaf Should Be    ${cp}    /user-planes/user-plane[name=${logical-up}]/state/pending-dataplane-restart    False
    # An entity that arrives while VPP is still launching is refused
    # once and retried; the launch settings are refused for good.
    ${refused} =    Count Log Lines    ${cp}    launch settings refused
    Should Be Equal As Integers    ${refused}    0    the UP refused its launch settings
    ${access} =    VPP Interface    ${up}    access0
    Should Be Equal    ${access}[state]    up
    # An af_packet port keeps VPP's name for its kernel interface.
    ${core} =    VPP Interface    ${up}    host-box-core0
    Should Be Equal    ${core}[state]    up
    ${out} =    Compose Should Succeed    exec -T cp osvbng show user-planes
    Should Match Regexp    ${out}    (?m)^${logical-up}\\s+true

The UP Turned Flow Control Off On The Port It Took, And A Leaf Turns It On
    [Documentation]    PFC-1, PFC-2 (ADR 0115): the ConnectX port's flow
    ...    control is its kernel interface's even under DPDK, and the
    ...    user plane turned sending and obeying pause frames off when
    ...    the port was named. The port's flow-control leaf turns both
    ...    on, live, and removing it turns them off again.
    Wait Until Keyword Succeeds    20s    1s    Port Flow Control Should Be    off
    # One command an exec: the CP's image holds no shell.
    Compose Should Succeed    exec -T cp osvbng configure
    Compose Should Succeed    exec -T cp osvbng set /user-planes/user-plane[name=${logical-up}]/ports/port[name=access0]/config/flow-control true
    Compose Should Succeed    exec -T cp osvbng commit -m flow-control-on
    Wait Until Keyword Succeeds    20s    1s    Port Flow Control Should Be    on
    Compose Should Succeed    exec -T cp osvbng configure
    Compose Should Succeed    exec -T cp osvbng delete /user-planes/user-plane[name=${logical-up}]/ports/port[name=access0]/config/flow-control
    Compose Should Succeed    exec -T cp osvbng commit -m flow-control-off
    Wait Until Keyword Succeeds    20s    1s    Port Flow Control Should Be    off

A ConnectX Port Left A Short Receive Buffer Is Given The Whole Of It
    [Documentation]    PFC-6 (ADR 0115's amendment, osvbng #842): a
    ...    ConnectX card cuts a port's receive buffer to 20,352 bytes
    ...    when pause frames are turned off, and the port then discards
    ...    under load what its queues had room for. The user plane left
    ...    the port it took with the whole buffer; set short by hand,
    ...    as the card leaves it, the next apply of the port with flow
    ...    control off gives the whole back.
    Port Receive Buffer Should Be Whole
    Host Should Succeed    sudo dcb buffer set dev ${cx5-dev} buffer-size 0:20352
    ${out} =    Host Should Succeed    sudo dcb buffer show dev ${cx5-dev}
    Should Contain    ${out}    buffer-size 0:20352b
    Compose Should Succeed    exec -T cp osvbng configure
    Compose Should Succeed    exec -T cp osvbng set /user-planes/user-plane[name=${logical-up}]/ports/port[name=access0]/config/flow-control true
    Compose Should Succeed    exec -T cp osvbng commit -m flow-control-on
    Wait Until Keyword Succeeds    20s    1s    Port Flow Control Should Be    on
    Compose Should Succeed    exec -T cp osvbng configure
    Compose Should Succeed    exec -T cp osvbng delete /user-planes/user-plane[name=${logical-up}]/ports/port[name=access0]/config/flow-control
    Compose Should Succeed    exec -T cp osvbng commit -m flow-control-off
    Wait Until Keyword Succeeds    20s    1s    Port Flow Control Should Be    off
    Wait Until Keyword Succeeds    20s    1s    Port Receive Buffer Should Be Whole
    Log Line Present    ${up}    "msg":"receive buffer restored    "port":"access0","interface":"${cx5-dev}","was_bytes":20352

An IPoE And A PPPoE Subscriber Come Online Through The Port With Every Flow Verified
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Traffic Flowing    ${subscribers}    ${sessions}    flows=${flows}
    Wait For Sessions In VPP    ${up}    1
    Wait For PPPoE Sessions In VPP    ${up}    1
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    2

A Restart Of The CP Container Leaves The Dataplane Forwarding
    [Documentation]    The two programs are separate containers (ADR
    ...    0088 point 4): the CP replays its journal from its volume,
    ...    the UP re-associates over the host's loopback and VPP keeps
    ...    its PID.
    ${pid} =    VPP PID    ${up}
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored"
    Compose Should Succeed    restart cp
    Wait For New Log Line    ${cp}    "msg":"sessions restored"    ${restores}    60s
    Wait For State Leaf    ${cp}    /user-planes/user-plane[name=${logical-up}]/state/associated    True
    ${new} =    VPP PID    ${up}
    Should Be Equal    ${new}    ${pid}    VPP restarted across the CP restart
    The Sessions Held

A Restart Of The UP Container Brings The Sessions Back Without A Flap
    [Documentation]    VPP dies with its container; the next one
    ...    launches it again from the settings, reprograms it from the
    ...    mirror on the UP's volume and takes the port again.
    ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
    Compose Should Succeed    restart up
    Wait For New Dataplane Epoch    ${up}    ${epochs}    90s
    Wait For Sessions In VPP    ${up}    1
    Wait For PPPoE Sessions In VPP    ${up}    1
    The Sessions Held

A Port Past One Buffer Waits For A Dataplane That Carries Jumbo Frames
    [Documentation]    SSR-1 to SSR-4 (ADR 0114): the dataplane was
    ...    launched single-segment, so the ConnectX port is on its
    ...    driver's fast receive path and a frame is one buffer. A
    ...    port's mtu of 9000 is taken by the control plane, which then
    ...    wants jumbo frames of the dataplane and says a restart is
    ...    pending; nothing changes under the running one. Restarted,
    ...    VPP is launched without no-multi-seg and the port carries
    ...    9000, its kernel interface with room for two tags. Last in
    ...    the suite: the dataplane it leaves is not the others'.
    ${state} =    Set Variable    /user-planes/user-plane[name=${logical-up}]/state/pending-dataplane-restart
    ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
    Should Contain    ${conf}    no-multi-seg
    ${epochs} =    Count Log Lines    ${up}    dataplane epoch started
    Compose Should Succeed    exec -T cp osvbng configure
    Compose Should Succeed    exec -T cp osvbng set /user-planes/user-plane[name=${logical-up}]/ports/port[name=access0]/config/mtu 9000
    Compose Should Succeed    exec -T cp osvbng commit -m jumbo -acknowledge dataplane-restart
    Wait For State Leaf    ${cp}    ${state}    True
    ${mtu} =    Host Should Succeed    cat /sys/bus/pci/devices/${port-pci}/net/*/mtu
    Should Be Equal As Integers    ${mtu}    1508    the running dataplane's port moved before its restart
    Invoke Action    ${cp}    /user-planes/user-plane[name=${logical-up}]/restart-dataplane    {"acknowledge-disruption": true, "message": "jumbo frames"}
    Wait For New Dataplane Epoch    ${up}    ${epochs}    90s
    Wait For State Leaf    ${cp}    ${state}    False
    ${conf} =    Docker Exec Should Succeed    ${up}    cat /run/vpp/startup.conf
    Should Not Contain    ${conf}    no-multi-seg
    Wait Until Keyword Succeeds    30s    1s    Port Kernel MTU Should Be    9008

The User Plane Taken Down Leaves No Device Of Its Own On The Host
    [Documentation]    ADR 0120 point 11, osvbng #780: the kernel
    ...    devices that mirror VPP's interfaces are persistent and
    ...    outlive VPP. Under compose they are in a network namespace
    ...    that is a mount of the UP's container, so they go with the
    ...    container: with the UP stopped and removed, as `docker
    ...    compose down` does for every service, the host has none of
    ...    those devices and no namespace of that name. After the
    ...    suite's own last case, since it leaves no user plane.
    ${devices} =    Docker Exec Should Succeed    ${up}    ip -n dataplane -o link show | cut -d: -f2 | cut -d@ -f1 | tr -d " " | grep -v "^lo$"
    Should Not Be Empty    ${devices}    the user plane has no kernel device to leave behind
    Compose Should Succeed    rm -sf up
    FOR    ${device}    IN    @{devices.split()}
        ${rc}    ${out} =    Run And Return Rc And Output    ip link show dev ${device}
        Should Not Be Equal As Integers    ${rc}    0    the host still has the user plane's ${device}: ${out}
    END
    ${rc}    ${namespaces} =    Run And Return Rc And Output    ip netns list
    Should Not Contain    ${namespaces}    dataplane

*** Keywords ***
RDMA Should Be
    [Arguments]    ${want}
    ${out} =    Host Should Succeed    devlink dev param show pci/0000:12:00.0 name enable_roce
    Should Contain    ${out}    value ${want}

Port Kernel MTU Should Be
    [Arguments]    ${want}
    ${mtu} =    Host Should Succeed    cat /sys/bus/pci/devices/${port-pci}/net/*/mtu
    Should Be Equal As Integers    ${mtu}    ${want}

Port Flow Control Should Be
    [Documentation]    What `ethtool -a` says of the ConnectX port's
    ...    kernel interface: both directions on, or both off.
    [Arguments]    ${state}
    ${out} =    Host Should Succeed    sudo ethtool -a ${cx5-dev}
    Should Match Regexp    ${out}    RX:\\s+${state}
    Should Match Regexp    ${out}    TX:\\s+${state}

Port Receive Buffer Should Be Whole
    [Documentation]    What `dcb buffer show` says of the ConnectX
    ...    port's kernel interface: the buffer its frames are held in
    ...    is the port's whole receive buffer.
    ${out} =    Host Should Succeed    sudo dcb buffer show dev ${cx5-dev}
    ${size} =    Get Regexp Matches    ${out}    buffer-size 0:(\\d+)b    1
    ${total} =    Get Regexp Matches    ${out}    total-size (\\d+)b    1
    Should Be Equal As Integers    ${size}[0]    ${total}[0]    the port holds ${size}[0] of ${total}[0] bytes

The CP Shows The Finding
    [Arguments]    ${code}
    ${shown} =    Compose Should Succeed    exec -T cp osvbng show user-planes
    Should Contain    ${shown}    ${code}

Compose Should Succeed
    [Documentation]    One docker compose command on the box's files
    ...    with the suite's settings; its output.
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${compose} ${command} 2>&1
    Should Be Equal As Integers    ${rc}    0    docker compose ${command}: ${out}
    RETURN    ${out}

The Sessions Held
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    Wait Until Keyword Succeeds    60s    2s
    ...    Every Session Flow Moves    ${subscribers}    ${sessions}
    Verify No Session Flaps    ${subscribers}
    Sessions Established Should Be    ${subscribers}    ${sessions}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    2

Deploy Box
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}    RETURN
    # The card as osvbng-dut keeps it and no box from an earlier
    # run, whatever a cancelled run left behind, then the access
    # segment and the oracle. The box itself is brought up by the
    # first cases.
    Run And Return Rc And Output    ${compose} down -v
    # `down -v` skips a volume Compose did not create itself: one made
    # by hand under the project's name carried the control plane's
    # journal, and another suite's configuration with it, from run to
    # run on the old mlx5 host.
    Run And Return Rc And Output    docker volume rm osvbng_cp-data osvbng_up-data
    Host Should Succeed    ${hw} reset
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
    IF    not ${keep} and '${cx5-vfs}'
        Run Keyword And Ignore Error    Host Should Succeed    echo ${cx5-vfs} > /sys/bus/pci/devices/0000:12:00.0/sriov_numvfs
    END
    Destroy Topology    ${lab-file}
    Delete Host Bridge    ${bridge}
    IF    not ${keep}    Run Keyword And Ignore Error    Host Should Succeed    ${hw} reset
