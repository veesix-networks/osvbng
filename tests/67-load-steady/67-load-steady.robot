# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Steady load, a case an access protocol (ADR 0116, osvbng #711). The
box is tests/66-load-mlx5's: deploy/box on this node with both ports
of the ConnectX-5 under DPDK and that suite's configuration. The
generator is BNG Blaster on the peer node, built with its DPDK I/O
mode, on the far ends of the two 100G links: it brings a thousand
subscribers of the protocol up, holds the mix of packet sizes on every
one of them in both directions and counts loss a flow at a time.

The rate is well inside the box's limit, which is tests/66's to find:
a case says that a protocol's subscribers forward under load with
nothing lost, not how much they could. The traffic starts when every
session is up (blaster.sh says why). It passes when every session
came up, every flow was verified, no flow lost a packet, and neither
the box's ports nor the generator's own discarded a frame: a frame
the generator's port discarded would read as the box's loss.

    make lab suite=67-load-steady ROBOT_ARGS="-v workers:8"

The box runs on the node's X520 as well, both functions on vfio-pci,
with the generator on the peer's X710 through its kernel interfaces,
at the rate one thread of that path carries:

    make lab suite=67-load-steady ROBOT_ARGS="-v workers:4 -v box-env:$PWD/tests/67-load-steady/box-x520.env -v overlay:nic-vfio.yml -v bind:yes -v generator-io:kernel -v generator-pci:0000:37:00.0,0000:37:00.1 -v gbps:0.2 -v gbps-pppoe:0.2 -v gbps-pppoe6:0.2 -v gbps-l2tp:0.2 -v steering:software -v seconds:60"

The same line on the node with the X710 puts the box on that card, the
generator on the peer's X520: the two cards are at the same addresses
on their nodes, and the lag helper gives each port back to its own
kernel driver. "PPPoE's Whole Packet Passes Behind Two Tags" is the
case an X710 failed until osvbng-vpp patch 0035 (osvbng #712).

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
${lab-name}         osvbng-load-steady
${box}              ${CURDIR}/../../deploy/box
${of-66}            ${CURDIR}/../66-load-mlx5
# The box's settings and the compose file of its card: the ConnectX-5
# unless a run names another (box-x520.env with nic-vfio.yml).
${box-env}          ${of-66}/box.env
${overlay}          nic-mlx5.yml
${compose}          docker compose --env-file ${box-env} -f ${box}/docker-compose.yml -f ${box}/${overlay}
# yes puts the ports the box's settings name on vfio-pci before the
# user plane starts; a ConnectX card stays on its kernel driver.
${bind}             no
# The generator's two ports on the peer node, the access side first,
# and how BNG Blaster drives them (blaster.sh): `dpdk`, or `kernel`
# for a card its image has no DPDK driver bound for.
${generator-pci}    0000:12:00.0,0000:12:00.1
${generator-io}     dpdk
${cp}               osvbng-cp-1
${up}               osvbng-up-1
${redis}            osvbng-redis-1
${logical-up}       up-box-1
${load}             ${CURDIR}/../lib/load
${peer}             ${CURDIR}/../lib/peer.sh
${cpus}             1-13
${workers}          8
# As tests/66 has it: a lab node not prepared at boot has the user
# plane's CPUs cleared by the suite; a prepared one says -v prepare:no.
${prepare}          yes
# Layer 1 gigabits a second each way, subscribers and seconds a case.
# IPoE's is inside what the generator's own receive threads count
# without loss for minutes on end (at 20 one port of it discarded 753
# frames of 1.9 billion), and PPPoE's is the same: no card hashes
# inside PPPoE, and a session's frames are brought to its owner worker
# by the card's rule or by the spread at receive (ADR 0119). The
# tunnels' is what their few outer flows let the workers share.
${gbps}             15
${gbps-pppoe}       15
# IPv6 of PPPoE is two streams a subscriber and direction, and at 15
# the generator loses count of them both ways with nothing missed on
# the box's ports; at 10 it does not.
${gbps-pppoe6}      10
${gbps-l2tp}        5
# One tunnel's calls are spread by their session ids (ADR 0131), so a
# single tunnel is run at IPoE's rate.
${gbps-l2tp-one}    15
# What brings a PPPoE session's frames to its owner on this box's
# card: `card` where it takes a rule on a source MAC (the ConnectX-5),
# `software` where it refuses one (the 82599).
${steering}         card
${sessions}         1000
${seconds}          300

*** Test Cases ***
The Box Comes Up On Both Ports
    Compose Should Succeed    up -d cp redis
    Wait For Log Line    ${cp}    "msg":"gnmi serving"    30s
    ${config} =    Config With Workers
    Configure CP Should Succeed    ${cp}    ${config}
    IF    '${prepare}' == 'yes'
        Host Should Succeed    ${load}/node.sh isolate ${cpus}
    ELSE
        # Isolated at boot: what the kernel command line cannot keep
        # off those CPUs is moved by the run (node.sh cpus-away).
        Host Should Succeed    ${load}/node.sh cpus-away ${cpus}
    END
    # Whatever isolated the CPUs, nothing else's memory shares the
    # user plane's node while a run lasts (node.sh memory-away).
    Host Should Succeed    ${load}/node.sh memory-away ${cpus}
    IF    '${bind}' == 'yes'
        ${ports} =    Host Should Succeed    sed -n s/^OSVBNG_DPDK_PORTS=//p ${box-env}
        Host Should Succeed    ${CURDIR}/../lib/hw-lag.sh bind "${ports}"
    END
    Compose Should Succeed    up -d up
    Wait For UP Attached    ${up}    120s
    Wait Until Keyword Succeeds    90s    2s    UP Should Be Converged    ${cp}    ${logical-up}
    Host Should Succeed    ${peer} take load-mlx5

IPoE Subscribers Hold The Mix With Nothing Lost
    [Tags]    slow
    Protocol Should Hold Steady    ipoe    ${gbps}

PPPoE Subscribers Hold The Mix With Nothing Lost
    [Documentation]    At IPoE's rate (osvbng #726, SUS-7): no card
    ...    hashes inside PPPoE, so the card's rule or the spread at
    ...    receive is what gives the upstream to more than one worker.
    [Tags]    slow
    Protocol Should Hold Steady    pppoe    ${gbps-pppoe}

PPPoE Sessions Were Brought To Their Owners As This Card Allows
    [Documentation]    ADR 0119 points 2 and 3, read after the case
    ...    above: a card that takes a rule on a source MAC was asked
    ...    for one a session and gave every one; a card that refuses
    ...    said so once and its port spreads in software. Which it is
    ...    was found by asking, and the run names what it expects.
    [Tags]    slow
    ${out} =    Execute VPP Command    ${up}    show bng_pppoe steering
    Log    ${out}    console=yes
    Should Match Regexp    ${out}    , 0 requests waiting, 0 not installed
    IF    '${steering}' == 'card'
        ${installs} =    Get Regexp Matches    ${out}    (\\d+) installs    1
        Should Be True    ${installs}[0] >= ${sessions}    the card was asked for ${installs}[0] rules for ${sessions} sessions
        Should Not Contain    ${out}    takes no rule
    ELSE
        # The one install counted is the asking that was refused.
        Should Contain    ${out}    takes no rule on a source MAC
        Should Match Regexp    ${out}    (?m)^[01] installs
    END

PPPoE Subscribers Hold The Mix Spread In Software
    [Documentation]    ADR 0119 point 2, the path every card gets,
    ...    proven on this one whatever it can do itself: with the
    ...    cards not asked, the access port spreads its sessions at
    ...    receive and the same rate holds. The spread's own counter
    ...    says the frames went that way.
    [Tags]    slow
    Execute VPP Command    ${up}    clear errors
    Execute VPP Command    ${up}    bng_pppoe steering software
    Protocol Should Hold Steady    pppoe    ${gbps-pppoe}
    ${errors} =    Execute VPP Command    ${up}    show errors
    ${spread} =    Get Regexp Matches    ${errors}    (\\d+)\\s+bng-pppoe-spread\\s+frames handed to the session    1
    ${total} =    Evaluate    sum(int(n) for n in $spread)
    Should Be True    ${total} > 0    no frame was spread at receive
    # `show errors` cuts a reason short: the two drops for a full queue.
    Should Not Contain    ${errors}    frames dropped, the owner
    Should Not Contain    ${errors}    IP dropped, the owner
    [Teardown]    Execute VPP Command    ${up}    bng_pppoe steering card

IPv6 Of IPoE Subscribers Holds The Mix With Nothing Lost
    [Documentation]    An address and a delegated prefix by DHCPv6 on
    ...    every subscriber, and the mix as IPv6 to both.
    [Tags]    slow
    Protocol Should Hold Steady    ipoe6    ${gbps}

IPv6 Of PPPoE Subscribers Holds The Mix With Nothing Lost
    [Documentation]    An address by SLAAC and a prefix by DHCPv6
    ...    inside PPP, and the mix as IPv6 to both.
    [Tags]    slow
    Protocol Should Hold Steady    pppoe6    ${gbps-pppoe6}

The Box As LAC Holds The Mix With Nothing Lost
    [Documentation]    PPPoE subscribers tunnelled to four LNSs, which
    ...    the generator is. Every tunnel takes its share of the
    ...    thousand: on a real port a peer's ZLB arrives padded, and
    ...    one dropped as malformed stops a tunnel at its window of 64
    ...    (osvbng #715).
    ...    Upstream alone goes through the tunnel: BNG Blaster finds a
    ...    subscriber's call at its own LNS by a mark in the reply to
    ...    the subscriber's authentication, which behind a LAC is the
    ...    LAC's to give, and sends the downstream of one it has not
    ...    found as plain IP. The box routes that back out of the core
    ...    port and BNG Blaster counts it as received (osvbng #882).
    [Tags]    slow
    Protocol Should Hold Steady    l2tp-lac    ${gbps-l2tp}

The Box As LNS Holds The Mix With Nothing Lost
    [Documentation]    The calls of four LACs, which the generator
    ...    is, arrive on the core port, and the subscribers' traffic
    ...    leaves by it.
    [Tags]    slow
    Protocol Should Hold Steady    l2tp-lns    ${gbps-l2tp}

One Tunnel's Calls Reach Every Worker With The Box As LNS
    [Documentation]    osvbng #882: one LAC, so every call is in one
    ...    tunnel and the tunnel is one flow of UDP. Its thousand calls
    ...    are worked by every worker, each on the one its session id
    ...    names, at a rate one worker does not carry.
    [Tags]    slow
    Every Worker Should Work One Tunnel    l2tp-lns-one

Every Protocol Holds The Mix At Once On The Same Ports
    [Documentation]    IPoE, PPPoE, a LAC's tunnel and an LNS's, a
    ...    quarter of the subscribers and the rate each, on one pair
    ...    of ports: no rule or hand-off of one costs another a frame.
    ...    The LAC's tunnel carries its subscribers' upstream (see The
    ...    Box As LAC above).
    [Tags]    slow
    One LNS Alone
    Every Worker Should Work One Tunnel    together    ${gbps}

PPPoE's Whole Packet Passes Behind Two Tags
    [Documentation]    osvbng #712: 1492 octets of IP inside PPPoE
    ...    behind two tags is a frame of 1526, four more than a port
    ...    sized for one tag carries, and a ConnectX port refused it
    ...    both ways with nothing of VPP's counting it. Ten
    ...    subscribers and a trickle through the generator's kernel
    ...    interfaces, whose MTU the run raises: BNG Blaster's DPDK
    ...    port cannot send the frame.
    Protocol Should Hold Steady    pppoe-full    0.05    sessions=10    seconds=20

*** Keywords ***
Protocol Should Hold Steady
    [Arguments]    ${access}    ${gbps}    ${sessions}=${sessions}    ${seconds}=${seconds}
    ${out} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "load-steady", $access)    modules=os
    ${missed-before} =    Box Ports Missed
    ${rc}    ${log} =    Run And Return Rc And Output    sudo BLASTER_IO=${generator-io} BLASTER_PCI=${generator-pci} ${load}/blaster.sh run ${access} ${gbps} ${sessions} ${seconds} ${out} 2>&1
    Should Be Equal As Integers    ${rc}    0    the ${access} run failed: ${log}
    ${missed-after} =    Box Ports Missed
    ${text} =    Get File    ${out}/report.json
    ${r} =    Evaluate    json.loads($text)["report"]    modules=json
    Log    ${r}[traffic-streams]    console=yes
    Should Be Equal As Integers    ${r}[sessions-established]    ${sessions}
    # Where a frame was dropped is read before whether one was: a frame
    # the generator's own port discarded is counted by BNG Blaster as a
    # flow's loss, and is not the box's (it read as the box's on
    # 2026-12-20, one frame of a flow with 261 discarded at the
    # generator's access port and none at the box's).
    FOR    ${node}    IN    box    generator
        ${before} =    Discarded    ${out}/pause-${node}-before.json
        ${after} =    Discarded    ${out}/pause-${node}-after.json
        Should Be Equal As Integers    ${after}    ${before}    the ${node}'s ports discarded ${{ $after - $before }} frames
    END
    # What its card took and its receive threads were too late for is
    # no port's discard, and BNG Blaster counts it on the interface.
    ${late} =    Evaluate    sum(i.get("rx-hw-missed", 0) for i in $r["interfaces"])
    Should Be Equal As Integers    ${late}    0    the generator's receive threads missed ${late} frames
    ${flows} =    Set Variable    ${r}[traffic-streams]
    Should Be Equal As Integers    ${flows}[verified-flows]    ${flows}[total-flows]
    Should Be Equal As Integers    ${flows}[flow-rx-packet-loss-max]    0    a flow lost ${flows}[flow-rx-packet-loss-max] packets
    # The generator sent what was asked: a run it could not keep up
    # with is no proof of the rate named.
    ${asked} =    Get File    ${out}/offered-pps
    ${asked} =    Strip String    ${asked}
    # Both directions together: BNG Blaster counts the LNS case, whose
    # two directions share a port, on that port's one interface.
    ${sent} =    Evaluate    sum(i["tx-stream-packets"] for i in $r["network-interfaces"] + $r["access-interfaces"])
    Should Be True    ${sent} >= 0.98 * 2 * ${asked} * ${seconds}    the generator sent ${sent} packets, ${asked} a second each way were asked for ${seconds} seconds
    Should Be Equal As Integers    ${missed-after}    ${missed-before}    the box's ports missed frames

Every Worker Should Work One Tunnel
    [Documentation]    The case held steady, and what the L2TP input
    ...    node worked was shared: with a thousand random ids over 240
    ...    slots no worker has less than half an even share. A worker
    ...    that receives a tunnel for the others may work none of it,
    ...    one of the eight.
    [Arguments]    ${access}    ${gbps}=${gbps-l2tp-one}
    Execute VPP Command    ${up}    clear runtime
    Protocol Should Hold Steady    ${access}    ${gbps}
    ${runtime} =    Execute VPP Command    ${up}    show runtime
    ${worked} =    Evaluate    [int(m) for m in re.findall(r"bng-l2tp-input4\\s+\\S+\\s+\\d+\\s+(\\d+)", $runtime)]    modules=re
    Log    a worker's L2TP packets: ${worked}    console=yes
    ${even} =    Evaluate    sum($worked) / ${workers}
    ${busy} =    Evaluate    len([w for w in $worked if w >= $even / 2])
    Should Be True    ${busy} >= ${workers} - 1    ${busy} of ${workers} workers worked their share of the tunnel: ${worked}

One LNS Alone
    [Documentation]    The LNSs a one tunnel case has not would each be
    ...    tried and found dead: only the first is left in the set.
    FOR    ${n}    IN    2    3    4
        Delete CP Config Should Succeed    ${cp}
        ...    /subscriber-management/l2tp/tunnel-sets/tunnel-set[name=lns-scale]/tunnels/tunnel[name=lns-${n}]
    END

Box Ports Missed
    [Documentation]    Frames the box's ports had no buffer for, both
    ...    ports together. Read between runs, never during one.
    ${hw} =    Execute VPP Command    ${up}    show hardware-interfaces
    ${counts} =    Get Regexp Matches    ${hw}    rx_missed_errors\\s+(\\d+)    1
    ${sum} =    Evaluate    sum(int(c) for c in $counts)
    RETURN    ${sum}

Discarded
    [Arguments]    ${path}
    ${text} =    Get File    ${path}
    ${sum} =    Evaluate    sum(p["discarded"] for p in json.loads($text).values())    modules=json
    RETURN    ${sum}

Config With Workers
    ${out} =    Evaluate    os.path.join(os.path.dirname($LOG_FILE), "load-steady")    modules=os
    Create Directory    ${out}
    ${text} =    Get File    ${of-66}/config/cp/config.json
    ${doc} =    Evaluate    json.loads($text)    modules=json
    Set To Dictionary    ${doc}[user-planes][user-plane][0][dataplane][config]    workers=${${workers}}
    ${path} =    Set Variable    ${out}/config.json
    ${dump} =    Evaluate    json.dumps($doc)    modules=json
    Create File    ${path}    ${dump}
    RETURN    ${path}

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
    Run And Return Rc And Output    sudo ${load}/blaster.sh down
    Run And Return Rc And Output    sudo ${peer} release
    Run And Return Rc And Output    ${compose} down -v
    IF    '${bind}' == 'yes'
        Run And Return Rc And Output    sudo ${CURDIR}/../lib/hw-lag.sh reset
    END
    Run And Return Rc And Output    sudo ${load}/node.sh restore
