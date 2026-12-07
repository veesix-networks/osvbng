# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
VRF route leaking through the VPN RIB (ADR 0058; research/vrf-leaking.md
LEAK-1 to LEAK-12; rfc4364 4.3.1, 4.3.5, 4.3.6) on tests/25's two-UP
group: both members are provider edges with LDP over the P and iBGP to
the core PE, which reflects between the members and the P. Two
subscriber VRFs: customer-a exports its pools to the core with RD and
RT 65000:100 as in tests/25 and leaks with the default instance both
ways (the default instance imports 65000:100 and exports its own routes
with RD and RT 65000:1, which customer-a imports) and with customer-b
both ways (each imports the other's target); customer-b imports nothing
of the default instance, so it has no internet and the internet has no
customer-b (the closed group and the asymmetric topology of rfc4364
4.3.5). The leak is bgpd's explicit form on every instance, the same
three leaves ADR 0057 point 1 gave the VRF (ADR 0058 point 1). The
internet is the PE's default instance, where the blaster's network side
sits; the PE advertises a default route in unicast, and each member's
own default route (a per-UP static, redistributed) is what its VRF
leaves by (LEAK-12). What the mirror proves: a leaked pool reaches the
importing table as a kernel route via the VRF device, which osvbng-vpp's
patch 0005 turns into a lookup in the VRF's VPP table of that family
(LEAK-8), and the default instance's export carries implicit null, so
nothing labelled is ever addressed to the default table (LEAK-10). The
pools ride the group as their SrgPrefix, so the PE's unicast best path
follows the active member across a switchover both ways while each
member's VRF keeps its own default (LEAK-11, LEAK-12). The IPv6
loopbacks and links ride OSPFv3 as in tests/25 (ADR 0059), so the
leaked pools a backup member holds through the active resolve over the
P's link-local address, never a static.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot

Suite Setup         Deploy Leaking Lab
Suite Teardown      Destroy Leaking Lab

*** Variables ***
${lab-name}         osvbng-vrf-leaking
${lab-file}         ${CURDIR}/31-vrf-leaking.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${p1}               clab-${lab-name}-p1
${pe}               clab-${lab-name}-pe
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${sessions-a}       3
${sessions-b}       3
${vrf-a}            customer-a
${vrf-b}            customer-b
${rd-a}             65000:100
${rd-default}       65000:1
${pool-a}           192.168.123.0/24
${pool-a6}          2001:db8:a:2::/64
${pd-a}             2001:db8:a00::/40
@{pools-a}          ${pool-a}    ${pool-a6}    ${pd-a}
@{pools-a6}         ${pool-a6}    ${pd-a}
${pool-b}           192.168.124.0/24
${pool-b6}          2001:db8:b:2::/64
${pd-b}             2001:db8:b00::/40
@{pools-b}          ${pool-b}    ${pool-b6}    ${pd-b}
${default4}         0.0.0.0/0
${default6}         ::/0
@{defaults}         ${default4}    ${default6}
# IPv4, IPv6 and IPv6PD, each both ways (bngblaster session-traffic),
# for customer-a's sessions alone: customer-b's reach no network side.
${flows}            6
# The two raw streams of each customer-b session toward a customer-a
# session (the first IPv4 and the first IPv6 address of customer-a's
# pools, which the IPAM hands out first).
${b-to-a-streams}   2
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${lo-p1}            10.254.0.3
${lo-pe}            10.254.0.100
${lo6-up1}          2001:db8:fe::1
${lo6-up2}          2001:db8:fe::2
${lo6-pe}           2001:db8:fe::100
${blaster-net6}     2001:db8:ffff::/64
${p-link-up1}       10.100.1.2
${p-link-up2}       10.100.2.2
${p-link6-up1}      2001:db8:ffff:1::2
${p-link6-up2}      2001:db8:ffff:2::2
${up1-link}         10.100.1.1
${up2-link}         10.100.2.1
${pe-uplink}        10.100.3.1
${blaster-net}      10.100.0.0/24
${lookup4-node}     lookup-ip4-dst
${lookup6-node}     lookup-ip6-dst
${demux-node}       linux-cp-mpls-vrf-demux

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    [Documentation]    ADR 0058 points 1 and 2: the route targets on
    ...    the default instance's unicast families, with the RD since it
    ...    exports, and the two VRFs importing each other's and the
    ...    default instance's targets commit in one Set beside the LDP
    ...    and VPN configuration of tests/25.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

# --- The core ---

OSPF Adjacencies Form Across The Core
    Wait For OSPF Full Neighbors On Core    ${p1}    3
    Wait For OSPF Full Neighbors On Core    ${pe}    1
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    UP RIB Should Have    ${up}    ${lo-pe}/32    ospf
        Wait Until Keyword Succeeds    30s    1s
        ...    UP RIB Should Have    ${up}    ${blaster-net}    ospf
    END

OSPFv3 Adjacencies Form Across The Core
    [Documentation]    OSPF6-3, OSPF6-15 (rfc5340 2.5, 4.8.2; ADR 0059
    ...    point 7): the P sees both members and the PE Full on OSPFv3,
    ...    and each member holds the PE's /128 loopback, the other
    ...    member's and the blaster's IPv6 network as OSPFv3 routes via
    ...    the P's link-local address on its uplink; the leaked
    ...    prefixes a backup holds through the active resolve to that
    ...    address.
    Wait For OSPFv3 Full Neighbors On Core    ${p1}    3
    Wait For OSPFv3 Full Neighbors On Core    ${pe}    1
    ${p-ll-up1} =    Core Link Local Address    ${p1}    eth1
    ${p-ll-up2} =    Core Link Local Address    ${p1}    eth2
    ${p-ll-pe} =    Core Link Local Address    ${p1}    eth3
    Set Suite Variable    ${p-ll-up1}
    Set Suite Variable    ${p-ll-up2}
    Set Suite Variable    ${p-ll-pe}
    FOR    ${up}    ${nh}    ${other}    IN    ${up1}    ${p-ll-up1}    ${lo6-up2}    ${up2}    ${p-ll-up2}    ${lo6-up1}
        FOR    ${prefix}    IN    ${lo6-pe}/128    ${other}/128    ${blaster-net6}
            Wait Until Keyword Succeeds    30s    1s
            ...    UP RIB Should Have    ${up}    ${prefix}    ospf6
            UP RIB Next Hop Should Be    ${up}    ${prefix}    ${nh}
        END
    END

LDP Sessions Are Operational On Both Members
    Wait For UP LDP Neighbor Operational    ${up1}    ${lo-p1}
    Wait For UP LDP Neighbor Operational    ${up2}    ${lo-p1}
    Wait For Core LDP Operational Neighbors    ${p1}    3
    Wait For Core LDP Operational Neighbors    ${pe}    1

The Unicast And VPN Families Are Established From Both Members And The P
    [Documentation]    The PE reflects the unicast and VPN families to
    ...    the members and the P (rfc4760 8): the leaked pool reaches the
    ...    PE in unicast, the PE's default route reaches the members, the
    ...    P holds the unlabelled path's routes, and each member sees the
    ...    other's VPN exports.
    FOR    ${peer}    IN    ${lo-up1}    ${lo-up2}    ${lo-p1}
        Wait For Core BGP Peer Established    ${pe}    ${peer}
    END
    FOR    ${family}    IN    ipv4    ipv6
        Wait For Core VPN Peer Established    ${pe}    ${lo-up1}    family=${family}
        Wait For Core VPN Peer Established    ${pe}    ${lo-up2}    family=${family}
    END

# --- The leak ---

The Pools Of customer-a Leak Into The Active Member's Default Instance Via The VRF Device
    [Documentation]    LEAK-1, LEAK-3, LEAK-8 (rfc4364 4.3.1, 4.3.6):
    ...    the default instance imports customer-a's export target, so
    ...    each of the VRF's three pools lands in the active member's
    ...    default-instance RIB as a BGP route whose output device is the
    ...    VRF device, the shape bgpd installs for a leaked network route
    ...    (the kernel's double lookup), in both families.
    [Teardown]    Run Keyword If Test Failed    Dump Leak State
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Are Local On    ${up1}    ${pools-a}    ${EMPTY}    ${vrf-a}

VPP Holds The Leaked Pools As Lookups Into The VRF's Tables
    [Documentation]    LEAK-8 (ADR 0058 point 5): linux-cp with osvbng-vpp's
    ...    patch 0005 mirrors a kernel route via a VRF device as a path
    ...    that looks the packet up in the VRF's VPP table of the route's
    ...    own family, where the sessions' host routes are; a packet in
    ...    the default table for a subscriber of customer-a reaches its
    ...    session by that second lookup.
    Wait Until Keyword Succeeds    30s    2s
    ...    Leaked Prefixes Are Lookups On    ${up1}    ${pools-a}    ${EMPTY}    ${vrf-a}

The Backup Member's Default Instance Reaches The Pools Through The Active
    [Documentation]    LEAK-11 (TR-459 4.4.7; ADR 0038 point 6): with
    ...    advertise-when-backup off the backup member's VRF exports
    ...    nothing, so its default instance holds no leak of its own and
    ...    imports the active member's VPN export through the reflector:
    ...    each pool is a labelled route toward the P, popped by the
    ...    active's demux into the VRF where the sessions are active.
    [Teardown]    Run Keyword If Test Failed    Dump Leak State
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Come Through The Active On    ${up2}    ${pools-a}    ${EMPTY}    ${p-link-up2}    ${p-ll-up2}

The Default Instance's Routes Leak Into customer-a Via The Core Interface
    [Documentation]    LEAK-9 (ADR 0058 point 3): customer-a imports the
    ...    default instance's export target, so the member's own default
    ...    routes (per-UP statics, redistributed into the default
    ...    instance's BGP) land in the VRF with their own next hop, the
    ...    member's P link on the core interface, a paired interface the
    ...    mirror resolves as it resolves any route; VPP's VRF table
    ...    holds them.
    [Teardown]    Run Keyword If Test Failed    Dump Leak State
    FOR    ${up}    ${nh4}    ${nh6}    IN    ${up1}    ${p-link-up1}    ${p-link6-up1}    ${up2}    ${p-link-up2}    ${p-link6-up2}
        Wait Until Keyword Succeeds    60s    1s
        ...    UP RIB Should Have    ${up}    ${default4}    bgp    ${vrf-a}
        UP RIB Next Hop Should Be    ${up}    ${default4}    ${nh4}    ${vrf-a}
        Wait Until Keyword Succeeds    60s    1s
        ...    UP RIB Should Have    ${up}    ${default6}    bgp    ${vrf-a}
        UP RIB Next Hop Should Be    ${up}    ${default6}    ${nh6}    ${vrf-a}
        UP FIB Should Contain    ${up}    ${default4}    ${vrf-a}
        UP FIB Should Contain    ${up}    ${default6}    ${vrf-a}
    END

Each Member's VRF Leaves By Its Own Default
    [Documentation]    LEAK-12: through the reflector each member's
    ...    customer-a also receives the other member's export of the
    ...    default route (RT 65000:1); the leaked copy of the member's own
    ...    redistributed static carries weight 32768 and a local origin,
    ...    so the best path is the member's own, its next hop the member's
    ...    own P link, never the other member's loopback over the LSP.
    FOR    ${up}    ${nh}    IN    ${up1}    ${p-link-up1}    ${up2}    ${p-link-up2}
        ${paths} =    UP BGP Paths    ${up}    ${default4}    ${vrf-a}
        ${n} =    Get Length    ${paths}
        Should Be True    ${n} >= 2    ${up}'s customer-a holds ${n} paths for the default route, the other member's missing: ${paths}
        ${best} =    Evaluate    next((p for p in $paths if p["best"]), {})
        Should Be Equal    ${best.get("nexthop", "")}    ${nh}    ${up}'s customer-a leaves by ${best}, not its own default: ${paths}
    END

customer-a And customer-b Leak Into Each Other
    [Documentation]    LEAK-3 (rfc4364 4.3.6): each VRF imports the
    ...    other's export target, so each holds the other's pools in both
    ...    families as routes via the other's VRF device, and VPP looks
    ...    them up in the other's table.
    ...    On the active member each is a local leak via the other's
    ...    device; on the backup, whose VRFs export nothing, each is the
    ...    active's VPN export through the reflector (LEAK-11).
    [Teardown]    Run Keyword If Test Failed    Dump Leak State
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Are Local On    ${up1}    ${pools-b}    ${vrf-a}    ${vrf-b}
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Are Local On    ${up1}    ${pools-a}    ${vrf-b}    ${vrf-a}
    Leaked Prefixes Are Lookups On    ${up1}    ${pools-b}    ${vrf-a}    ${vrf-b}
    Leaked Prefixes Are Lookups On    ${up1}    ${pools-a}    ${vrf-b}    ${vrf-a}
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Come Through The Active On    ${up2}    ${pools-b}    ${vrf-a}    ${p-link-up2}    ${p-ll-up2}
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Come Through The Active On    ${up2}    ${pools-a}    ${vrf-b}    ${p-link-up2}    ${p-ll-up2}

The Default Instance Holds Nothing Of customer-b And customer-b No Default Route
    [Documentation]    LEAK-4, LEAK-5 (rfc4364 4.3.5): customer-b's
    ...    export target is imported by customer-a alone and customer-b
    ...    imports nothing of the default instance, so the default
    ...    instance of each member and the PE's unicast table hold no
    ...    pool of customer-b, and customer-b holds no default route;
    ...    an imported route is never re-exported, so customer-a's
    ...    default route does not reach customer-b through customer-a.
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${prefix}    IN    @{pools-b}
            UP RIB Should Not Have    ${up}    ${prefix}
            UP FIB Should Not Contain    ${up}    ${prefix}
            Core Prefix Should Be Absent    ${pe}    ${prefix}
            Core Route Should Be Absent    ${pe}    ${prefix}
        END
        FOR    ${prefix}    IN    @{defaults}
            UP RIB Should Not Have    ${up}    ${prefix}    ${vrf-b}
            VPP Table Drops    ${up}    ${prefix}    ${vrf-b}
        END
    END

The PE Sees The Default Instance's Export As Implicit Null
    [Documentation]    LEAK-10 (ADR 0058 point 4): the default instance
    ...    exports without a label line, so its routes reach the VPN
    ...    peers under RD 65000:1 with label 3, implicit null, and the
    ...    member's kernel installs no label route via its loopback
    ...    device: whatever a remote VRF importing this target sends
    ...    arrives in the member's default table as plain IP.
    Wait Until Keyword Succeeds    60s    1s
    ...    Core VPN Path Count Should Be    ${pe}    ${rd-default}    ${default4}    2
    # A path is never best before the PE resolves its next hop over
    # the core (tests/25's first VPN case, nightly of 2026-12-04).
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd-default}    ${default4}    ${lo-up1}    100
    ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd-default}    ${default4}    ${lo-up1}    100
    Should Be Equal As Integers    ${best}[label]    3    the default instance's export carries label ${best}[label], not implicit null
    FOR    ${up}    IN    ${up1}    ${up2}
        ${labels} =    Netns Exec Should Succeed    ${up}    ip -f mpls route
        Should Not Contain    ${labels}    dev lo    ${up}'s kernel holds a label route via its loopback: ${labels}
    END

The PE Routes Pool A To The Active Member With The Active Policy
    [Documentation]    LEAK-11 (TR-459 4.4.7, R-135; rfc4760 3): the leaked
    ...    copy of the pool's network line carries the group policy's
    ...    local preference, 200 on the active member, and the backup
    ...    advertises nothing: its VRF exports no network line while
    ...    backup, and the core-unicast-out policy (match-source-network-
    ...    instance default, ADR 0058 amendment) keeps it from
    ...    re-advertising what the reflector handed it of the active's
    ...    export. The PE's one unicast path for every pool of customer-a
    ...    is up1's, routed toward the P; the P, a reflector client,
    ...    routes it toward up1's link: the unlabelled downstream.
    FOR    ${prefix}    IN    @{pools-a}
        Wait Until Keyword Succeeds    60s    1s
        ...    Core Path Count Should Be    ${pe}    ${prefix}    1
        Core Path From Should Have Local Preference    ${pe}    ${prefix}    ${lo-up1}    200
        Core Best Path Should Be From    ${pe}    ${prefix}    ${lo-up1}
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${pe}    ${pool-a}    ${pe-uplink}    bgp
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${pe}    ${pool-a6}    ${p-ll-pe}    bgp
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${p1}    ${pool-a}    ${up1-link}    bgp

The Rendered Configuration Is What FRR Runs
    [Documentation]    ADR 0038 point 6 with the leak's lines on every
    ...    instance in bgpd's spelling, the default instance's without
    ...    the label line: frr-reload's test against the running
    ...    configuration is empty on both members.
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

# --- Subscribers ---

Subscribers Come Online In Both VRFs Through up1
    [Documentation]    Dual stack in both VRFs: three sessions in
    ...    customer-a (VLANs 200 to 202) and three in customer-b (203 to
    ...    205), each with its IPv4 address, IA_NA and IA_PD from its
    ...    VRF's pools, programmed on both members.
    Start BNG Blaster In Background    ${subscribers}
    ${all} =    Evaluate    ${sessions-a} + ${sessions-b}
    Wait For Sessions Established    ${subscribers}    ${all}
    Wait For Sessions In VPP    ${up1}    ${sessions-a}    prefix=192.168.123    vrf=${vrf-a}
    Wait For Sessions In VPP    ${up1}    ${sessions-b}    prefix=192.168.124    vrf=${vrf-b}
    Wait For IPv6 Sessions In VPP    ${up1}    ${sessions-a}    prefix=2001:db8:a:2
    Wait For IPv6 Sessions In VPP    ${up1}    ${sessions-b}    prefix=2001:db8:b:2
    Sessions In VPP Should Be    ${up2}    ${sessions-a}    192.168.123    ${vrf-a}
    Sessions In VPP Should Be    ${up2}    ${sessions-b}    192.168.124    ${vrf-b}
    IPv6 Sessions In VPP Should Be    ${up2}    ${sessions-a}    2001:db8:a:2
    IPv6 Sessions In VPP Should Be    ${up2}    ${sessions-b}    2001:db8:b:2

Traffic Flows Both Ways In Both Families Between customer-a And The Internet
    [Documentation]    bngblaster verifies every flow of customer-a's
    ...    sessions from the access side to its network side in the PE's
    ...    default instance and back, IPv4, IPv6 and IPv6PD: upstream by
    ...    the leaked default route out of the VRF, downstream from the
    ...    default table through the lookup into the VRF's table and the
    ...    session (LEAK-8, LEAK-9).
    Wait For Traffic Flowing    ${subscribers}    ${sessions-a}    flows=${flows}

customer-b's Sessions Reach No Network Side
    [Documentation]    LEAK-4, LEAK-5: customer-b has no default route and
    ...    the internet no route to its pools, so after customer-a's
    ...    flows verified, no flow of customer-b's sessions ever does.
    ${verified} =    BNG Blaster Counter    ${subscribers}    session-traffic-flows-verified
    ${expected} =    Evaluate    ${sessions-a} * ${flows}
    Should Be Equal As Integers    ${verified}    ${expected}    ${verified} session-traffic flows verified, want customer-a's ${expected} alone

A customer-b Subscriber Reaches A customer-a Subscriber Across The VRFs
    [Documentation]    LEAK-3, LEAK-8: a stream from each customer-b
    ...    session to the first IPv4 and the first IPv6 address of
    ...    customer-a's pools leaves customer-b's table by the leaked
    ...    route into customer-a's table and lands on the customer-a
    ...    session holding that address: the packet leaves up1's access
    ...    port with customer-b's source and customer-a's destination,
    ...    in both families. The blaster sends the streams but cannot
    ...    verify them: its receive side accepts a raw stream on its own
    ...    session's MAC alone (bbl_stream_rx, measured at source), so a
    ...    capture on the access port is the proof.
    ${stats} =    BNG Blaster Stream Stats    ${subscribers}
    ${expected} =    Evaluate    ${sessions-b} * ${b-to-a-streams}
    Should Be Equal As Integers    ${stats}[total-flows]    ${expected}    the blaster runs ${stats}[total-flows] raw streams, want ${expected}: ${stats}
    ${out} =    Netns Exec Should Succeed    ${up1}    timeout 20 tcpdump -i eth1 -Q out -c 300 -nn -e 2>/dev/null
    ${v4} =    Get Lines Matching Regexp    ${out}    192\\.168\\.124\\.\\d+\\.\\d+ > 192\\.168\\.123\\.\\d+\\.\\d+    partial_match=True
    ${v6} =    Get Lines Matching Regexp    ${out}    2001:db8:b:2:[0-9a-f:]+\\.\\d+ > 2001:db8:a:2:[0-9a-f:]+\\.\\d+    partial_match=True
    Should Not Be Empty    ${v4}    no IPv4 packet from customer-b reached a customer-a session on up1's access port: ${out}
    Should Not Be Empty    ${v6}    no IPv6 packet from customer-b reached a customer-a session on up1's access port: ${out}
    Log    cross-VRF packets on up1's access port: ${v4.splitlines()[0]}; ${v6.splitlines()[0]}    console=yes

The Lookup Node's Cost Is Read Beside The Demux's
    [Documentation]    Rule 4 and ADR 0058 point 5: the leak's second
    ...    lookup is VPP's own lookup DPO, one graph node per packet into
    ...    the VRF's table; its Clocks/Packet is read from show runtime
    ...    beside the demux of ADR 0057 and recorded in design/routing.md.
    ...    The blaster's rates keep the vectors small, so the numbers are
    ...    a frame's fixed cost per node, comparable among themselves.
    ${c4}    ${v4}    ${k4} =    VPP Node Runtime    ${up1}    ${lookup4-node}
    ${c6}    ${v6}    ${k6} =    VPP Node Runtime    ${up1}    ${lookup6-node}
    Should Be True    ${v4} > 0 and ${v6} > 0    the lookup nodes did not run for both families on up1 (${v4}, ${v6})
    ${cd}    ${vd}    ${kd} =    VPP Node Runtime    ${up1}    ${demux-node}
    Log    Clocks/Packet on up1: ${lookup4-node} ${k4} (${v4} vectors), ${lookup6-node} ${k6} (${v6}), ${demux-node} ${kd} (${vd})    console=yes

# --- Switchover to up2 and back ---

The PE Follows The Switchover To up2
    [Documentation]    LEAK-11 (TR-459 4.4.7; ADR 0038 point 6 in the
    ...    leaked copy): the in-place network flip changes the local
    ...    preference of the pool in the VRF, in the VPN RIB and in the
    ...    leaked copy the default instance advertises at once, so the
    ...    PE's unicast and VPN best paths move to up2, the unlabelled
    ...    downstream lands on up2's default table and its lookup into
    ...    the VRF, and the sessions never renegotiate; each member's
    ...    VRF keeps its own default route.
    ${tx0} =    IPoE Sessions TX Packets    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    FOR    ${prefix}    IN    @{pools-a}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${pe}    ${prefix}    ${lo-up2}
        Core Path From Should Have Local Preference    ${pe}    ${prefix}    ${lo-up2}    200
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path Count Should Be    ${pe}    ${prefix}    1
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd-a}    ${prefix}    ${lo-up2}    200
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${p1}    ${pool-a}    ${up2-link}    bgp
    # The leak moves with the network line: local on up2 now, the
    # active's export through the reflector on up1.
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Are Local On    ${up2}    ${pools-a}    ${EMPTY}    ${vrf-a}
    Leaked Prefixes Are Lookups On    ${up2}    ${pools-a}    ${EMPTY}    ${vrf-a}
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Come Through The Active On    ${up1}    ${pools-a}    ${EMPTY}    ${p-link-up1}    ${p-ll-up1}
    Wait Until Keyword Succeeds    30s    1s
    ...    IPoE Sessions TX Packets Exceed    ${up2}    ${tx0}
    Verify No Session Flaps    ${subscribers}
    Wait For Traffic Flowing    ${subscribers}    ${sessions-a}    flows=${flows}
    UP RIB Next Hop Should Be    ${up1}    ${default4}    ${p-link-up1}    ${vrf-a}
    UP RIB Next Hop Should Be    ${up2}    ${default4}    ${p-link-up2}    ${vrf-a}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

And Back To up1
    ${tx0} =    IPoE Sessions TX Packets    ${up1}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    FOR    ${prefix}    IN    @{pools-a}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Best Path Should Be From    ${pe}    ${prefix}    ${lo-up1}
        Core Path From Should Have Local Preference    ${pe}    ${prefix}    ${lo-up1}    200
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path Count Should Be    ${pe}    ${prefix}    1
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd-a}    ${prefix}    ${lo-up1}    200
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${p1}    ${pool-a}    ${up1-link}    bgp
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Are Local On    ${up1}    ${pools-a}    ${EMPTY}    ${vrf-a}
    Leaked Prefixes Are Lookups On    ${up1}    ${pools-a}    ${EMPTY}    ${vrf-a}
    Wait Until Keyword Succeeds    60s    2s
    ...    Leaked Prefixes Come Through The Active On    ${up2}    ${pools-a}    ${EMPTY}    ${p-link-up2}    ${p-ll-up2}
    Wait Until Keyword Succeeds    30s    1s
    ...    IPoE Sessions TX Packets Exceed    ${up1}    ${tx0}
    Verify No Session Flaps    ${subscribers}
    Wait For Traffic Flowing    ${subscribers}    ${sessions-a}    flows=${flows}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

*** Keywords ***
Leaked Prefixes Are Local On
    [Documentation]    Each prefix is a BGP route in the member's table
    ...    (the default one, or the VRF named) whose output device is the
    ...    source VRF's device: the leak of a network line this member
    ...    advertises (LEAK-8).
    [Arguments]    ${up}    ${prefixes}    ${table}    ${source}
    FOR    ${prefix}    IN    @{prefixes}
        UP RIB Should Have    ${up}    ${prefix}    bgp    ${table}
        UP RIB Interface Should Be    ${up}    ${prefix}    ${source}    ${table}
    END

Leaked Prefixes Are Lookups On
    [Arguments]    ${up}    ${prefixes}    ${table}    ${source}
    FOR    ${prefix}    IN    @{prefixes}
        VPP Table Looks Up In VRF    ${up}    ${prefix}    ${table}    ${source}
    END

Leaked Prefixes Come Through The Active On
    [Documentation]    Each prefix is a BGP route in the member's table
    ...    toward the P link: this member's VRF advertises no network
    ...    line while backup, so what it holds came through the reflector
    ...    from the active, its labelled VPN export imported by the
    ...    target or, in the default instance, the unicast path the
    ...    active's default instance advertised, both forwarded by the P
    ...    to the active (LEAK-11); VPP holds it in that table.
    [Arguments]    ${up}    ${prefixes}    ${table}    ${nh4}    ${nh6}
    FOR    ${prefix}    IN    @{prefixes}
        ${nh} =    Set Variable If    ':' in '${prefix}'    ${nh6}    ${nh4}
        UP RIB Should Have    ${up}    ${prefix}    bgp    ${table}
        UP RIB Next Hop Should Be    ${up}    ${prefix}    ${nh}    ${table}
        UP FIB Should Contain    ${up}    ${prefix}    ${table}
    END
Deploy Leaking Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Leaking Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    31-vrf-leaking    ${cover-nodes}

UP RIB Interface Should Be
    [Documentation]    The selected route's output interface as zebra
    ...    holds it: a leaked route's is the source VRF's device (LEAK-8).
    [Arguments]    ${up}    ${prefix}    ${interface}    ${vrf}=${EMPTY}
    ${route} =    UP RIB Route    ${up}    ${prefix}    ${vrf}
    Should Be Equal    ${route.get("interface", "")}    ${interface}    ${up} holds ${prefix} in "${vrf}" as ${route}

VPP Table Looks Up In VRF
    [Documentation]    The prefix's entry in VPP's table (the default
    ...    one, or the VRF's by its contract name) forwards by a lookup
    ...    in the other VRF's table, the path patch 0005 installs for a
    ...    kernel route via a VRF device (ADR 0058 point 5); VPP prints
    ...    the lookup DPO with the table's name.
    [Arguments]    ${up}    ${prefix}    ${table}    ${vrf}
    ${family} =    Set Variable If    ':' in '${prefix}'    ip6    ip
    ${fib} =    FIB Table    ${up}    ${table}    ${family}
    # The entry's block: the prefix line and the indented lines under it.
    ${block} =    Evaluate    re.search(r'^' + re.escape($prefix) + r'\\n((?:[ \\t].*\\n?)*)', $fib, re.M)    modules=re
    Should Not Be Equal    ${block}    ${None}    ${prefix} is not in ${up}'s VPP table "${table}": ${fib}
    Should Contain    ${block.group(0)}    lookup in osvbng:vrf:${vrf}    ${up}'s table "${table}" does not look ${prefix} up in ${vrf}: ${block.group(0)}

VPP Table Drops
    [Documentation]    The prefix's entry in the VRF's VPP table is the
    ...    drop: a default route VPP holds in every table, forwarding
    ...    nothing while no route is mirrored for it.
    [Arguments]    ${up}    ${prefix}    ${table}
    ${family} =    Set Variable If    ':' in '${prefix}'    ip6    ip
    ${fib} =    FIB Table    ${up}    ${table}    ${family}
    ${block} =    Evaluate    re.search(r'^' + re.escape($prefix) + r'\\n((?:[ \\t].*\\n?)*)', $fib, re.M)    modules=re
    Should Not Be Equal    ${block}    ${None}    ${prefix} is not in ${up}'s VPP table "${table}": ${fib}
    Should Contain    ${block.group(0)}    dpo-drop    ${up}'s table "${table}" forwards ${prefix}: ${block.group(0)}

Dump Leak State
    [Documentation]    What each member's bgpd, zebra and kernel hold for
    ...    the leak, logged to the console when a leaked route is
    ...    missing.
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${cmd}    IN    show bgp ipv4 unicast    show bgp ipv6 unicast    show bgp vrf ${vrf-a} ipv4 unicast    show bgp vrf ${vrf-b} ipv4 unicast    show bgp ipv4 vpn    show ip route    show ip route vrf ${vrf-a}    show ip route vrf ${vrf-b}    show running-config
            ${out} =    Vtysh On UP    ${up}    ${cmd}
            Log    == ${up}: ${cmd}\n${out}    console=yes
        END
        ${out} =    Netns Exec Should Succeed    ${up}    ip route show
        Log    == ${up} kernel main table\n${out}    console=yes
    END
    FOR    ${cmd}    IN    show bgp ipv4 unicast    show bgp ipv4 vpn    show bgp summary
        ${out} =    Vtysh On Core    ${pe}    ${cmd}
        Log    == ${pe}: ${cmd}\n${out}    console=yes
    END
