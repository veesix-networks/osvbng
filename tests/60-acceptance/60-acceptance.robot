# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
M2 proven together (context design/m2-acceptance.md): one ISP's day on
the compact HA pair an ISP would install. Each case is a row of that
document, ACC-1 onwards, and the cases run in its order on one
configuration (config/cp/config.json), committed once.

The rig is the document's "The rig" (ADR 0107 and its amendment of
2026-12-12): two boxes, each the release's qcow2 built from this
checkout under KVM, box A on node A (osvbng-dut-2) beside the
machinery in the topology beside this file, box B on node B
(osvbng-dut-1), driven and held over `ssh peer`
(tests/lib/acceptance-rig.sh). Each box's access0 and core0 are
virtual functions of real ports given whole to the guest and run
under DPDK: a ConnectX-5 function on L1, an X520 or X710 function on
L3. The boxes' management network is L4, bridged on both nodes: the
CPs' votes and journal, each UP's SCi and CPRi to the other box's CP,
the witness, RADIUS and the CGNAT log collector.

The suite needs both nodes and runs on node A, by hand (`make lab-up
suite=60-acceptance`, then `make lab-case`), not in a workflow.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../frr.robot
Resource            ../bngblaster.robot
Resource            ../osvbng.robot
Resource            ../netconf.robot

Suite Setup         Deploy Rig
Suite Teardown      Destroy Rig

*** Variables ***
${lab-name}         osvbng-acceptance
${lab-file}         ${CURDIR}/60-acceptance.clab.yml
${core}             clab-${lab-name}-core
${prefix}           clab-${lab-name}-
${subscribers}      clab-${lab-name}-subscribers
${radius}           clab-${lab-name}-freeradius
${collector}        clab-${lab-name}-collector
# The CGNAT log's observation domain (config/cp, nat/logging; ACC-8).
${domain}           6001
${rig}              ${CURDIR}/../lib/acceptance-rig.sh
${vm}               ${CURDIR}/../lib/host-vm.sh
${work}             /tmp/vbng-lab/acceptance
${bundles}          ${work}/bundles
${image}            ${work}/osvbng.qcow2
${bridge}           osvbng-acc-mgmt
# One detail file for both CPs (config/freeradius/detail).
${RADIUS_DETAIL}    /var/log/freeradius/radacct/detail-*
${witness}          172.30.60.2
&{address}          a=172.30.60.11    b=172.30.60.12
&{uplink}           a=10.100.0.11    b=10.100.0.12
&{peer-of}          a=b    b=a
@{boxes}            a    b
# The pools the group's active member advertises (ACC-3).
@{pools}            10.1.2.0/24    100.64.0.0/29    2001:db8:2::/64    2001:db8:200::/40    2001:db8:3::/48
# The rates every Accept carries, in bit/s (ACC-7).
${radius-up}        4000000
${radius-down}      6000000
# The rates ACC-9's CoA carries, in bit/s, and what its DAC (radclient
# in the RADIUS container, the Radclient keyword) is named and keyed by.
${coa-up}           2000000
${coa-down}         3000000
${freeradius}       ${radius}
${coa-secret}       coasecret
# The northbound an operator turns on (ACC-1's Pair Settings, read by
# ACC-10): node A is the management station on L4, ${nms} what it holds
# (the CA, the EMS's key, each box's host key), ${northbound} what a
# box holds. The CP has one gNMI listener, so the box's own CLI goes
# through TLS with a token as the station does with a password.
${nms}              ${work}/northbound
${northbound}       /etc/osvbng/northbound
${cli}              osvbng -ca ${northbound}/ca.pem -server-name osvbng-cp -token-file ${northbound}/cli-token
${nms-user}         nms
${nms-password}     nms-password
${ems-user}         ems
${description}      /system/config/description
${system-filter}    <system xmlns="urn:v6n:osvbng:system"/>
# The CPs' lease timings, osvbng-cp's defaults (Pair Settings sets
# none): the bound on a takeover after the leader dies (ACC-11).
${LEASE_DURATION}   ${15}
${RETRY_PERIOD}     ${2}
# The box ACC-11 powered off, for the readers that would ask it; empty
# while both boxes run.
${LOST}             ${EMPTY}
${group}            /access/resilience-groups/resilience-group[name=srg-1]
# A dual-stack session's session-traffic counters, both ways.
@{all-flows}        downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
...                 downstream-ipv6-rx-packets    upstream-ipv6-rx-packets
...                 downstream-ipv6pd-rx-packets    upstream-ipv6pd-rx-packets

*** Test Cases ***
ACC-1 Both Boxes Install From The Release's Image And Come Up Healthy
    [Documentation]    The operator's route on each box: the release's
    ...    qcow2 booted with the box's two functions passed through,
    ...    `osvbng install` with the node's settings and no bundle (the
    ...    image keeps the one it was made from), the pair's settings
    ...    in the packages' own files (cp.env, up.env), and the reboot
    ...    the installer asks for. After it both units run by
    ...    themselves, the user plane's unit has bound the Intel
    ...    function to vfio-pci (the ConnectX one stays on mlx5_core),
    ...    and VPP holds both ports by their roles with their links up.
    Northbound Material
    FOR    ${box}    IN    @{boxes}
        ${out} =    On Box Should Succeed    ${box}    osvbng install --answers /root/answers.json
        Should Contain    ${out}    [5/5] start the services ok
        Should Contain    ${out}    Reboot this host
        Pair Settings    ${box}
    END
    FOR    ${box}    IN    @{boxes}
        On Box    ${box}    systemctl reboot
    END
    Sleep    5s    the guests go down before SSH is asked again
    FOR    ${box}    IN    @{boxes}
        Wait For Box    ${box}    300
        ${cmdline} =    On Box Should Succeed    ${box}    cat /proc/cmdline
        Should Contain    ${cmdline}    intel_iommu=on iommu=pt
        Wait Until Keyword Succeeds    120s    2s    Box Units Should Be Active    ${box}
        ${driver} =    On Box Should Succeed    ${box}    basename $(readlink /sys/bus/pci/devices/0000:00:04.0/driver)
        Should Be Equal    ${driver}    vfio-pci
        ${driver} =    On Box Should Succeed    ${box}    basename $(readlink /sys/bus/pci/devices/0000:00:03.0/driver)
        Should Be Equal    ${driver}    mlx5_core
        Wait Until Keyword Succeeds    90s    2s    VPP Should Hold Ports Up    ${box}
    END

ACC-2 The Two Boxes Run As A Pair With The Witness Voting
    [Documentation]    ADR 0090 on the installed pair: one CP holds the
    ...    lease from all three voters and serves, the other follows it
    ...    over L4 at zero lag; the configuration is committed once,
    ...    on the leader with its own command, and reaches the
    ...    follower's journal; both user planes associate with the
    ...    leader and converge, one resilience group with box A's
    ...    member active and box B's backup.
    Wait Until Keyword Succeeds    120s    2s    Roles From The Metrics
    Wait Until Keyword Succeeds    30s    2s    Votes Should Be    ${LEADER}    3
    ${replica} =    On Box Should Succeed    ${LEADER}    ${cli} show replica
    Should Contain    ${replica}    role: LEADER
    Should Contain    ${replica}    follower[name=${address}[${FOLLOWER}]]
    On Box Should Succeed    ${LEADER}    ${cli} configure
    On Box Should Succeed    ${LEADER}    ${cli} set / "$(cat /root/config.json)"
    On Box Should Succeed    ${LEADER}    ${cli} commit -m "the acceptance rig's configuration" -acknowledge dataplane-restart
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    FOR    ${box}    IN    @{boxes}
        Wait Until Keyword Succeeds    120s    2s    User Plane Should Be Converged    up-${box}
    END
    Wait Until Keyword Succeeds    60s    2s    Member State Should Be    up-a    ACTIVE
    Wait Until Keyword Succeeds    60s    2s    Member State Should Be    up-b    BACKUP

ACC-3 The Core Learns The Pools Over BGP From The Active Box Only
    [Documentation]    Both boxes peer with the core over eBGP on L3
    ...    from their uplinks; the core holds every pool, which carries
    ...    the subscribers' addresses and prefixes (a subscriber's own
    ...    routes reach the core under its pool, research/
    ...    framed-route.md), once, from box A, whose member is active,
    ...    with box A's uplink as the next hop; box B, the backup,
    ...    advertises none, and both boxes learn the core's network.
    ...    The configuration gives each eBGP session an import and an
    ...    export policy: FRR follows rfc8212 and exchanges nothing on
    ...    an eBGP session without them.
    FOR    ${box}    IN    @{boxes}
        Wait For Core BGP Peer Established    ${core}    ${uplink}[${box}]
    END
    FOR    ${pool}    IN    @{pools}
        Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${pool}    1
        Core Best Path Should Be From    ${core}    ${pool}    ${uplink}[a]
    END
    Core Route Should Be Via    ${core}    10.1.2.0/24    ${uplink}[a]
    # The core installs an IPv6 route learned on the shared link by the
    # sender's link-local next hop: box A's on its uplink.
    ${link-local} =    On Box Should Succeed    a
    ...    ip netns exec dataplane ip -6 -o addr show dev ci-core-a scope link | awk '{print $4}' | cut -d/ -f1
    Core Route Should Be Via    ${core}    2001:db8:2::/64    ${link-local}
    FOR    ${box}    IN    @{boxes}
        Wait Until Keyword Succeeds    30s    2s    Box Should Route    ${box}    10.100.9.0/24
        Wait Until Keyword Succeeds    30s    2s    Box Should Route    ${box}    2001:db8:fff9::/64
    END

ACC-4 An IPoE Subscriber Comes Online On QinQ, Dual Stack, Authorised By RADIUS
    [Documentation]    bngblaster's IPoE subscriber on outer 100, inner 7
    ...    of L1 (circuit ac-ipoe): RADIUS accepts it by its MAC, the
    ...    policy's username format, before any address is given; it
    ...    then holds a DHCPv4 lease from homes, an IA_NA from homes6
    ...    and an IA_PD from homes-pd, rapid commit, from box A, whose
    ...    member is active. The leader shows it established on its
    ...    circuit and forwarded by up-a, and its IPv4, IPv6 and
    ...    delegated-prefix flows move both ways through the core.
    FreeRADIUS Ready    ${radius}
    # bngblaster runs both subscribers, so the IPoE case starts it and
    # the PPPoE case reads its other session; a rerun on the standing
    # rig starts it again, so both admissions are this run's.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    ${id} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
    Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    dhcpv6-state    Bound
    ${mac} =    Session Info Field    ${subscribers}    ${id}    mac
    Log Line Present    ${radius}    User-Name = "${mac}"
    RADIUS Should Accept And Reject None
    ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
    Should Match Regexp    ${v4}    ^10\\.1\\.2\\.\\d+$    the IPv4 lease ${v4} is not from homes
    ${na} =    Session Info Field    ${subscribers}    ${id}    ipv6-prefix
    Prefix Should Be Within    ${na}    128    2001:db8:2::/64
    ${pd} =    Session Info Field    ${subscribers}    ${id}    ipv6-delegated-prefix
    Prefix Should Be Within    ${pd}    56    2001:db8:200::/40
    Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ac-ipoe    ${mac}    ${v4}
    Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}
    ...    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
    ...    downstream-ipv6-rx-packets    upstream-ipv6-rx-packets
    ...    downstream-ipv6pd-rx-packets    upstream-ipv6pd-rx-packets

ACC-5 A PPPoE Subscriber Comes Online On QinQ, Dual Stack, By CHAP Against RADIUS
    [Documentation]    bngblaster's PPPoE subscriber on outer 200, inner
    ...    7 of L1 (circuit ac-pppoe): CHAP as user1, accepted by
    ...    RADIUS; IPCP gives it an address from homes, IPv6CP opens and
    ...    the link's RA the SLAAC prefix from ppp-slaac, and DHCPv6 in
    ...    the session an IA_PD from homes-pd (bngblaster 0.9.30's PPPoE
    ...    client asks IA_PD alone). The leader shows it established on
    ...    its circuit and forwarded by up-a, and its flows move both
    ...    ways through the core. Runs after ACC-4, which starts
    ...    bngblaster with both subscribers.
    ${id} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
    Session Info Field Should Match    ${subscribers}    ${id}    ipcp-state    Opened
    Session Info Field Should Match    ${subscribers}    ${id}    ip6cp-state    Opened
    Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    dhcpv6-state    Bound
    FOR    ${attr}    IN    User-Name \= "user1"    CHAP-Password = 0x    Framed-Protocol = PPP
        Log Line Present    ${radius}    ${attr}
    END
    RADIUS Should Accept And Reject None
    ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
    Should Match Regexp    ${v4}    ^10\\.1\\.2\\.\\d+$    the IPCP address ${v4} is not from homes
    ${slaac} =    Session Info Field    ${subscribers}    ${id}    ipv6-prefix
    Prefix Should Be Within    ${slaac}    64    2001:db8:3::/48
    ${pd} =    Session Info Field    ${subscribers}    ${id}    ipv6-delegated-prefix
    Prefix Should Be Within    ${pd}    56    2001:db8:200::/40
    Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ac-pppoe    user1    ${v4}
    Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}
    ...    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
    ...    downstream-ipv6-rx-packets    upstream-ipv6-rx-packets
    ...    downstream-ipv6pd-rx-packets    upstream-ipv6pd-rx-packets

ACC-6 Accounting Starts, Updates And Stops Both Subscribers At RADIUS
    [Documentation]    The leader accounts both subscribers to the rig's
    ...    RADIUS server (rfc2866, rfc2869 2.1): each online session has
    ...    a Start under its own Acct-Session-Id with the Accept's Class;
    ...    within the service profile's interval of 60 s plus 10 percent
    ...    an Interim-Update with nonzero packets and octets both ways,
    ...    the session time, the address bngblaster holds and its
    ...    delegated prefix (RAD-54: an interim carries every attribute
    ...    of a Stop); and once bngblaster releases both, one Stop each
    ...    with User-Request and counters no lower than the last
    ...    interim's. The detail file is one for both CPs (config/
    ...    freeradius/detail), so the sessions are found by their user
    ...    name: the IPoE one's MAC, the policy's format, and user1.
    [Tags]    slow
    # ACC-4 leaves both online; this case ends them, so a rerun of it
    # alone starts them again.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    not ${running}    Start BNG Blaster In Background    ${subscribers}
    ${ipoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    ${pppoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    # Keyed by bngblaster's session id, an integer.
    ${users} =    Evaluate    {$ipoe: $mac, $pppoe: 'user1'}
    ${accounting} =    Evaluate    {}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        ${acct} =    Wait Until Keyword Succeeds    30s    2s    Open Accounting Session    ${users}[${id}]
        Evaluate    $accounting.__setitem__($id, $acct)
        ${class} =    Radius Detail Last For    ${radius}    ${acct}    Start    Class
        Should Start With    ${class}    0x    ${users}[${id}]'s Start carries no Class
        Wait Until Keyword Succeeds    66s    2s    Interim Should Count Both Ways    ${acct}
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        ${pd} =    Session Info Field    ${subscribers}    ${id}    ipv6-delegated-prefix
        ${framed} =    Radius Detail Last For    ${radius}    ${acct}    Interim-Update    Framed-IP-Address
        Should Be Equal    ${framed}    ${v4}    ${acct}'s interim names ${framed}, bngblaster holds ${v4}
        ${delegated} =    Radius Detail Last For    ${radius}    ${acct}    Interim-Update    Delegated-IPv6-Prefix
        Should Be Equal    ${delegated}    ${pd}    ${acct}'s interim names ${delegated}, bngblaster holds ${pd}
    END
    Stop BNG Blaster    ${subscribers}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    30s    2s    Stop Should Close    ${accounting}[${id}]
    END

ACC-7 Both Subscribers Are Shaped From RADIUS And The Rates Hold At The Receiver
    [Documentation]    Both Accepts carry Veesix-Upstream-Rate 4000 and
    ...    Veesix-Downstream-Rate 6000 (config/freeradius/authorize; ADR
    ...    0060 point 7), each overriding for that session the rate of
    ...    the service profile `home`: its 20 Mbit/s upstream policer
    ...    and its 50 Mbit/s shaped downstream. Each session's streams
    ...    offer 16 Mbit/s of IPv4 each way (config/subscribers, not
    ...    started with bngblaster so no other case carries them), above
    ...    RADIUS's rates and below the profile's, so a rate at the
    ...    receiver is RADIUS's or nothing enforced it: the upstream
    ...    arrives at 4 Mbit/s at the network side, the policer metering
    ...    the IP packet (TR-178 R-305), and the downstream at 6 Mbit/s
    ...    at the subscriber, the shaper charging the frame as it leaves
    ...    (TR-178 R-319), so the IP rate sits a few percent under it,
    ...    within the ten percent of rx-bps-l3 (32 and 33's measure).
    # ACC-6 ends both subscribers; a run after it starts them again.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    not ${running}    Start BNG Blaster In Background    ${subscribers}
    FOR    ${type}    IN    ipoe    pppoe
        ${id} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ${type}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        ${flows} =    Session Stream Flow Ids    ${subscribers}    ${id}
        Start Session Streams    ${subscribers}    ${id}
        Rate Should Be    ${flows}[up]    ${radius-up}
        Rate Should Be    ${flows}[down]    ${radius-down}
        Stop Session Streams    ${subscribers}    ${id}
    END

ACC-8 Both Subscribers' IPv4 Is Translated And The CGNAT Log Reaches The Collector
    [Documentation]    The service profile `home` names the pool cgn (PBA,
    ...    blocks of 256 on 100.64.0.0/29 less .0, ADR 0062), so each
    ...    subscriber's IPv4 leaves box A translated: each session's nat
    ...    stream, UDP both ways (config/subscribers), arrives at
    ...    bngblaster's network side from an outside address and a port
    ...    inside the one block the leader's subscribers tree shows the
    ...    session holds, and the downstream flow, sent back to that
    ...    address and port, reaches the subscriber through the
    ...    translation (tests/36's proof). The leader exports the log over
    ...    UDP to the rig's collector on L4 (config/cp, observation domain
    ...    6001; rfc7011 10.3): each admission is a Port Block Allocation
    ...    record (rfc8158 4.6.10, natEvent 16) naming the inside address,
    ...    the block's outside address and port range and the pool's id,
    ...    timed within the admission; each release a De-allocation record
    ...    (natEvent 17) of the same block. The case starts bngblaster
    ...    afresh, so both admissions are its own, and ends both
    ...    subscribers, as ACC-6 does.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    ${t0} =    Evaluate    time.time()    modules=time
    Start BNG Blaster In Background    ${subscribers}
    ${held} =    Evaluate    {}
    FOR    ${type}    IN    ipoe    pppoe
        ${id} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ${type}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        ${blocks} =    Wait Until Keyword Succeeds    30s    2s    Leader NAT Blocks    ${v4}
        Length Should Be    ${blocks}    1    the ${type} subscriber ${v4} holds ${blocks}
        Evaluate    $held.__setitem__($v4, $blocks[0])
    END
    ${t1} =    Evaluate    time.time()    modules=time
    # The nat stream's two flows of each session; up and down wait for ACC-7.
    Wait For Stream Flows Verified    ${subscribers}    4
    FOR    ${type}    IN    ipoe    pppoe
        ${id} =    Session Of Type    ${type}
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        ${flows} =    Session Stream Flows    ${subscribers}    ${id}
        ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${flows}[nat/upstream]
        Should Not Be Equal    ${ip}    ${v4}    the ${type} subscriber's flow arrived untranslated
        Port Should Be In A Block    ${{ [$held[$v4]] }}    ${ip}    ${port}
    END
    Wait Until Keyword Succeeds    30s    1s    Collector Should Have Templates
    FOR    ${v4}    ${block}    IN    &{held}
        ${r} =    Wait Until Keyword Succeeds    30s    1s    Block Record    16    ${v4}    ${t0}
        Block Record Should Name    ${r}    ${block}
        # The guest's clock is the node's by kvm-clock; a second either
        # side is the margin for the two.
        Should Be True    (${t0} - 1) * 1000 <= ${r}[observationTimeMilliseconds] <= (${t1} + 1) * 1000
        ...    ${v4}'s allocation is timed outside its admission: ${r}
    END
    Stop BNG Blaster    ${subscribers}
    FOR    ${v4}    ${block}    IN    &{held}
        ${r} =    Wait Until Keyword Succeeds    30s    1s    Block Record    17    ${v4}    ${t1}
        Block Record Should Name    ${r}    ${block}
    END

ACC-9 A CoA Changes A Live Subscriber's Rate And A Disconnect Ends One
    [Documentation]    The configuration enables the dynamic authorization
    ...    server with no listen-address (config/cp; ADR 0056), as a
    ...    configuration two CPs share must: the CP that leads answers on
    ...    its own management address, and the rig's RADIUS server is its
    ...    one client. radclient there is the DAC and sends to the leading
    ...    box, the source of the session's accounting. A CoA-Request by
    ...    Acct-Session-Id (rfc5176 2.2, 3) carrying Veesix-Upstream-Rate
    ...    2000 and Veesix-Downstream-Rate 3000 (ADR 0060 point 7) is
    ...    ACKed for the IPoE subscriber, whose streams, offered 16 Mbit/s
    ...    each way, then arrive at 2 and 3 Mbit/s in place of the
    ...    Accept's 4 and 6 (ACC-7's measure), the session renegotiating
    ...    nothing. A Disconnect-Request (rfc5176 2.1) for the PPPoE
    ...    subscriber is ACKed: bngblaster's session ends, the leader's
    ...    tree no longer holds it, its Stop reaches RADIUS with
    ...    Admin-Reset (rfc5176 3.6 Note 4) and the IPoE subscriber stays
    ...    online and forwarding. The case starts bngblaster afresh, so a
    ...    rerun has its PPPoE subscriber back, and ends both, as ACC-8
    ...    does.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    ${ipoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    ${pppoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
    END
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    ${v4} =    Session Info Field    ${subscribers}    ${ipoe}    ipv4-address
    Roles From The Metrics
    ${das} =    Set Variable    ${address}[${LEADER}]
    # The rate, changed with the session live.
    ${acct} =    Wait Until Keyword Succeeds    30s    2s    Open Accounting Session    ${mac}
    ${out} =    Radclient    coa    Acct-Session-Id = "${acct}"\nVeesix-Upstream-Rate = 2000\nVeesix-Downstream-Rate = 3000    to=${das}
    Should Contain    ${out}    Received CoA-ACK
    Should Not Contain    ${out}    Error-Cause
    ${flows} =    Session Stream Flow Ids    ${subscribers}    ${ipoe}
    Start Session Streams    ${subscribers}    ${ipoe}
    Rate Should Be    ${flows}[up]    ${coa-up}
    Rate Should Be    ${flows}[down]    ${coa-down}
    Stop Session Streams    ${subscribers}    ${ipoe}
    Session State Should Be    ${subscribers}    ${ipoe}    Established
    Verify No Session Flaps    ${subscribers}
    # The other subscriber, ended.
    ${acct} =    Wait Until Keyword Succeeds    30s    2s    Open Accounting Session    user1
    ${out} =    Radclient    disconnect    Acct-Session-Id = "${acct}"    to=${das}
    Should Contain    ${out}    Received Disconnect-ACK
    Should Not Contain    ${out}    Error-Cause
    Wait Until Keyword Succeeds    30s    1s    Session State Should Be    ${subscribers}    ${pppoe}    Terminated
    Wait Until Keyword Succeeds    30s    2s    Leader Should Hold No Subscriber On    ac-pppoe
    Wait Until Keyword Succeeds    30s    2s    Stop Cause Should Be    ${acct}    Admin-Reset
    Session State Should Be    ${subscribers}    ${ipoe}    Established
    Subscriber On The Leader Should Be    ac-ipoe    ${mac}    ${v4}
    Session Flows Should Move    ${ipoe}    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
    Stop BNG Blaster    ${subscribers}

ACC-10 The Pair Is Operated From A Management Station And Its Own CLI
    [Documentation]    The northbound ACC-1 turned on, used as an ISP
    ...    uses it, with both subscribers online. Node A is the station
    ...    on L4. Show: the leader's CLI lists both subscribers
    ...    established on their circuits, and a gNMI Get of the
    ...    subscribers tree from the station, over TLS with its password
    ...    user, holds the same two by name and address. Metrics: a
    ...    scrape of each box from the station says which CP leads, and
    ...    the leader's counts two established sessions. Configuration:
    ...    one harmless leaf, the system description, is committed to
    ...    the leader three times and read back each time through
    ...    another frontend, so the three are one datastore: a gNMI Set
    ...    read by NETCONF get-config (the EMS, its key against the host
    ...    key the box made), a NETCONF edit-config and commit read by
    ...    the CLI in the applied state, a CLI configure, set and commit
    ...    read by a gNMI Get. Then the leaf is deleted, the follower's
    ...    journal is at zero lag, and neither subscriber renegotiated
    ...    or stopped forwarding. Client certificates, Subscribe and
    ...    NETCONF notifications are 26, 28 and 35's alone.
    [Teardown]    Remove The Description
    # ACC-9 ends both subscribers; a run after it starts them again.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    not ${running}    Start BNG Blaster In Background    ${subscribers}
    ${ipoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    ${pppoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
    END
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    ${ipoe_v4} =    Session Info Field    ${subscribers}    ${ipoe}    ipv4-address
    ${pppoe_v4} =    Session Info Field    ${subscribers}    ${pppoe}    ipv4-address
    Roles From The Metrics
    # Show, by the CLI on the box and by gNMI from the station.
    Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ac-ipoe    ${mac}    ${ipoe_v4}
    Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ac-pppoe    user1    ${pppoe_v4}
    ${out} =    Station gnmic    ${LEADER}    get    --type    state    --path    /subscriber-management/subscribers
    ${tree} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]['subscriber']    modules=json
    # A leaf another module augments in carries its module's name.
    ${seen} =    Evaluate    sorted((s['username'], s['ipv4-address'], s['status']) for s in ({k.split(':')[-1]: v for k, v in e['state'].items()} for e in $tree))
    ${want} =    Evaluate    sorted([($mac, $ipoe_v4, 'ESTABLISHED'), ('user1', $pppoe_v4, 'ESTABLISHED')])
    Should Be Equal    ${seen}    ${want}    the station's Get of the subscribers tree
    # Metrics, scraped from the station.
    ${leading} =    Box Metrics    ${LEADER}
    ${following} =    Box Metrics    ${FOLLOWER}
    Should Contain    ${following.splitlines()}    osvbng_cp_leader 0    the follower's scrape
    ${sessions} =    Metric Sum    ${leading}    osvbng_subscriber_sessions    status="ESTABLISHED"
    Should Be Equal As Numbers    ${sessions}    2    the leader's scrape counts ${sessions} established sessions
    # One leaf by each frontend, read back through another.
    Station gnmic    ${LEADER}    set    --update-path    ${description}    --update-value    acc-10-gnmi
    ${hostkey} =    Hostkey B64    ${nms}/host_key-${LEADER}.pub
    Netconf Connect    ems    ${address}[${LEADER}]    830    ${ems-user}    key_filename=${nms}/ems_key    hostkey_b64=${hostkey}
    ${value} =    Running Leaf Over Netconf    ems    ${system-filter}    description
    Should Be Equal    ${value}    acc-10-gnmi    NETCONF reads '${value}' after the gNMI Set
    ${r} =    Netconf Edit Config    ems    candidate    <system xmlns="urn:v6n:osvbng:system"><config><description>acc-10-netconf</description></config></system>
    Reply Should Be Ok    ${r}    edit-config
    ${r} =    Netconf Commit    ems    message=acc-10 by netconf
    Reply Should Be Ok    ${r}    commit
    Wait Until Keyword Succeeds    30s    1s    Applied Description Should Be    acc-10-netconf
    On Box Should Succeed    ${LEADER}    ${cli} configure
    On Box Should Succeed    ${LEADER}    ${cli} set ${description} acc-10-cli
    On Box Should Succeed    ${LEADER}    ${cli} commit -m "acc-10 by the cli"
    ${value} =    Description Over gNMI
    Should Be Equal    ${value}    acc-10-cli    gNMI reads '${value}' after the CLI's commit
    # The configuration as ACC-2 committed it, and nobody disturbed.
    Station gnmic    ${LEADER}    set    --delete    ${description}
    ${r} =    Netconf Get Config    ems    running    ${system-filter}
    Reply Should Be Ok    ${r}    get-config
    Should Not Contain    ${r}[xml]    <description>    the description is still in running
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    Verify No Session Flaps    ${subscribers}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Session State Should Be    ${subscribers}    ${id}    Established
        Session Flows Should Move    ${id}    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
    END

ACC-11 The Box That Leads Loses Power And Every Subscriber Stays Online
    [Documentation]    The box that leads is the one a small ISP can
    ...    least afford to lose: its CP holds the lease and its user
    ...    plane is the group's active member. The case finds the active
    ...    member's box and, where the other box's CP leads, has that CP
    ...    stopped gracefully first, as an operator moves the lead (ADR
    ...    0090 point 3), so one box holds both. With both subscribers
    ...    online and forwarding, that box loses power: its QEMU is
    ...    killed where it stands, CP, user plane and VPP with it. Then
    ...    the other CP holds the lease on its own vote and the
    ...    witness's within the lease's duration and two retries, the
    ...    group is active on the other box's member and the core's one
    ...    path to every pool is that box's, neither subscriber
    ...    renegotiated, each one's flows move both ways again for IPv4,
    ...    IPv6 and the delegated prefix, the new leader lists both as
    ...    forwarded by its own member, and each one's accounting
    ...    session goes on: an Interim-Update timed after the loss that
    ...    counts both ways, no second Start, no Stop and no
    ...    Accounting-On. The box stays off with its disk and its
    ...    functions; ACC-12 starts it, and so does a rerun of this
    ...    case, which needs both boxes.
    [Tags]    slow
    ${lose} =    One Box Should Hold The Lead And The Group
    ${keep} =    Set Variable    ${peer-of}[${lose}]
    # bngblaster afresh, so its flap counter and both admissions are
    # this run's.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    ${ipoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    ${pppoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    ${users} =    Evaluate    {$ipoe: $mac, $pppoe: 'user1'}
    ${circuits} =    Evaluate    {$ipoe: 'ac-ipoe', $pppoe: 'ac-pppoe'}
    ${accounting} =    Evaluate    {}
    ${addresses} =    Evaluate    {}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    dhcpv6-state    Bound
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        Evaluate    $addresses.__setitem__($id, $v4)
        Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ${circuits}[${id}]    ${users}[${id}]    ${v4}    member=up-${lose}
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}
        ...    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
        ...    downstream-ipv6-rx-packets    upstream-ipv6-rx-packets
        ...    downstream-ipv6pd-rx-packets    upstream-ipv6pd-rx-packets
        ${acct} =    Wait Until Keyword Succeeds    30s    2s    Open Accounting Session    ${users}[${id}]
        Evaluate    $accounting.__setitem__($id, $acct)
    END
    # The sessions in the follower's journal before its leader is gone.
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    ${on} =    Radius Event Count    ${radius}    Accounting-On
    # The power, lost.
    Power Off Box    ${lose}
    ${off} =    Evaluate    time.time()    modules=time
    Set Suite Variable    ${LOST}    ${lose}
    # tests/50's bound on a dead leader's lease, and the scrape's second.
    Wait Until Keyword Succeeds    ${{ $LEASE_DURATION + 2 * $RETRY_PERIOD + 3 }}s    1s    Roles From The Metrics
    ${took} =    Evaluate    round(time.time() - ${off}, 1)    modules=time
    Log    box ${keep} led ${took} s after box ${lose} lost power    console=yes
    Should Be Equal    ${LEADER}    ${keep}
    Votes Should Be    ${keep}    2
    # The group, on the member that is left, and the core following it.
    Wait Until Keyword Succeeds    30s    1s    Member State Should Be    up-${keep}    ACTIVE
    ${moved} =    Evaluate    round(time.time() - ${off}, 1)    modules=time
    Log    up-${keep} was active ${moved} s after box ${lose} lost power    console=yes
    FOR    ${pool}    IN    @{pools}
        Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${pool}    1
        Core Best Path Should Be From    ${core}    ${pool}    ${uplink}[${keep}]
    END
    # Every subscriber, online and forwarding.
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}
        ...    downstream-ipv4-rx-packets    upstream-ipv4-rx-packets
        ...    downstream-ipv6-rx-packets    upstream-ipv6-rx-packets
        ...    downstream-ipv6pd-rx-packets    upstream-ipv6pd-rx-packets
        Session State Should Be    ${subscribers}    ${id}    Established
        Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ${circuits}[${id}]    ${users}[${id}]    ${addresses}[${id}]    member=up-${keep}
    END
    Verify No Session Flaps    ${subscribers}
    # Accounting, continued by the CP that leads now: the profile's
    # interval of 60 s plus 10 percent, from wherever the cadence stood.
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    80s    2s    Interim Should Count Both Ways    ${accounting}[${id}]    since=${off}
        ${acct} =    Open Accounting Session    ${users}[${id}]
        Should Be Equal    ${acct}    ${accounting}[${id}]    ${users}[${id}]'s accounting session changed across the loss
    END
    Radius Event Count Should Be    ${radius}    Accounting-On    ${on}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Session State Should Be    ${subscribers}    ${id}    Established
    END
    Verify No Session Flaps    ${subscribers}

ACC-12 The Lost Box Returns As Backup And A Switchover Back Keeps Every Subscriber
    [Documentation]    The box ACC-11 lost gets its power back. The case
    ...    starts from a box that is off with both subscribers online
    ...    on the other; run alone on a rig whose boxes both run, it
    ...    loses the box that leads itself first, as ACC-11 does. The
    ...    box is started on its disk. Its CP finds the lead held and
    ...    follows at zero lag, the leader holding all three votes
    ...    again (ADR 0090). Its user plane, whose mirror last held the
    ...    group active, associates with the CP on the other box,
    ...    converges and reports the group BACKUP without having
    ...    announced it (ADR 0046 points 2 and 10: the promotion is not
    ...    reverted, and the CP's sync reaches a booting member before
    ...    its VPP does), so the core's one path to every pool stays
    ...    the surviving box's and neither subscriber renegotiates or
    ...    stops forwarding. Then the operator moves the group back by
    ...    committing `active-member`, the 4.5.47.2 switchover: the
    ...    returned member is ACTIVE and the other BACKUP, the core's
    ...    one path to every pool is the returned box's, each
    ...    subscriber's flows move both ways for IPv4, IPv6 and the
    ...    delegated prefix, the leader lists both as forwarded by the
    ...    returned member, neither renegotiated, and each one's
    ...    accounting session is the one it had, with no Accounting-On.
    ...    The case leaves the group on up-a, where the other cases
    ...    read it; which CP leads it leaves alone, since every reader
    ...    asks the metrics.
    [Tags]    slow
    ${back} =    A Box Should Be Off With Subscribers Online
    ${keep} =    Set Variable    ${peer-of}[${back}]
    ${ipoe} =    Session Of Type    ipoe
    ${pppoe} =    Session Of Type    pppoe
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    ${users} =    Evaluate    {$ipoe: $mac, $pppoe: 'user1'}
    ${circuits} =    Evaluate    {$ipoe: 'ac-ipoe', $pppoe: 'ac-pppoe'}
    ${accounting} =    Evaluate    {}
    ${addresses} =    Evaluate    {}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Session State Should Be    ${subscribers}    ${id}    Established
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        Evaluate    $addresses.__setitem__($id, $v4)
        Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ${circuits}[${id}]    ${users}[${id}]    ${v4}    member=up-${keep}
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}    @{all-flows}
        ${acct} =    Open Accounting Session    ${users}[${id}]
        Evaluate    $accounting.__setitem__($id, $acct)
    END
    Verify No Session Flaps    ${subscribers}
    ${on} =    Radius Event Count    ${radius}    Accounting-On
    # The power, back.
    Both Boxes Should Be On
    Set Suite Variable    ${LOST}    ${EMPTY}
    # Its CP follows: one leader, the one that led, and the returned
    # voter granting again after its lease's duration of silence.
    Wait Until Keyword Succeeds    120s    2s    Roles From The Metrics
    Should Be Equal    ${LEADER}    ${keep}    box ${back}'s CP took the lead on its return
    Wait Until Keyword Succeeds    ${LEASE_DURATION + 30}s    1s    Votes Should Be    ${keep}    3
    Wait Until Keyword Succeeds    60s    1s    Follower Lag Should Be Zero
    # Its user plane is the group's backup, and was never anything else.
    Wait Until Keyword Succeeds    120s    2s    User Plane Should Be Converged    up-${back}
    Wait Until Keyword Succeeds    60s    2s    Member State Should Be    up-${back}    BACKUP
    Member State Should Be    up-${keep}    ACTIVE
    ${announced} =    On Box Should Succeed    ${back}    journalctl -b -u osvbng-up -o cat --no-pager | grep -c '"msg":"srg announced' || true
    Should Be Equal As Integers    ${announced}    0    box ${back}'s user plane announced the group on its return
    Wait For Core BGP Peer Established    ${core}    ${uplink}[${back}]
    FOR    ${pool}    IN    @{pools}
        Core Path Count Should Be    ${core}    ${pool}    1
        Core Best Path Should Be From    ${core}    ${pool}    ${uplink}[${keep}]
    END
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Session State Should Be    ${subscribers}    ${id}    Established
        Session Flows Should Move    ${id}    @{all-flows}
    END
    Verify No Session Flaps    ${subscribers}
    # The switchover back, an operator's commit.
    Move The Group To    ${back}
    FOR    ${pool}    IN    @{pools}
        Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${pool}    1
        Core Best Path Should Be From    ${core}    ${pool}    ${uplink}[${back}]
    END
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    30s    2s    Session Flows Should Move    ${id}    @{all-flows}
        Session State Should Be    ${subscribers}    ${id}    Established
        Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ${circuits}[${id}]    ${users}[${id}]    ${addresses}[${id}]    member=up-${back}
        ${acct} =    Open Accounting Session    ${users}[${id}]
        Should Be Equal    ${acct}    ${accounting}[${id}]    ${users}[${id}]'s accounting session changed across the return
    END
    Radius Event Count Should Be    ${radius}    Accounting-On    ${on}
    Verify No Session Flaps    ${subscribers}
    # The group where ACC-3 to ACC-10 read it. Box A was the one lost
    # unless a run before this one left the group on up-b.
    IF    '${back}' != 'a'
        Move The Group To    a
        FOR    ${id}    IN    ${ipoe}    ${pppoe}
            Wait Until Keyword Succeeds    30s    2s    Session Flows Should Move    ${id}    @{all-flows}
        END
        Verify No Session Flaps    ${subscribers}
    END

ACC-13 The Box That Leads Is Updated With Subscribers Online And Rolled Back
    [Documentation]    One box of the pair is moved to the next release
    ...    and back with `osvbng update`, by the documented procedure
    ...    (docs/deploy/packages.md, Update), both subscribers online
    ...    throughout. The box is the one that leads, holding the CP
    ...    that leads and the group's active member, so the update
    ...    moves everything a pair can move. The operator first moves
    ...    the group to the other box's member, then puts 0.0.2's
    ...    bundle on the box (the same dataplane packages: the image
    ...    came with 0.0.1), reads the plan and applies it. The apply
    ...    restarts the box's CP and its agent, under a VPP that is the
    ...    same process after. The CP gives the lead up as it stops
    ...    (ADR 0090 point 3) and either box's may hold it after: the
    ...    restarted one asks first and usually has it back. The tool
    ...    learns the CP is healthy from its unit and not from gNMI,
    ...    which a follower does not serve and this pair's listener
    ...    refuses without a credential (ADR 0108). After the apply the
    ...    box runs 0.0.2, one CP leads with all three votes and the
    ...    other follows at zero lag, both user planes are converged,
    ...    the box's BACKUP, and the pair's and the northbound's
    ...    settings in cp.env and up.env are what they were. The
    ...    rollback is made on a CP that follows, the lead handed to the
    ...    other box first where the update left it here, so the case
    ...    updates the box in both roles; it puts 0.0.1 back with the
    ...    same held and the lead unmoved. Then the
    ...    group goes back to up-a, where the other cases read it. After
    ...    every step each subscriber's flows move both ways for IPv4,
    ...    IPv6 and the delegated prefix; neither renegotiated, each
    ...    one's accounting session is the one it had, and RADIUS saw
    ...    no Accounting-On. Both boxes are left on 0.0.1. The release
    ...    that does not start and an update of the dataplane packages
    ...    are tests/56's and nobody's yet.
    [Tags]    slow
    ${box} =    One Box Should Hold The Lead And The Group
    ${other} =    Set Variable    ${peer-of}[${box}]
    # bngblaster afresh, so its flap counter and both admissions are
    # this run's.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    ${ipoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ipoe
    ${pppoe} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    pppoe
    ${mac} =    Session Info Field    ${subscribers}    ${ipoe}    mac
    ${users} =    Evaluate    {$ipoe: $mac, $pppoe: 'user1'}
    ${accounting} =    Evaluate    {}
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    dhcpv6-state    Bound
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}    @{all-flows}
        ${acct} =    Wait Until Keyword Succeeds    30s    2s    Open Accounting Session    ${users}[${id}]
        Evaluate    $accounting.__setitem__($id, $acct)
    END
    ${on} =    Radius Event Count    ${radius}    Accounting-On
    Release On Box Should Be    ${box}    0.0.1
    ${settings} =    On Box Should Succeed    ${box}    sha256sum /etc/osvbng/cp.env /etc/osvbng/up.env
    FOR    ${file}    IN    second.bundle    second.bundle.sig
        Put On Box    ${box}    ${bundles}/${file}
    END
    # The documented procedure: the group away from the box first.
    Move The Group To    ${other}
    Both Subscribers Should Be Forwarded By    up-${other}
    # The dry run, which changes nothing.
    ${vpp} =    On Box Should Succeed    ${box}    pgrep -o -x vpp_main
    ${cp} =    On Box Should Succeed    ${box}    pgrep -x osvbng-cp
    ${agent} =    On Box Should Succeed    ${box}    pgrep -x osvbng-up
    ${plan} =    On Box Should Succeed    ${box}    osvbng update plan /root/second.bundle
    Should Contain    ${plan}    osvbng 0.0.2 over 0.0.1
    Should Contain    ${plan}    restarts the agent: VPP keeps forwarding
    Should Contain    ${plan}    restarts the control plane
    Should Not Contain    ${plan}    restarts the user plane
    Release On Box Should Be    ${box}    0.0.1
    Roles From The Metrics
    Should Be Equal    ${LEADER}    ${box}    the plan moved the lead
    # The update.
    ${out} =    On Box Should Succeed    ${box}    osvbng update apply /root/second.bundle
    Should Contain    ${out}    osvbng 0.0.2 is installed and healthy
    Release On Box Should Be    ${box}    0.0.2
    ${now} =    On Box Should Succeed    ${box}    pgrep -o -x vpp_main
    Should Be Equal    ${now}    ${vpp}    box ${box}'s VPP restarted under the update
    ${now} =    On Box Should Succeed    ${box}    pgrep -x osvbng-cp
    Should Not Be Equal    ${now}    ${cp}    box ${box}'s control plane was not restarted
    ${now} =    On Box Should Succeed    ${box}    pgrep -x osvbng-up
    Should Not Be Equal    ${now}    ${agent}    box ${box}'s agent was not restarted
    ${status} =    On Box Should Succeed    ${box}    osvbng update status
    Should Match Regexp    ${status}    last update: 0\\.0\\.1 to 0\\.0\\.2, completed
    Should Contain    ${status}    rollback: to osvbng 0.0.1
    ${kept} =    On Box Should Succeed    ${box}    sha256sum /etc/osvbng/cp.env /etc/osvbng/up.env
    Should Be Equal    ${kept}    ${settings}    the update changed box ${box}'s cp.env or up.env
    # One CP leads, whichever asked first after the stop.
    The Pair Should Be Whole With Backup    ${box}
    Log    box ${LEADER} leads after box ${box}'s update    console=yes
    Both Subscribers Should Be Forwarded By    up-${other}
    # The rollback, from the bundle the box kept, on a CP that follows.
    IF    '${LEADER}' == '${box}'
        Hand The Lead To    ${other}
        The Pair Should Be Whole With Backup    ${box}
    END
    ${out} =    On Box Should Succeed    ${box}    osvbng update rollback
    Should Contain    ${out}    osvbng 0.0.1 is installed and healthy
    Release On Box Should Be    ${box}    0.0.1
    ${now} =    On Box Should Succeed    ${box}    pgrep -o -x vpp_main
    Should Be Equal    ${now}    ${vpp}    box ${box}'s VPP restarted under the rollback
    ${kept} =    On Box Should Succeed    ${box}    sha256sum /etc/osvbng/cp.env /etc/osvbng/up.env
    Should Be Equal    ${kept}    ${settings}    the rollback changed box ${box}'s cp.env or up.env
    The Pair Should Be Whole With Backup    ${box}
    Should Be Equal    ${LEADER}    ${other}    the lead moved under the rollback of a follower
    Both Subscribers Should Be Forwarded By    up-${other}
    # The group where ACC-3 to ACC-10 read it: back on the box that was
    # updated when that is box A, left on box A when it is the other.
    IF    '${other}' != 'a'
        Move The Group To    a
        Both Subscribers Should Be Forwarded By    up-a
    END
    FOR    ${id}    IN    ${ipoe}    ${pppoe}
        ${acct} =    Open Accounting Session    ${users}[${id}]
        Should Be Equal    ${acct}    ${accounting}[${id}]    ${users}[${id}]'s accounting session changed across the update
    END
    Radius Event Count Should Be    ${radius}    Accounting-On    ${on}
    Verify No Session Flaps    ${subscribers}
    FOR    ${each}    IN    @{boxes}
        Release On Box Should Be    ${each}    0.0.1
    END

ACC-14 The Whole Site Loses Power And Every Subscriber Is Back Online After The Storm
    [Documentation]    The outage a pair does not ride through: the site
    ...    goes dark, both boxes and the access network with them, and
    ...    when the power returns every subscriber dials at once
    ...    (Brandon, 2026-12-13). The storm is 120 subscribers of the
    ...    case's own (config/subscribers/storm.json): 60 IPoE on ac-ipoe
    ...    and 60 PPPoE on ac-pppoe, dual stack, authorised by RADIUS,
    ...    all started in the same second. The count is the rig's:
    ...    bngblaster's function holds 127 subscriber MACs (lib/
    ...    acceptance-rig.sh machinery) and the pool homes 241
    ...    addresses; the wave at scale is tests/19's. With all 120
    ...    online and in both journals, bngblaster is killed with no
    ...    release sent and both boxes lose power in the same moment.
    ...    Both are powered on together and bngblaster is started at
    ...    once, so every subscriber is already retrying while the
    ...    boxes boot. It is a pair's cold start: no CP leads anywhere,
    ...    both journals still hold every session, each voter is silent
    ...    for a lease's duration (ADR 0090), and each user plane boots
    ...    from its mirror with no CP to ask (ADR 0046 point 10). After
    ...    it every subscriber is back online: all 120 established in
    ...    bngblaster with every family, each one's flows moving both
    ...    ways for IPv4, IPv6 and the delegated prefix; the leader
    ...    lists exactly those 120, established, with bngblaster's
    ...    addresses, forwarded by up-a, and holds nothing of before the
    ...    outage; RADIUS refused nobody, and each subscriber has one
    ...    open accounting session with an Interim-Update after the
    ...    return that counts both ways; one CP leads with three votes
    ...    and the other follows at zero lag; up-a is the group's active
    ...    member as it was and up-b its backup, and the core holds one
    ...    path to every pool, box A's. The case then ends its
    ...    subscribers, so the rig is left as the other cases find it.
    [Tags]    slow
    ${storm} =    Evaluate    json.load(open('${CURDIR}/config/subscribers/storm.json'))['sessions']['count']    modules=json
    Rig Should Succeed    machinery    ${prefix}    ${storm}
    # The pair whole, the group where the other cases read it.
    Both Boxes Should Be On
    Set Suite Variable    ${LOST}    ${EMPTY}
    Wait Until Keyword Succeeds    180s    2s    Roles From The Metrics
    ${active} =    Wait Until Keyword Succeeds    120s    2s    Box Of The Active Member
    IF    '${active}' != 'a'    Move The Group To    a
    The Pair Should Be Whole With Backup    b
    # The site's subscribers, online before the outage.
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    ${running}    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    60s    2s    Leader Should Hold No Subscriber
    Start BNG Blaster In Background    ${subscribers}    /config/storm.json
    Wait For Sessions Established    ${subscribers}    ${storm}    120s
    ${held} =    Wait Until Keyword Succeeds    60s    2s    Every Storm Session Should Hold Every Family    ${storm}
    Wait Until Keyword Succeeds    60s    2s    Leader Should Hold The Storm    ${held}    up-a
    Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
    # The site, dark: no subscriber says goodbye, no box shuts down.
    Docker Exec    ${subscribers}    kill -KILL $(pidof bngblaster)
    Power Both Boxes    power-off
    FOR    ${box}    IN    @{boxes}
        ${off} =    Box Is Off    ${box}
        Should Be True    ${off}    box ${box} still runs
    END
    # The power, back, and every subscriber dialling from that moment.
    Power Both Boxes    power-on
    ${on} =    Evaluate    time.time()    modules=time
    Start BNG Blaster In Background    ${subscribers}    /config/storm.json
    Wait Until Keyword Succeeds    300s    2s    Roles From The Metrics
    ${led} =    Evaluate    round(time.time() - ${on}, 1)    modules=time
    Log    box ${LEADER} led ${led} s after the power returned    console=yes
    Wait For Sessions Established    ${subscribers}    ${storm}    300s
    ${online} =    Evaluate    time.time()    modules=time
    Log    all ${storm} subscribers were online ${{ round($online - $on, 1) }} s after the power returned    console=yes
    ${held} =    Wait Until Keyword Succeeds    60s    2s    Every Storm Session Should Hold Every Family    ${storm}
    Wait Until Keyword Succeeds    60s    2s    Every Session Flow Moves    ${subscribers}    ${storm}
    ${flapped} =    Sessions Flapped    ${subscribers}
    # The pair, whole again, the group where the outage found it.
    FOR    ${box}    IN    @{boxes}
        Wait For Box    ${box}    300
        Wait Until Keyword Succeeds    120s    2s    Box Units Should Be Active    ${box}
        Wait Until Keyword Succeeds    90s    2s    VPP Should Hold Ports Up    ${box}
    END
    The Pair Should Be Whole With Backup    b
    FOR    ${pool}    IN    @{pools}
        Wait Until Keyword Succeeds    60s    2s    Core Path Count Should Be    ${core}    ${pool}    1
        Core Best Path Should Be From    ${core}    ${pool}    ${uplink}[a]
    END
    # What the leader holds: these subscribers and nothing of before.
    Wait Until Keyword Succeeds    60s    2s    Leader Should Hold The Storm    ${held}    up-a
    ${metrics} =    Box Metrics    ${LEADER}
    ${sessions} =    Metric Sum    ${metrics}    osvbng_subscriber_sessions    status="ESTABLISHED"
    Should Be Equal As Numbers    ${sessions}    ${storm}    the leader's scrape counts ${sessions} established sessions
    RADIUS Should Accept And Reject None
    # Accounting for every one of them: the profile's interval of 60 s
    # plus 10 percent from the last admission, and the scrape's margin.
    Wait Until Keyword Succeeds    80s    2s    Every Subscriber Should Have One Accounting Session Counting    ${storm}    ${online}
    # Nobody dropped once online.
    Sessions Established Should Be    ${subscribers}    ${storm}
    Sessions Flapped Should Be    ${subscribers}    ${flapped}
    Every Session Flow Moves    ${subscribers}    ${storm}
    # The rig as the other cases find it: no subscriber held.
    Stop BNG Blaster    ${subscribers}    120s
    Wait Until Keyword Succeeds    60s    2s    Leader Should Hold No Subscriber

*** Keywords ***
Power Both Boxes
    [Documentation]    Both boxes' power lost or returned in the same
    ...    moment (lib/host-vm.sh power-off, power-on): box B's command
    ...    is on its way over `ssh peer` while box A's runs here.
    [Arguments]    ${action}
    ${b} =    Start Process    ${rig}    box-b    ${action}    ${work}/box-b    stderr=STDOUT
    ${a} =    Run Process    ${vm}    ${action}    ${work}/box-a    stderr=STDOUT
    ${b} =    Wait For Process    ${b}    timeout=60s    on_timeout=kill
    Should Be Equal As Integers    ${a.rc}    0    box a ${action}: ${a.stdout}
    Should Be Equal As Integers    ${b.rc}    0    box b ${action}: ${b.stdout}

Every Storm Session Should Hold Every Family
    [Documentation]    Each of bngblaster's sessions is established with
    ...    all it asked for: an IPoE one its DHCPv4 lease, IA_NA and
    ...    IA_PD, a PPPoE one IPCP and IPv6CP opened, the link's SLAAC
    ...    prefix and its IA_PD; half are of each type. Returns each
    ...    type's IPv4 addresses, as the leader should list them.
    [Arguments]    ${count}
    ${held} =    Evaluate    {'ipoe': [], 'pppoe': []}
    FOR    ${id}    IN RANGE    1    ${count} + 1
        ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    session-info session-id ${id}
        Should Be Equal As Integers    ${rc}    0    session-info failed: ${out}
        ${s} =    Evaluate    json.loads($out)['session-info']    modules=json
        ${want} =    Evaluate    {'session-state': 'Established', 'dhcpv6-state': 'Bound'} | ({'ipcp-state': 'Opened', 'ip6cp-state': 'Opened'} if $s['type'] == 'pppoe' else {})
        ${wrong} =    Evaluate    {k: $s.get(k) for k in $want if $s.get(k) != $want[k]}
        Should Be Empty    ${wrong}    session ${id} (${s}[type]): ${wrong}
        ${missing} =    Evaluate    [k for k in ('ipv4-address', 'ipv6-prefix', 'ipv6-delegated-prefix') if not $s.get(k)]
        Should Be Empty    ${missing}    session ${id} (${s}[type]) holds no ${missing}
        Evaluate    $held[$s['type']].append($s['ipv4-address'])
    END
    ${half} =    Evaluate    ${count} // 2
    Length Should Be    ${held}[ipoe]    ${half}    bngblaster's IPoE sessions
    Length Should Be    ${held}[pppoe]    ${half}    bngblaster's PPPoE sessions
    RETURN    ${held}

Leader Should Hold The Storm
    [Documentation]    The leader's `osvbng show subscribers` is exactly
    ...    bngblaster's sessions: every row established and forwarded by
    ...    the member, and each circuit's addresses the ones bngblaster
    ...    holds there, so a session of before the outage that the
    ...    leader still held would be a row too many.
    [Arguments]    ${held}    ${member}
    Roles From The Metrics
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show subscribers
    ${rows} =    Show Rows    ${out}
    ${wrong} =    Evaluate    [r for r in $rows if r.get('status') != 'ESTABLISHED' or r.get('forwarding-member') != $member or r.get('resilience-group') != 'srg-1']
    Should Be Empty    ${wrong}    not established on ${member}: ${wrong}
    FOR    ${type}    ${circuit}    IN    ipoe    ac-ipoe    pppoe    ac-pppoe
        ${listed} =    Evaluate    sorted([r.get('ipv4-address', '') for r in $rows if r.get('circuit', '').startswith($circuit)])
        ${want} =    Evaluate    sorted($held[$type])
        Should Be Equal    ${listed}    ${want}    the leader's subscribers on ${circuit}
    END
    Length Should Be    ${rows}    ${{ len($held['ipoe']) + len($held['pppoe']) }}    the leader's subscribers

Leader Should Hold No Subscriber
    Roles From The Metrics
    FOR    ${circuit}    IN    ac-ipoe    ac-pppoe
        Leader Should Hold No Subscriber On    ${circuit}
    END

Every Subscriber Should Have One Accounting Session Counting
    [Documentation]    RADIUS holds one session with a Start and no Stop
    ...    for each of the subscribers, each under its own user name, so
    ...    whatever the outage cut short was closed; and each has an
    ...    Interim-Update the server received after the instant
    ...    (seconds) that counts packets and octets both ways.
    [Arguments]    ${count}    ${since}
    ${records} =    Radius Records    ${radius}
    ${stopped} =    Evaluate    {r['id'] for r in $records if r['status'] == 'Stop'}
    ${open} =    Evaluate    {r['id']: r['user'] for r in $records if r['status'] == 'Start' and r['id'] not in $stopped}
    ${users} =    Evaluate    sorted(set($open.values()))
    Length Should Be    ${open}    ${count}    the sessions with a Start and no Stop: ${open}
    Length Should Be    ${users}    ${count}    the users with an open session: ${users}
    ${counting} =    Evaluate    {r['id'] for r in $records if r['status'] == 'Interim-Update' and r['time'] >= ${since} and r['in_packets'] > 0 and r['out_packets'] > 0 and r['in_octets'] > 0 and r['out_octets'] > 0}
    ${silent} =    Evaluate    sorted([$open[i] for i in $open if i not in $counting])
    Should Be Empty    ${silent}    no Interim-Update counting both ways since ${since} for ${silent}

Release On Box Should Be
    [Documentation]    dpkg on the box holds the release's own three
    ...    packages at the version, the units run, and the two programs
    ...    that run are the installed files, not ones since replaced.
    [Arguments]    ${box}    ${version}
    ${held} =    On Box Should Succeed    ${box}    dpkg-query -W osvbng osvbng-cp osvbng-up | awk '{print $2}' | sort -u
    Should Be Equal    ${held}    ${version}    box ${box}'s packages
    Box Units Should Be Active    ${box}
    FOR    ${program}    IN    osvbng-cp    osvbng-up
        ${exe} =    On Box Should Succeed    ${box}    readlink /proc/$(pgrep -x ${program})/exe
        Should Be Equal    ${exe}    /usr/bin/${program}    box ${box}'s ${program} runs a replaced file
    END

The Pair Should Be Whole With Backup
    [Documentation]    One CP leads with all three votes (a voter is
    ...    silent for a lease's duration after its start) and the other
    ...    follows it at zero lag; both user planes are converged, the
    ...    box's the group's backup and the other member active.
    [Arguments]    ${box}
    Wait Until Keyword Succeeds    30s    1s    Roles From The Metrics
    Wait Until Keyword Succeeds    ${LEASE_DURATION + 30}s    1s    Votes Should Be    ${LEADER}    3
    Wait Until Keyword Succeeds    60s    1s    Follower Lag Should Be Zero
    FOR    ${up}    IN    @{boxes}
        Wait Until Keyword Succeeds    120s    2s    User Plane Should Be Converged    up-${up}
    END
    Wait Until Keyword Succeeds    60s    2s    Member State Should Be    up-${box}    BACKUP
    Member State Should Be    up-${peer-of}[${box}]    ACTIVE

Both Subscribers Should Be Forwarded By
    [Documentation]    Each of bngblaster's two sessions is established,
    ...    never renegotiated, its flows move both ways for IPv4, IPv6
    ...    and the delegated prefix, and the leader lists it with the
    ...    address bngblaster holds as forwarded by the member.
    [Arguments]    ${member}
    FOR    ${type}    ${circuit}    IN    ipoe    ac-ipoe    pppoe    ac-pppoe
        ${id} =    Session Of Type    ${type}
        Wait Until Keyword Succeeds    30s    2s    Session Flows Should Move    ${id}    @{all-flows}
        Session State Should Be    ${subscribers}    ${id}    Established
        ${v4} =    Session Info Field    ${subscribers}    ${id}    ipv4-address
        ${mac} =    Session Info Field    ${subscribers}    ${id}    mac
        ${user} =    Set Variable If    '${type}' == 'ipoe'    ${mac}    user1
        Wait Until Keyword Succeeds    30s    2s    Subscriber On The Leader Should Be    ${circuit}    ${user}    ${v4}    member=${member}
    END
    Verify No Session Flaps    ${subscribers}

One Box Should Hold The Lead And The Group
    [Documentation]    Both boxes on, and the box of the group's active
    ...    member leading: where the other box's CP leads it is stopped
    ...    gracefully first so the lead moves (m2-acceptance.md, "the
    ...    box that leads"). Both CPs voting, the follower at zero lag
    ...    and both user planes converged before it returns the box.
    Both Boxes Should Be On
    Set Suite Variable    ${LOST}    ${EMPTY}
    Wait Until Keyword Succeeds    180s    2s    Roles From The Metrics
    ${box} =    Wait Until Keyword Succeeds    120s    2s    Box Of The Active Member
    Wait Until Keyword Succeeds    120s    2s    Member State Should Be    up-${peer-of}[${box}]    BACKUP
    IF    '${LEADER}' != '${box}'    Hand The Lead To    ${box}
    # A voter is silent for a lease's duration after its start.
    Wait Until Keyword Succeeds    ${LEASE_DURATION + 30}s    1s    Votes Should Be    ${box}    3
    Wait Until Keyword Succeeds    60s    1s    Follower Lag Should Be Zero
    FOR    ${up}    IN    @{boxes}
        Wait Until Keyword Succeeds    120s    2s    User Plane Should Be Converged    up-${up}
    END
    RETURN    ${box}

A Box Should Be Off With Subscribers Online
    [Documentation]    ACC-12's start, returned as the box that is off.
    ...    A box ACC-11 left off is taken as it is, bngblaster started
    ...    where a run since stopped it. With both boxes running the
    ...    loss is made here, ACC-11's without its readings: one box
    ...    holding the lead and the group, both subscribers online on
    ...    it and in the follower's journal, its power lost, the other
    ...    CP leading and the group active on its member.
    # Robot's names ignore case: a local named as ${LOST} would be it.
    ${back} =    Set Variable    ${EMPTY}
    FOR    ${box}    IN    @{boxes}
        ${off} =    Box Is Off    ${box}
        IF    ${off}
            ${back} =    Set Variable    ${box}
        END
    END
    Set Suite Variable    ${LOST}    ${back}
    ${running} =    Run Keyword And Return Status    BNG Blaster Is Running    ${subscribers}
    IF    '${back}' == ''
        ${back} =    One Box Should Hold The Lead And The Group
        IF    ${running}    Stop BNG Blaster    ${subscribers}
        ${running} =    Set Variable    ${False}
    END
    IF    not ${running}    Start BNG Blaster In Background    ${subscribers}
    FOR    ${type}    IN    ipoe    pppoe
        ${id} =    Wait Until Keyword Succeeds    60s    2s    Session Of Type    ${type}
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    session-state    Established
        Wait Until Keyword Succeeds    60s    2s    Session Info Field Should Match    ${subscribers}    ${id}    dhcpv6-state    Bound
        Wait Until Keyword Succeeds    60s    2s    Session Flows Should Move    ${id}    @{all-flows}
    END
    IF    '${LOST}' == ''
        Wait Until Keyword Succeeds    30s    1s    Follower Lag Should Be Zero
        Power Off Box    ${back}
        Set Suite Variable    ${LOST}    ${back}
    END
    # ACC-11's bounds: the lease, then ADR 0046 point 11's hold.
    Wait Until Keyword Succeeds    ${{ $LEASE_DURATION + 2 * $RETRY_PERIOD + 3 }}s    1s    Roles From The Metrics
    Should Be Equal    ${LEADER}    ${peer-of}[${back}]
    Wait Until Keyword Succeeds    30s    1s    Member State Should Be    up-${peer-of}[${back}]    ACTIVE
    RETURN    ${back}

Move The Group To
    [Documentation]    The operator's switchover (TR-459 4.5.47.2): the
    ...    group's `active-member` committed on the leader to the box's
    ...    member, which becomes ACTIVE and the other BACKUP.
    [Arguments]    ${box}
    Roles From The Metrics
    On Box Should Succeed    ${LEADER}    ${cli} configure
    On Box Should Succeed    ${LEADER}    ${cli} set "${group}/config/active-member" up-${box}
    On Box Should Succeed    ${LEADER}    ${cli} commit -m "the group back to up-${box}"
    Wait Until Keyword Succeeds    30s    1s    Member State Should Be    up-${box}    ACTIVE
    Wait Until Keyword Succeeds    30s    1s    Member State Should Be    up-${peer-of}[${box}]    BACKUP

Both Boxes Should Be On
    [Documentation]    A box a run before left without power (ACC-11
    ...    does) is started on its disk and waited for as ACC-1 waits
    ...    after its reboot: its units and VPP's ports.
    FOR    ${box}    IN    @{boxes}
        ${running} =    Box Is Running    ${box}
        IF    ${running}    CONTINUE
        IF    '${box}' == 'a'
            ${result} =    Run Process    ${vm}    power-on    ${work}/box-a    stderr=STDOUT
        ELSE
            ${result} =    Run Process    ${rig}    box-b    power-on    ${work}/box-b    stderr=STDOUT
        END
        Should Be Equal As Integers    ${result.rc}    0    box ${box} did not start: ${result.stdout}
        Wait For Box    ${box}    300
        Wait Until Keyword Succeeds    120s    2s    Box Units Should Be Active    ${box}
        Wait Until Keyword Succeeds    90s    2s    VPP Should Hold Ports Up    ${box}
    END

Power Off Box
    [Documentation]    The box's power, lost: its QEMU killed on its node
    ...    (lib/host-vm.sh power-off), the guest's disk, taps and
    ...    functions left as they are.
    [Arguments]    ${box}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    power-off    ${work}/box-a    stderr=STDOUT
    ELSE
        ${result} =    Run Process    ${rig}    box-b    power-off    ${work}/box-b    stderr=STDOUT
    END
    Should Be Equal As Integers    ${result.rc}    0    box ${box}: ${result.stdout}

Box Is Off
    [Arguments]    ${box}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    is-off    ${work}/box-a
    ELSE
        ${result} =    Run Process    ${rig}    box-b    is-off    ${work}/box-b
    END
    RETURN    ${{ $result.rc == 0 }}

Box Of The Active Member
    [Documentation]    The box whose user plane the leader shows ACTIVE
    ...    for the group.
    FOR    ${box}    IN    @{boxes}
        ${active} =    Run Keyword And Return Status    Member State Should Be    up-${box}    ACTIVE
        IF    ${active}    RETURN    ${box}
    END
    Fail    the leader shows no member of srg-1 ACTIVE

Hand The Lead To
    [Documentation]    The operator's way to move the lead: the leading
    ...    CP stopped, which releases its grants on every voter so the
    ...    other acquires at its next attempt (ADR 0090 point 3, tests/50
    ...    "A Graceful Stop Hands Over At Once"), then started again to
    ...    follow.
    [Arguments]    ${box}
    ${other} =    Set Variable    ${peer-of}[${box}]
    On Box Should Succeed    ${other}    systemctl stop osvbng-cp
    TRY
        Wait Until Keyword Succeeds    ${LEASE_DURATION}s    1s    Box Should Lead    ${box}
    FINALLY
        On Box Should Succeed    ${other}    systemctl start osvbng-cp
    END
    Wait Until Keyword Succeeds    120s    2s    Roles From The Metrics
    Should Be Equal    ${LEADER}    ${box}    the lead did not move to box ${box}

Box Should Lead
    [Arguments]    ${box}
    ${metrics} =    Box Metrics    ${box}
    Should Contain    ${metrics.splitlines()}    osvbng_cp_leader 1    box ${box} does not lead

Applied Description Should Be
    [Documentation]    The leader's CLI shows the description in the
    ...    system's state, the configuration as applied.
    [Arguments]    ${expected}
    ${value} =    State On Leader    /system/state/description
    Should Be Equal    ${value}    ${expected}    the CLI shows '${value}'

Leader Should Hold No Subscriber On
    [Arguments]    ${circuit}
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show subscribers
    ${rows} =    Show Rows    ${out}
    ${mine} =    Evaluate    [r for r in $rows if r.get('circuit', '').startswith($circuit)]
    Should Be Empty    ${mine}    the leader still holds a subscriber on ${circuit}: ${out}

Stop Cause Should Be
    [Documentation]    The session's Stop is at RADIUS with the cause.
    [Arguments]    ${acct}    ${cause}
    ${got} =    Radius Detail Last For    ${radius}    ${acct}    Stop    Acct-Terminate-Cause
    Should Be Equal    ${got}    ${cause}    ${acct}'s Stop has cause '${got}'

Leader NAT Blocks
    [Documentation]    The blocks the leader's subscribers tree shows for
    ...    the session holding the IPv4 address, as (outside, port-start,
    ...    port-end), in the pool cgn: the session's id from `osvbng show
    ...    subscribers`, then its nat counters.
    [Arguments]    ${v4}
    Roles From The Metrics
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show subscribers
    ${rows} =    Show Rows    ${out}
    ${mine} =    Evaluate    [r['id'] for r in $rows if r.get('ipv4-address') == $v4]
    Length Should Be    ${mine}    1    the sessions with ${v4}: ${out}
    ${nat} =    Set Variable    /subscriber-management/subscribers/subscriber[id=${mine}[0]]/state/counters/nat
    ${pool} =    State On Leader    ${nat}/pool
    Should Be Equal    ${pool}    cgn    ${v4} is in pool ${pool}
    ${out} =    State On Leader    ${nat}/blocks/block
    ${rows} =    Show Rows    ${out}
    ${blocks} =    Evaluate    sorted((r['outside-address'], int(r['port-start']), int(r['port-end'])) for r in $rows)
    RETURN    ${blocks}

Show Rows
    [Documentation]    A table `osvbng show` printed, as one dict per row
    ...    keyed by its header (columns two spaces apart or more).
    [Arguments]    ${out}
    ${rows} =    Evaluate    (lambda ls: [dict(zip(re.split(r' {2,}', ls[0].strip()), re.split(r' {2,}', l.strip()))) for l in ls[1:] if l.strip()])($out.splitlines())    modules=re
    RETURN    ${rows}

Collector Records
    [Documentation]    The data records of every message the collector
    ...    logged, after checking each message is IPFIX (version 10) from
    ...    the configured observation domain.
    ${rc}    ${out} =    Docker Exec    ${collector}    cat /var/log/ipfix.jsonl
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${messages} =    Evaluate    [m for m in (json.loads(l) for l in $out.splitlines() if l.strip()) if 'message' in m]    modules=json
    ${foreign} =    Evaluate    [m for m in $messages if m['version'] != 10 or m['domain'] != ${domain}]
    Should Be Empty    ${foreign}    messages not of domain ${domain}
    ${records} =    Evaluate    [r for m in $messages for r in m['records']]
    RETURN    ${records}

Collector Should Have Templates
    ${rc}    ${out} =    Docker Exec    ${collector}    cat /var/log/ipfix.jsonl
    Should Contain    ${out}    "templates": [2    the collector holds no template set yet

Block Record
    [Documentation]    The last record of the event (16 allocation, 17
    ...    de-allocation) for the inside address timed after since
    ...    (seconds; a second of margin for the guest's clock).
    [Arguments]    ${event}    ${v4}    ${since}
    ${records} =    Collector Records
    ${mine} =    Evaluate    [r for r in $records if r.get('natEvent') == ${event} and r.get('sourceIPv4Address') == $v4 and r['observationTimeMilliseconds'] >= (${since} - 1) * 1000]
    Should Not Be Empty    ${mine}    no natEvent ${event} for ${v4} since ${since}
    RETURN    ${mine}[-1]

Block Record Should Name
    [Documentation]    The record carries the block as the tree shows it
    ...    and the pool cgn's id.
    [Arguments]    ${r}    ${block}
    Should Be Equal    ${r}[postNATSourceIPv4Address]    ${block}[0]    ${r}
    Should Be Equal As Integers    ${r}[portRangeStart]    ${block}[1]    ${r}
    Should Be Equal As Integers    ${r}[portRangeEnd]    ${block}[2]    ${r}
    Should Be Equal As Integers    ${r}[natInstanceID]    1    ${r}

Rate Should Be
    [Documentation]    The flow's IP rate at bngblaster's receiver within
    ...    ten percent of the rate, waited for: a stream takes a few of
    ...    bngblaster's report intervals to settle.
    [Arguments]    ${flow}    ${bps}
    ${low} =    Evaluate    int(${bps} * 0.9)
    ${high} =    Evaluate    int(${bps} * 1.1)
    Run Keyword And Continue On Failure    Wait For Stream Flow Rate Within    ${subscribers}    ${flow}    ${low}    ${high}


Open Accounting Session
    [Documentation]    The Acct-Session-Id of the user's one session with
    ...    a Start and no Stop: what a standing rig's earlier runs left
    ...    has its Stop.
    [Arguments]    ${user}
    ${records} =    Radius Records    ${radius}
    ${open} =    Evaluate    sorted({r['id'] for r in $records if r['user'] == $user and r['status'] == 'Start'} - {r['id'] for r in $records if r['status'] == 'Stop'})
    Length Should Be    ${open}    1    ${user}'s sessions with a Start and no Stop: ${open}
    RETURN    ${open}[0]

Interim Should Count Both Ways
    [Documentation]    The session's last Interim-Update counts packets,
    ...    octets and time; with since, an interim the server received
    ...    after that instant (seconds).
    [Arguments]    ${acct}    ${since}=0
    ${records} =    Radius Records    ${radius}
    ${interims} =    Evaluate    [r for r in $records if r['id'] == $acct and r['status'] == 'Interim-Update' and r['time'] >= ${since}]
    Should Not Be Empty    ${interims}    no Interim-Update for ${acct} since ${since}
    ${last} =    Set Variable    ${interims}[-1]
    FOR    ${k}    IN    in_packets    out_packets    in_octets    out_octets    session_time
        Should Be True    ${last}[${k}] > 0    ${acct}'s last interim has ${k} 0: ${last}
    END

Stop Should Close
    [Documentation]    One Stop event for the session, User-Request, its
    ...    counters at least the last interim's (rfc2866 5.10; a
    ...    retransmission is the same event, Radius Event Count).
    [Arguments]    ${acct}
    ${records} =    Radius Records    ${radius}
    ${stops} =    Evaluate    [r for r in $records if r['id'] == $acct and r['status'] == 'Stop']
    Should Not Be Empty    ${stops}    no Stop for ${acct} yet
    ${events} =    Evaluate    len({r['event'] for r in $stops})
    Should Be Equal As Integers    ${events}    1    ${acct} has ${events} Stop events
    ${stop} =    Set Variable    ${stops}[-1]
    Should Be Equal    ${stop}[cause]    User-Request    ${acct}: ${stop}
    ${interim} =    Evaluate    [r for r in $records if r['id'] == $acct and r['status'] == 'Interim-Update'][-1]
    FOR    ${k}    IN    in_packets    out_packets    in_octets    out_octets    session_time
        Should Be True    ${stop}[${k}] >= ${interim}[${k}]    ${acct}'s Stop has ${k} below the last interim's: ${stop} after ${interim}
    END

Deploy Rig
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}
        # A box ACC-11 left without power is the rig's own state, kept
        # for ACC-12; a box with no disk is a rig to build again.
        ${held} =    Evaluate    0
        FOR    ${box}    IN    @{boxes}
            ${running} =    Box Is Running    ${box}
            ${off} =    Box Is Off    ${box}
            IF    ${running} or ${off}
                ${held} =    Evaluate    ${held} + 1
            END
        END
        IF    ${held} == 2    RETURN
    END
    # Whatever a run before left, in the order its teardown gives it
    # back: the guests and the containers first, since they hold
    # functions the reset makes again.
    Run And Return Rc And Output    ${vm} down ${work}/box-a
    Run And Return Rc And Output    ${CLAB_BIN} destroy -t ${lab-file} --cleanup
    Rig Should Succeed    down
    Host Should Succeed    mkdir -p ${work} && rm -rf ${work}/box-a ${work}/witness && mkdir -p ${work}/witness/data
    Rig Should Succeed    take
    # The release built from this checkout as release.yml builds it,
    # then its image; the witness is the same release's osvbng-cp.
    ${result} =    Run Process    ${CURDIR}/../lib/host-bundles.sh    ${bundles}    stderr=STDOUT    timeout=30min
    Should Be Equal As Integers    ${result.rc}    0    the releases did not build: ${result.stdout}
    ${result} =    Run Process    ${CURDIR}/../../deploy/image/build.sh
    ...    ${bundles}/first.bundle    ${bundles}/osvbng    ${image}    ${bundles}/test.pub    stderr=STDOUT    timeout=30min
    Should Be Equal As Integers    ${result.rc}    0    the image did not build: ${result.stdout}
    Host Should Succeed    dpkg-deb -x ${bundles}/debs/0.0.1/osvbng-cp_0.0.1_amd64.deb ${work}/witness
    Rig Should Succeed    functions
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}    fresh_cp=${False}
    Rig Should Succeed    mgmt
    ${blaster} =    Evaluate    json.load(open('${CURDIR}/config/subscribers/config.json'))    modules=json
    Rig Should Succeed    machinery    ${prefix}    ${blaster}[sessions][count]
    # Box A here, box B on node B from the same image.
    ${devices} =    Rig Should Succeed    box-a-devices
    ${result} =    Run Process    ${vm}    up    ${work}/box-a
    ...    env:OSVBNG_VM_BASE=${image}    env:OSVBNG_VM_PASSTHROUGH=${devices}
    ...    env:OSVBNG_VM_MGMT=${bridge} ${address}[a]/24    env:OSVBNG_VM_NAME=bng-a
    ...    stderr=STDOUT    timeout=10min
    Should Be Equal As Integers    ${result.rc}    0    box A did not start: ${result.stdout}
    FOR    ${file}    IN    ${image}    ${vm}    ${CURDIR}/config/box-b/answers.json    ${CURDIR}/config/cp/config.json
        Rig Should Succeed    put-b    ${file}    ${work}
    END
    ${result} =    Run Process    ${rig}    box-b    up    ${work}/box-b
    ...    env:OSVBNG_VM_BASE=${work}/osvbng.qcow2    env:OSVBNG_VM_MGMT=${bridge} ${address}[b]/24
    ...    env:OSVBNG_VM_NAME=bng-b    stderr=STDOUT    timeout=10min
    Should Be Equal As Integers    ${result.rc}    0    box B did not start: ${result.stdout}
    FOR    ${box}    IN    @{boxes}
        Wait For Box    ${box}    300
    END
    ${result} =    Run Process    ${vm}    put    ${work}/box-a
    ...    ${CURDIR}/config/box-a/answers.json    ${CURDIR}/config/cp/config.json    /root/    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}
    ${result} =    Run Process    ${rig}    box-b    put    ${work}/box-b
    ...    ${work}/answers.json    ${work}/config.json    /root/    stderr=STDOUT
    Should Be Equal As Integers    ${result.rc}    0    ${result.stdout}

Destroy Rig
    FOR    ${box}    IN    @{boxes}
        Run Keyword And Ignore Error    Capture Box Logs    ${box}
    END
    Destroy Topology    ${lab-file}
    ${keep} =    Lab Is Kept
    IF    ${keep}    RETURN
    Run And Return Rc And Output    ${vm} down ${work}/box-a
    Run And Return Rc And Output    ${rig} down
    Delete Host Bridge    ${bridge}

Rig Should Succeed
    [Arguments]    @{args}
    ${result} =    Run Process    ${rig}    @{args}    stderr=STDOUT    timeout=10min
    Should Be Equal As Integers    ${result.rc}    0    acceptance-rig.sh ${args}: ${result.stdout}
    RETURN    ${result.stdout.strip()}

Host Should Succeed
    [Arguments]    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    ${command}
    Should Be Equal As Integers    ${rc}    0    ${command}: ${out}
    RETURN    ${out}

On Box
    [Documentation]    A shell command as root in a box, over SSH: box
    ...    A's from this node's loopback, box B's from node B's.
    [Arguments]    ${box}    ${command}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    ssh    ${work}/box-a    ${command}    stderr=STDOUT
    ELSE
        ${result} =    Run Process    ${rig}    box-b    ssh    ${work}/box-b    ${command}    stderr=STDOUT
    END
    RETURN    ${result.rc}    ${result.stdout}

On Box Should Succeed
    [Arguments]    ${box}    ${command}
    ${rc}    ${out} =    On Box    ${box}    ${command}
    Should Be Equal As Integers    ${rc}    0    box ${box}: ${command}: ${out}
    RETURN    ${out.strip()}

Wait For Box
    [Arguments]    ${box}    ${seconds}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    wait    ${work}/box-a    ${seconds}    stderr=STDOUT
    ELSE
        ${result} =    Run Process    ${rig}    box-b    wait    ${work}/box-b    ${seconds}    stderr=STDOUT
    END
    Should Be Equal As Integers    ${result.rc}    0    box ${box}: ${result.stdout}

Box Is Running
    [Arguments]    ${box}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    running    ${work}/box-a
    ELSE
        ${result} =    Run Process    ${rig}    box-b    running    ${work}/box-b
    END
    RETURN    ${{ $result.rc == 0 }}

Capture Box Logs
    [Arguments]    ${box}
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${unit}    IN    osvbng-cp    osvbng-up
        ${rc}    ${out} =    On Box    ${box}    journalctl -u ${unit} -o cat --no-pager
        Create File    ${TEST_LOG_DIR}/${lab-name}-box-${box}-${unit}.log    ${out}
    END

Pair Settings
    [Documentation]    ADR 0090's flags on the control plane the
    ...    installer set up (deploy/box/pair.yml's, on a host): its
    ...    listeners on the box's management address, the other box's
    ...    CP and the witness its voters, the configuration in its
    ...    journal; the user plane dials its own CP, then the other's.
    ...    And the northbound a management station needs, as
    ...    docs/manage/gnmi.md and netconf.md tell an operator: gNMI on
    ...    every address with the certificate and the credentials file
    ...    in place of the plaintext loopback listener, NETCONF on the
    ...    management address with a host key generated on the box once
    ...    and the EMS's authorized key, the metrics on the management
    ...    address for the station's scrape.
    [Arguments]    ${box}
    ${me} =    Set Variable    ${address}[${box}]
    ${other} =    Set Variable    ${address}[${peer-of}[${box}]]
    Put On Box    ${box}    ${nms}/box.tgz
    On Box Should Succeed    ${box}
    ...    rm -rf ${northbound} && mkdir -p ${northbound} && tar -xzf /root/box.tgz -C ${northbound} && chmod 600 ${northbound}/server.key ${northbound}/users ${northbound}/cli-token && ssh-keygen -q -t ed25519 -N '' -f ${northbound}/host_key
    ${host-key} =    On Box Should Succeed    ${box}    cat ${northbound}/host_key.pub
    Create File    ${nms}/host_key-${box}.pub    ${host-key}\n
    ${pair} =    Catenate    -lease=pair -config-store=journal -replica-name=${me}
    ...    -lease-voters=${other}:9504,${witness}:9504 -lease-vote-listen=${me}:9504 -ship-listen=${me}:9503
    ...    -netconf-listen=${me}:830 -netconf-host-key=${northbound}/host_key -netconf-authorized-keys-dir=${northbound}/keys
    ...    -metrics-listen=${me}:9502
    ${gnmi} =    Catenate    -gnmi-listen=:9339 -gnmi-cert=${northbound}/server.pem -gnmi-key=${northbound}/server.key
    ...    -gnmi-users=${northbound}/users
    On Box Should Succeed    ${box}
    ...    sed -i -e 's|-listen=127.0.0.1:9500|-listen=${me}:9500|' -e 's|-cpri-listen=127.0.0.1:9501|-cpri-listen=${me}:9501|' -e 's|-gnmi-listen=127.0.0.1:9339 -gnmi-insecure-loopback|${gnmi}|' -e 's|^\\(OSVBNG_CP_ARGS=".*\\)"$|\\1 ${pair}"|' /etc/osvbng/cp.env
    On Box Should Succeed    ${box}
    ...    sed -i -e 's|^OSVBNG_CP=.*|OSVBNG_CP=${me}:9500,${other}:9500|' -e 's|^OSVBNG_CPRI=.*|OSVBNG_CPRI=${me}:9501,${other}:9501|' /etc/osvbng/up.env
    ${env} =    On Box Should Succeed    ${box}    cat /etc/osvbng/cp.env /etc/osvbng/up.env
    Should Contain    ${env}    -lease=pair
    Should Contain    ${env}    -listen=${me}:9500
    Should Contain    ${env}    -gnmi-listen=:9339 -gnmi-cert=
    Should Not Contain    ${env}    -gnmi-insecure-loopback
    Should Contain    ${env}    OSVBNG_CP=${me}:9500,${other}:9500

Northbound Material
    [Documentation]    What the operator makes once for the pair, on the
    ...    station (throwaway, under the rig's work directory): a CA and
    ...    the CPs' certificate for both management addresses and the
    ...    loopback the box's CLI dials (lib/lab-certs.sh), the
    ...    credentials file with the station's password user and the
    ...    CLI's token, and the EMS's SSH key. box.tgz is the part a box
    ...    holds; the CA's key and the EMS's stay on the station. Each
    ...    box's host key is made on the box (Pair Settings).
    Host Should Succeed    rm -rf ${nms} && mkdir -p ${nms}/box/keys
    Host Should Succeed    ${CURDIR}/../lib/lab-certs.sh ${nms}/tls ${address}[a] ${address}[b] 127.0.0.1
    Host Should Succeed    ssh-keygen -q -t ed25519 -N '' -f ${nms}/ems_key
    Host Should Succeed    cp ${nms}/tls/ca.pem ${nms}/tls/server.pem ${nms}/tls/server.key ${nms}/box/ && cp ${nms}/ems_key.pub ${nms}/box/keys/${ems-user}
    Create File    ${nms}/box/users    ${nms-user}:${nms-password}\ntoken:cli-token-value:cli\n
    Create File    ${nms}/box/cli-token    cli-token-value\n
    Host Should Succeed    tar -czf ${nms}/box.tgz -C ${nms}/box .

Put On Box
    [Documentation]    A file of node A into the box's /root: box B's by
    ...    way of node B's work directory.
    [Arguments]    ${box}    ${file}
    IF    '${box}' == 'a'
        ${result} =    Run Process    ${vm}    put    ${work}/box-a    ${file}    /root/    stderr=STDOUT
    ELSE
        Rig Should Succeed    put-b    ${file}    ${work}
        ${name} =    Evaluate    os.path.basename($file)    modules=os
        ${result} =    Run Process    ${rig}    box-b    put    ${work}/box-b    ${work}/${name}    /root/    stderr=STDOUT
    END
    Should Be Equal As Integers    ${result.rc}    0    box ${box}: ${result.stdout}

Box Units Should Be Active
    [Arguments]    ${box}
    ${out} =    On Box Should Succeed    ${box}    systemctl is-active osvbng-cp osvbng-up redis-server
    Should Be Equal    ${out.split()}    ${{ ['active', 'active', 'active'] }}    box ${box}: ${out}
    On Box Should Succeed    ${box}    pgrep -x vpp_main

VPP Should Hold Ports Up
    [Arguments]    ${box}
    ${hardware} =    On Box Should Succeed    ${box}    vppctl -s /run/vpp/cli.sock show hardware-interfaces
    Should Match Regexp    ${hardware}    access0\\s+\\d+\\s+up\\s    box ${box}: ${hardware}
    Should Match Regexp    ${hardware}    core0\\s+\\d+\\s+up\\s    box ${box}: ${hardware}

Box Metrics
    [Documentation]    One scrape of the box's CP from the station, over
    ...    L4, as its Prometheus would (Pair Settings puts the listener
    ...    on the management address).
    [Arguments]    ${box}
    ${out} =    Host Should Succeed    curl -fsS --max-time 5 http://${address}[${box}]:9502/metrics
    RETURN    ${out}

Station gnmic
    [Documentation]    gnmic on the station against the box's gNMI
    ...    listener over L4: TLS verified against the pair's CA, the
    ...    station's password user. Returns what it printed; fails when
    ...    the CP refuses.
    [Arguments]    ${box}    @{args}
    ${result} =    Run Process    docker    run    --rm    --network    host    -v    ${nms}/tls/ca.pem:/ca.pem:ro
    ...    ghcr.io/openconfig/gnmic:0.49.0    --timeout    10s    -a    ${address}[${box}]:9339
    ...    --tls-ca    /ca.pem    --tls-server-name    osvbng-cp    -u    ${nms-user}    -p    ${nms-password}
    ...    -e    json_ietf    @{args}
    Should Be Equal As Integers    ${result.rc}    0    gnmic ${args} on box ${box}: ${result.stdout} ${result.stderr}
    RETURN    ${result.stdout}

Description Over gNMI
    [Documentation]    The running configuration's system description as
    ...    a gNMI Get of type CONFIG from the station reads it.
    ${out} =    Station gnmic    ${LEADER}    get    --type    config    --path    ${description}
    ${value} =    Evaluate    list(json.loads($out)[0]['updates'][0]['values'].values())[0]    modules=json
    RETURN    ${value}

Remove The Description
    [Documentation]    ACC-10's teardown: the leaf gone whatever the case
    ...    reached, so a later case and a rerun find the configuration
    ...    ACC-2 committed; the EMS's session closed.
    Run Keyword And Ignore Error    Station gnmic    ${LEADER}    set    --delete    ${description}
    Netconf Close All

Roles From The Metrics
    [Documentation]    Exactly one CP reports itself the leader (the
    ...    sample line, not the metric's HELP text). The box ACC-11
    ...    powered off is not asked and leads nothing.
    ${a} =    Run Keyword If    '${LOST}' != 'a'    Box Metrics    a
    ${b} =    Run Keyword If    '${LOST}' != 'b'    Box Metrics    b
    ${a} =    Set Variable If    $a is None    ${EMPTY}    ${a}
    ${b} =    Set Variable If    $b is None    ${EMPTY}    ${b}
    ${la} =    Evaluate    'osvbng_cp_leader 1' in $a.splitlines()
    ${lb} =    Evaluate    'osvbng_cp_leader 1' in $b.splitlines()
    Should Be True    ${la} != ${lb}    box A leads ${la}, box B leads ${lb}
    IF    ${la}
        Set Suite Variable    ${LEADER}    a
        Set Suite Variable    ${FOLLOWER}    b
    ELSE
        Set Suite Variable    ${LEADER}    b
        Set Suite Variable    ${FOLLOWER}    a
    END

Votes Should Be
    [Documentation]    The grants of the CP's last lease round (ADR
    ...    0090 point 8): three is the witness's vote with both CPs'.
    [Arguments]    ${box}    ${n}
    ${metrics} =    Box Metrics    ${box}
    ${lines} =    Evaluate    $metrics.splitlines()
    List Should Contain Value    ${lines}    osvbng_cp_lease_votes ${n}    box ${box}'s last round

State On Leader
    [Arguments]    ${path}
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show "${path}"
    RETURN    ${out}

Follower Lag Should Be Zero
    ${lag} =    State On Leader    /system/state/replica/followers/follower[name=${address}[${FOLLOWER}]]/state/lag
    Should Be Equal    ${lag}    0

User Plane Should Be Converged
    [Documentation]    Associated with the leader, and what it applied is
    ...    what its mirror holds (UPS-15).
    [Arguments]    ${up}
    ${associated} =    State On Leader    /user-planes/user-plane[name=${up}]/state/associated
    Should Be Equal    ${associated}    true
    ${applied} =    State On Leader    /user-planes/user-plane[name=${up}]/state/applied-generation
    ${mirror} =    State On Leader    /user-planes/user-plane[name=${up}]/state/mirror-generation
    Should Be Equal    ${applied}    ${mirror}    ${up}: applied ${applied}, mirror holds ${mirror}

Member State Should Be
    [Arguments]    ${up}    ${expected}
    ${state} =    State On Leader
    ...    /access/resilience-groups/resilience-group[name=srg-1]/members/member[user-plane=${up}]/state/operational-state
    Should Be Equal    ${state}    ${expected}    ${up} is ${state}

Session Of Type
    [Documentation]    The id of bngblaster's session of one access type
    ...    (ipoe, pppoe): the configuration has one of each, and which
    ...    id each gets is bngblaster's.
    [Arguments]    ${type}
    FOR    ${id}    IN RANGE    1    3
        ${t} =    Session Info Field    ${subscribers}    ${id}    type
        IF    '${t}' == '${type}'    RETURN    ${id}
    END
    Fail    no ${type} session in bngblaster

RADIUS Should Accept And Reject None
    [Documentation]    The leader's counters for the rig's one RADIUS
    ...    server (`osvbng show radius`): Accepts given, none refused.
    ...    The AAA policies have no fallback, so a subscriber online on
    ...    them was accepted by this server.
    Roles From The Metrics
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show radius
    ${rows} =    Evaluate    (lambda ls: [dict(zip(re.split(r' {2,}', ls[0].strip()), re.split(r' {2,}', l.strip()))) for l in ls[1:] if l.strip()])($out.splitlines())    modules=re
    Length Should Be    ${rows}    1    ${out}
    Should Be True    int($rows[0]['counters/access-accepts']) > 0    ${out}
    # The view prints a counter that is zero as -.
    Should Be Equal    ${rows}[0][counters/access-rejects]    -    ${out}

Prefix Should Be Within
    [Documentation]    bngblaster's address or prefix is of the length
    ...    and inside the pool's prefix.
    [Arguments]    ${prefix}    ${length}    ${pool}
    ${net} =    Evaluate    ipaddress.ip_network($prefix, strict=False)    modules=ipaddress
    ${ok} =    Evaluate    $net.prefixlen == int($length) and $net.subnet_of(ipaddress.ip_network($pool))    modules=ipaddress
    Should Be True    ${ok}    ${prefix} is not a /${length} of ${pool}

Subscriber On The Leader Should Be
    [Documentation]    The leader's `osvbng show subscribers` holds the
    ...    subscriber on its circuit, established, with bngblaster's
    ...    address, forwarded by the member named: box A's, the
    ...    group's active, until a case moves the group.
    [Arguments]    ${circuit}    ${username}    ${ipv4}    ${member}=up-a
    # The leader as the metrics name it now: a case run alone has no
    # ACC-2 before it to have set it.
    Roles From The Metrics
    ${out} =    On Box Should Succeed    ${LEADER}    ${cli} show subscribers
    ${rows} =    Evaluate    (lambda ls: [dict(zip(re.split(r' {2,}', ls[0].strip()), re.split(r' {2,}', l.strip()))) for l in ls[1:] if l.strip()])($out.splitlines())    modules=re
    ${mine} =    Evaluate    [r for r in $rows if r.get('circuit', '').startswith($circuit)]
    Length Should Be    ${mine}    1    the subscribers on ${circuit}: ${out}
    ${row} =    Set Variable    ${mine}[0]
    Should Be Equal    ${row}[status]    ESTABLISHED    ${out}
    Should Be Equal    ${row}[username]    ${username}    ${out}
    Should Be Equal    ${row}[ipv4-address]    ${ipv4}    ${out}
    Should Be Equal    ${row}[forwarding-member]    ${member}    ${out}
    Should Be Equal    ${row}[resilience-group]    srg-1    ${out}

Session Flows Should Move
    [Documentation]    Each named session-traffic counter of the session
    ...    grows over two seconds: forwarding now, both ways.
    [Arguments]    ${id}    @{fields}
    ${before} =    Session Traffic    ${subscribers}    ${id}
    Sleep    2s    the two seconds the session's counts must grow over
    ${after} =    Session Traffic    ${subscribers}    ${id}
    ${still} =    Evaluate    [f for f in $fields if $after.get(f, 0) <= $before.get(f, 0)]
    Should Be Empty    ${still}    session ${id}: nothing on ${still}: ${after}

Box Should Route
    [Documentation]    The prefix in VPP's FIB on the box, learned from
    ...    the core over BGP and mirrored from the dataplane's FRR.
    [Arguments]    ${box}    ${prefix}
    ${fib} =    On Box Should Succeed    ${box}    vppctl -s /run/vpp/cli.sock show ip${{ '6' if ':' in $prefix else '' }} fib ${prefix}
    Should Contain    ${fib}    ${prefix}    box ${box}: ${fib}
