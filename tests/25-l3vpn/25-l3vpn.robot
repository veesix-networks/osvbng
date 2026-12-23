# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 25-l3vpn on the two-UP group (ADR 0057; research/mpls-l3vpn.md
MPLS-5, 6, 10 to 20): both members are provider edges. MPLS is enabled
on each member's core uplink, LDP distributes the transport labels over
a P router, iBGP VPNv4 runs from each member's loopback to the core PE,
and the subscribers' VRF customer-a exports its pool with RD and RT
65000:100 (rfc4364 4.1, 4.3.1, 5). The P pops the transport label on
the way to a member and the member pops the VPN label into the VRF,
which is the half v0 never proved: linux-cp drops a label route via a
VRF device, and osvbng-vpp's patch 0005 turns it into a demux into the
VRF's VPP tables: bgpd allocates one label per address family and the
kernel installs both in the same shape, so the member reads the
family from the popped payload's version nibble as the kernel does
(rfc3032 2.2, rfc4659 1; research/vpnv6.md V6VPN-1 to V6VPN-10, the
ADR 0057 amendment for #403). The subscribers are dual stack: the
VRF's IPv6 pool and PD pool export as VPN-IPv6 routes whose next hop
is the member's IPv6 loopback over an IPv6 LSP that LDP's IPv6 family
distributes on the same TCPv4 sessions (rfc4659 3.2.1.1, 4; rfc7552),
since the Linux kernel holds no IPv6 route via an IPv4 gateway and
the IPv4-mapped form of 3.2.1.2 can never reach the mirror (the second
ADR 0057 amendment for #403). The IPv6 loopbacks and links ride
OSPFv3 beside OSPFv2 (ADR 0059; research/ospfv3.md OSPF6-1 to
OSPF6-15): the members, the P and the PE run it point-to-point with
the rfc7166 trailer and passive loopbacks, so a member's route to a
far loopback is an OSPFv3 route via the P's link-local address
(rfc5340 2.5, 4.8.2) that LDP's IPv6 family binds a label to (rfc7552
7.2), with no static anywhere. Every
pool rides the group as its SrgPrefix (ADR 0038 point 5 unchanged in
the VPN families), so the core PE's best paths follow the active
member across a switchover both ways in both families, with
bngblaster's six flows per session verified in both directions over
the label switched path.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../l3vpn.robot

Suite Setup         Deploy L3VPN Lab
Suite Teardown      Destroy L3VPN Lab

*** Variables ***
${lab-name}         osvbng-l3vpn
${lab-file}         ${CURDIR}/25-l3vpn.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${p1}               clab-${lab-name}-p1
${pe}               clab-${lab-name}-pe
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
${vrf}              customer-a
${rd}               65000:100
${pool}             192.168.123.0/24
${pool6}            2001:db8:a:2::/64
${pd-pool}          2001:db8:a00::/40
@{pools6}           ${pool6}    ${pd-pool}
${blaster-net}      10.100.0.0/24
${blaster-net6}     2001:db8:ffff::/64
${lo6-up1}          2001:db8:fe::1
${lo6-up2}          2001:db8:fe::2
${lo6-pe}           2001:db8:fe::100
# IPv4, IPv6 and IPv6PD, each both ways (bngblaster session-traffic).
${flows}            6
${demux-node}       linux-cp-mpls-vrf-demux
${lo-up1}           10.254.0.1
# up1's OSPFv3 router id in config/cp/ospfv3-router-id.json.
${lo-up1-alt}       10.254.0.11
${lo-up2}           10.254.0.2
${lo-p1}            10.254.0.3
${lo-pe}            10.254.0.100
${pe-uplink}        10.100.3.1
${platform-labels}  1048575
${SHOW_CP}          ${CURDIR}/../lib/show-cp.sh

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    [Documentation]    The LDP protocol entry, the mpls-enabled uplinks,
    ...    the VPN family on the default instance's peer and the VRF's
    ...    route distinguisher and route targets (ADR 0057 points 1, 5
    ...    and 6) commit in one Set: the members advertise mpls, so the
    ...    gates let them through.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP

# --- The label switched core ---

The Member's Namespace Holds The Label Table
    [Documentation]    MPLS-20 (ADR 0057 points 4 and 5): the driver
    ...    sized the kernel's label table in the dataplane namespace at
    ...    the first mpls-enabled interface, and linux-cp's MPLS sync
    ...    admitted labelled input on the uplink's tap when the driver
    ...    enabled MPLS on the phy; nothing of this is in FRR's
    ...    configuration.
    FOR    ${up}    ${tap}    IN    ${up1}    ci-core-1    ${up2}    ci-core-2
        ${labels} =    Dataplane Sysctl    ${up}    net.mpls.platform_labels
        Should Be Equal As Integers    ${labels}    ${platform-labels}    ${up}'s label table is ${labels}
        ${input} =    Dataplane Sysctl    ${up}    net.mpls.conf.${tap}.input
        Should Be Equal As Integers    ${input}    1    ${up}'s ${tap} does not admit labelled input
    END

OSPF Adjacencies Form Across The Core
    [Documentation]    The P sees both members and the PE Full; the PE
    ...    sees the P. The members' and the PE's /32 loopbacks are in the
    ...    IGP, which is what the LSPs to them need (MPLS-15).
    Wait For OSPF Full Neighbors On Core    ${p1}    3
    Wait For OSPF Full Neighbors On Core    ${pe}    1
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${lo-pe}/32    ospf
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up2}    ${lo-pe}/32    ospf

OSPFv3 Adjacencies Form Across The Core
    [Documentation]    OSPF6-1, OSPF6-3, OSPF6-6, OSPF6-10, OSPF6-14,
    ...    OSPF6-15 (rfc5340 2.1, 2.5, 4.8.2; rfc7166 2.1; ADR 0059
    ...    point 7): the P sees both members and the PE Full on OSPFv3
    ...    with the rfc7166 trailer and matching timers, the PE sees the
    ...    P, and each member holds the PE's /128 loopback as an OSPFv3
    ...    route whose next hop is the P's link-local address on that
    ...    member's uplink, with no static route in the tree.
    Wait For OSPFv3 Full Neighbors On Core    ${p1}    3
    Wait For OSPFv3 Full Neighbors On Core    ${pe}    1
    ${p-ll-up1} =    Core Link Local Address    ${p1}    eth1
    ${p-ll-up2} =    Core Link Local Address    ${p1}    eth2
    ${p-ll-pe} =    Core Link Local Address    ${p1}    eth3
    Set Suite Variable    ${p-ll-pe}
    FOR    ${up}    ${nh}    IN    ${up1}    ${p-ll-up1}    ${up2}    ${p-ll-up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    UP RIB Should Have    ${up}    ${lo6-pe}/128    ospf6
        UP RIB Next Hop Should Be    ${up}    ${lo6-pe}/128    ${nh}
    END

LDP Sessions Are Operational On Both Members
    [Documentation]    MPLS-6, MPLS-10 (rfc5036 2.5, 2.6.3; rfc4364 5):
    ...    each member's ldpd discovers the P on its mpls-enabled uplink
    ...    and opens the session from its loopback, the transport
    ...    address the CP resolved from the transport interface; the P
    ...    holds three operational sessions, the PE one.
    Wait For UP LDP Neighbor Operational    ${up1}    ${lo-p1}
    Wait For UP LDP Neighbor Operational    ${up2}    ${lo-p1}
    Wait For Core LDP Operational Neighbors    ${p1}    3
    Wait For Core LDP Operational Neighbors    ${pe}    1

The Operator Reads A Member's LDP Session Over gNMI
    [Documentation]    #579: the ldp-neighbors show on the osvbng-show
    ...    origin is ldpd's own JSON from the member's stack; up1's names
    ...    the P's loopback with the session OPERATIONAL (rfc5036 2.5.4).
    ${result} =    Run Process    ${SHOW_CP}    ${cp}    ldp-neighbors    up-lab-1    stderr=STDOUT
    Log    ${result.stdout}
    Should Be Equal As Integers    ${result.rc}    0    gNMI Get refused: ${result.stdout}
    Should Contain    ${result.stdout}    ${lo-p1}    the show does not name the P
    Should Contain    ${result.stdout}    OPERATIONAL    the show does not report the session operational

The Members Hold The Transport Labels In VPP
    [Documentation]    The LSP to the PE's loopback: zebra installs the
    ...    label routes LDP learned in the kernel and linux-cp mirrors
    ...    them into VPP's MPLS table and onto the IP route (ADR 0038
    ...    point 7), so a packet for the PE leaves labelled.
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    UP Route To The PE Carries A Label    ${up}    ${lo-pe}/32
    END

The Members Hold The IPv6 Transport Labels In VPP
    [Documentation]    V6VPN-6, V6VPN-11, OSPF6-12 (rfc4659 4; rfc7552
    ...    7.2): the LSP to the PE's IPv6 loopback, the VPN-IPv6 next
    ...    hop. Each member reaches it by OSPFv3 over its P link with a
    ...    link-local next hop, LDP's IPv6 family binds a label to it by
    ...    that next hop and interface over the same TCPv4 session as
    ...    the IPv4 FECs (dual-stack-prefer-ipv4), and linux-cp mirrors
    ...    the labelled IPv6 route into VPP.
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    30s    1s
        ...    UP Route To The PE Carries A Label    ${up}    ${lo6-pe}/128
        UP FIB Should Contain    ${up}    ${lo6-pe}/128
    END

The VPN Families Are Established From Both Members
    [Documentation]    MPLS-17, V6VPN-4 (rfc4760 8; rfc4659 3.4): the
    ...    ipv4 vpn and ipv6 vpn families are activated on both ends, so
    ...    the PE sees both members Established in each.
    FOR    ${family}    IN    ipv4    ipv6
        Wait For Core VPN Peer Established    ${pe}    ${lo-up1}    family=${family}
        Wait For Core VPN Peer Established    ${pe}    ${lo-up2}    family=${family}
    END

The Pool Is A VPN Route With The Instance's RD And RT
    [Documentation]    MPLS-11, MPLS-12, MPLS-18, MPLS-19 (rfc4364 4.1,
    ...    4.3.1, 4.3.4; rfc4760 3): the active member exports the
    ...    pool's network line from VRF customer-a with RD 65000:100, RT
    ...    65000:100 and its own label, carrying the active policy's
    ...    local preference; the PE imports it into its VRF as the one
    ...    path (advertise-when-backup is off, so the backup exports
    ...    nothing) and routes it toward the P.
    [Teardown]    Run Keyword If Test Failed    Dump VPN Export State
    Wait Until Keyword Succeeds    60s    1s
    ...    Core VPN Path Count Should Be    ${pe}    ${rd}    ${pool}    1
    # The path arrives before the PE has resolved its next hop over the
    # core, and an unresolved path is never best: the nightly of
    # 2026-12-04 read the one path with no best flag.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up1}    200
    ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up1}    200
    Set Suite Variable    ${label-up1}    ${best}[label]
    ${vpn} =    Vtysh On Core    ${pe}    show bgp ipv4 vpn
    Should Contain    ${vpn}    EC{${rd}}    the PE's VPN table carries no RT ${rd}: ${vpn}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Route Should Be Via    ${pe}    ${pool}    ${pe-uplink}    bgp    ${vrf}

The IPv6 Pools Are VPN-IPv6 Routes With The IPv6 Loopback Next Hop
    [Documentation]    V6VPN-1, V6VPN-2, V6VPN-11 (rfc4659 2, 3.2,
    ...    3.2.1.1), MPLS-19 in the ipv6 family: the IPv6 pool and the
    ...    PD pool leave the VRF's ipv6 unicast family under the same RD
    ...    and route target as the IPv4 pool, each with the family's own
    ...    label (bgpd allocates one per family, measured) and the
    ...    active policy's local preference, the next hop up1's IPv6
    ...    loopback, the update-source's address; the PE imports each as
    ...    the one path and routes it toward the P by the P's link-local
    ...    address (the OSPFv3 next hop of the member's loopback) with
    ...    the LSP's label under the VPN label.
    FOR    ${prefix}    IN    @{pools6}
        Wait Until Keyword Succeeds    60s    1s
        ...    Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up1}    200
        ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up1}    200
        Should Be Equal    ${best}[nexthop]    ${lo6-up1}    the PE's VPNv6 next hop for ${prefix} is ${best}[nexthop]
        Should Not Be Equal    ${best}[label]    ${label-up1}    the IPv6 family carries the IPv4 family's label ${best}[label]
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Route Should Be Via    ${pe}    ${prefix}    ${p-ll-pe}    bgp    ${vrf}
    END
    ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool6}    ${lo-up1}    200
    Set Suite Variable    ${label6-up1}    ${best}[label]
    ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pd-pool}    ${lo-up1}    200
    Should Be Equal    ${best}[label]    ${label6-up1}    the PD pool carries another label than the IPv6 pool: ${best}[label]
    ${vpn} =    Vtysh On Core    ${pe}    show bgp ipv6 vpn
    Should Contain    ${vpn}    EC{${rd}}    the PE's VPN-IPv6 table carries no RT ${rd}: ${vpn}

The Pools Are Absent From Every Default Table
    [Documentation]    rfc4364 3.1: the VRF's routes are the VRF's; the
    ...    default instance of each member and of the PE holds no pool,
    ...    in either family.
    FOR    ${prefix}    IN    ${pool}    @{pools6}
        UP RIB Should Not Have    ${up1}    ${prefix}
        UP RIB Should Not Have    ${up2}    ${prefix}
        UP FIB Should Not Contain    ${up1}    ${prefix}
        Core Prefix Should Be Absent    ${pe}    ${prefix}
        Core Route Should Be Absent    ${pe}    ${prefix}
    END

The Members Import The PE's VRF Networks
    [Documentation]    The blaster's networks behind the PE arrive as
    ...    VPN routes with the PE's labels, land in each member's VRF
    ...    tables as BGP routes with an encapsulation and are mirrored
    ...    into the VRF's VPP tables: the upstream's path (MPLS-14;
    ...    V6VPN-5, V6VPN-6: the IPv6 route's next hop is the PE's IPv6
    ...    loopback, resolved over the IPv6 LSP, two labels on the
    ...    mirrored path).
    FOR    ${up}    IN    ${up1}    ${up2}
        FOR    ${prefix}    IN    ${blaster-net}    ${blaster-net6}
            Wait Until Keyword Succeeds    60s    1s
            ...    UP RIB Should Have    ${up}    ${prefix}    bgp    ${vrf}
            UP FIB Should Contain    ${up}    ${prefix}    ${vrf}
        END
    END

VPP Holds Each VPN Label As A Demux Into Both Families' Tables
    [Documentation]    MPLS-13, V6VPN-7, V6VPN-10 (rfc4364 4.3.4, 5;
    ...    rfc3032 2.2; ADR 0057 point 2 as amended): bgpd's per-VRF
    ...    labels, one per family, are kernel routes via the VRF device,
    ...    each of which linux-cp with osvbng-vpp's patch 0005 installs as
    ...    the end-of-stack entry whose DPO reads the popped payload's
    ...    version nibble and looks it up in the VRF's table of that
    ...    family through VPP's own disposition. The active member alone:
    ...    bgpd allocates the labels when the VRF first exports a route
    ...    (measured on FRR 10.7.1), and the backup exports nothing with
    ...    advertise-when-backup off, so its labels arrive with its
    ...    first activation below.
    Wait Until Keyword Succeeds    30s    1s
    ...    MPLS FIB Holds VRF Demuxes    ${up1}    2
    ${fib} =    MPLS FIB    ${up2}
    Should Not Contain    ${fib}    mpls-vrf-demux    the backup holds a VPN label before it ever exported: ${fib}

The Rendered Configuration Is What FRR Runs
    [Documentation]    ADR 0038 point 6 with the LDP block and the VPN
    ...    export lines in bgpd's spelling: frr-reload's test against
    ...    the running configuration is empty on both members.
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

# --- Subscribers over the label switched path ---

Subscribers Come Online In The VRF Through up1
    [Documentation]    Dual stack in the VRF: each session with its
    ...    IPv4 address, its IA_NA from the VRF's IPv6 pool and its
    ...    IA_PD, programmed on both members.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}    prefix=192.168.123    vrf=${vrf}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}    prefix=2001:db8:a:2
    Sessions In VPP Should Be    ${up2}    ${session-count}    192.168.123    ${vrf}
    IPv6 Sessions In VPP Should Be    ${up2}    ${session-count}    2001:db8:a:2

Traffic Flows Both Ways In Both Families
    [Documentation]    bngblaster verifies every flow from its access
    ...    side to its network side in the PE's VRF and back, IPv4, IPv6
    ...    and IPv6PD: upstream with two labels pushed by up1, downstream
    ...    with the family's VPN label popped by up1 into the VRF's table
    ...    of that family and the session.
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}

The Demux Counts Both Families And Drops Nothing
    [Documentation]    V6VPN-7, V6VPN-8 (rfc3032 2.2): the demux node
    ...    on up1 has dispatched IPv4 and IPv6 payloads and has met no
    ...    payload whose version was neither; its counters are the
    ...    operator's view of what the VRF's labels carried.
    ${n4} =    VPP Node Counter    ${up1}    ${demux-node}    ipv4 payloads
    ${n6} =    VPP Node Counter    ${up1}    ${demux-node}    ipv6 payloads
    ${bad} =    VPP Node Counter    ${up1}    ${demux-node}    payload version neither 4 nor 6
    Should Be True    ${n4} > 0    the demux dispatched no IPv4 payload
    Should Be True    ${n6} > 0    the demux dispatched no IPv6 payload
    Should Be Equal As Integers    ${bad}    0    the demux dropped ${bad} payloads of an unknown version

The Demux Node's Cost Is Read Beside The Disposition's
    [Documentation]    Rule 4 and the ADR 0057 amendment for #403: the
    ...    demux is one graph dispatch per labelled packet into a VRF,
    ...    its Clocks/Packet read from show runtime beside VPP's own
    ...    disposition nodes it feeds and recorded in design/routing.md.
    ...    The blaster's 30 pps keep the vectors at one packet, so the
    ...    numbers are a frame's fixed cost per node, comparable among
    ...    the three; the node must have run for both families.
    ${calls}    ${vectors}    ${clocks} =    VPP Node Runtime    ${up1}    ${demux-node}
    Should Be True    ${vectors} > 0    the demux node never ran on up1
    ${c4}    ${v4}    ${k4} =    VPP Node Runtime    ${up1}    ip4-mpls-label-disposition-pipe
    ${c6}    ${v6}    ${k6} =    VPP Node Runtime    ${up1}    ip6-mpls-label-disposition-pipe
    Should Be True    ${v4} > 0 and ${v6} > 0    the dispositions did not run for both families (${v4}, ${v6})
    Log    Clocks/Packet on up1: ${demux-node} ${clocks} (${vectors} vectors), ip4-mpls-label-disposition-pipe ${k4} (${v4}), ip6-mpls-label-disposition-pipe ${k6} (${v6})    console=yes

Two Labels Leave The Active Member
    [Documentation]    MPLS-14 (rfc4364 5): the upstream leaves up1's
    ...    core link with the VPN label under the transport label the P
    ...    advertised, two label stack entries per packet (rfc3032 2.1).
    ${out} =    Netns Exec Should Succeed    ${up1}    timeout 15 tcpdump -i eth2 -Q out -c 5 -nn mpls 2>/dev/null
    ${two} =    Get Lines Matching Regexp    ${out}    label [0-9]+.*label [0-9]+    partial_match=True
    Should Not Be Empty    ${two}    no two-label packets left ${up1}: ${out}

One Label Arrives From The P
    [Documentation]    MPLS-5 (rfc3031 3.16): the P pops the transport
    ...    label on the penultimate hop, so the downstream reaches up1
    ...    with the VPN label alone.
    ${out} =    Netns Exec Should Succeed    ${p1}    timeout 15 tcpdump -i eth1 -Q out -c 5 -nn mpls 2>/dev/null
    ${lines} =    Get Lines Matching Regexp    ${out}    MPLS \\(label    partial_match=True
    Should Not Be Empty    ${lines}    no labelled packets left ${p1} toward up1: ${out}
    ${two} =    Get Lines Matching Regexp    ${out}    label [0-9]+.*label [0-9]+    partial_match=True
    Should Be Empty    ${two}    the P did not pop the transport label: ${two}

# --- Switchover to up2 and back ---

The Core PE Follows The Switchover To up2
    [Documentation]    MPLS-19 (TR-459 4.4.7, R-135; ADR 0038 point 6 in
    ...    the VPN family): the in-place network flip changes the local
    ...    preference of each member's VPN route, the PE's best path for
    ...    the pool moves to up2's route with up2's label, the downstream
    ...    lands on up2 and the sessions never renegotiate.
    ${tx0} =    IPoE Sessions TX Packets    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up2}    200
    Core VPN Path Count Should Be    ${pe}    ${rd}    ${pool}    1
    # The path is up2's by its peer and next hop; its label is up2's
    # own allocation, which may carry the same number as up1's (label
    # spaces are per member, and both zebras allocate from the same
    # base), so the label is not compared across members.
    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up2}    200
    FOR    ${prefix}    IN    @{pools6}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up2}    200
        Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
        ${best6} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up2}    200
        Should Be Equal    ${best6}[nexthop]    ${lo6-up2}    the PE's VPNv6 next hop for ${prefix} is ${best6}[nexthop]
    END
    MPLS FIB Holds VRF Demuxes    ${up2}    2
    Wait Until Keyword Succeeds    30s    1s
    ...    IPoE Sessions TX Packets Exceed    ${up2}    ${tx0}
    Verify No Session Flaps    ${subscribers}
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up2}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

And Back To up1
    ${tx0} =    IPoE Sessions TX Packets    ${up1}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up1}    200
    Core VPN Path Count Should Be    ${pe}    ${rd}    ${pool}    1
    ${best} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up1}    200
    Should Be Equal    ${best}[label]    ${label-up1}    up1's label for the pool changed across the move
    FOR    ${prefix}    IN    @{pools6}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up1}    200
        Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
        ${best6} =    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up1}    200
        Should Be Equal    ${best6}[label]    ${label6-up1}    up1's IPv6 label for ${prefix} changed across the move
    END
    Wait Until Keyword Succeeds    30s    1s
    ...    IPoE Sessions TX Packets Exceed    ${up1}    ${tx0}
    Verify No Session Flaps    ${subscribers}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

# --- Subscriber routes ---

Each Session's Addresses Are VPN Routes From The Active Member
    [Documentation]    ADR 0118 (osvbng #585; OFR-1, OFR-4, OFR-5): with
    ...    srg-1's subscriber-routes set and the VRF's unicast families
    ...    redistributing SUBSCRIBER, up1, active, writes each session's
    ...    IPv4 address, IPv6 address and delegated prefix into the VRF's
    ...    kernel tables, and the PE imports every one as the one VPN
    ...    path, from up1 under the instance's RD, the IPv6 ones as
    ...    VPN-IPv6 routes; up2, backup, writes none. Unset again, they
    ...    leave the PE and the pools stay.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-on.json
    ${n} =    Evaluate    ${session-count} * 3
    Wait Until Keyword Succeeds    30s    1s
    ...    Subscriber Kernel Routes Should Number    ${up1}    ${n}
    Subscriber Kernel Routes Should Number    ${up2}    0
    ${prefixes} =    Subscriber Kernel Prefixes    ${up1}
    ${v4} =    Evaluate    [p for p in $prefixes if p.startswith('192.168.123.') and p.endswith('/32')]
    ${na} =    Evaluate    [p for p in $prefixes if p.startswith('2001:db8:a:2:') and p.endswith('/128')]
    ${pd} =    Evaluate    [p for p in $prefixes if p.startswith('2001:db8:a') and not p.endswith('/128')]
    Length Should Be    ${v4}    ${session-count}    up1's IPv4 subscriber routes: ${prefixes}
    Length Should Be    ${na}    ${session-count}    up1's IA_NA subscriber routes: ${prefixes}
    Length Should Be    ${pd}    ${session-count}    up1's IA_PD subscriber routes: ${prefixes}
    FOR    ${prefix}    IN    @{prefixes}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${prefix}    ${lo-up1}    100
        Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    1
    END
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/subscriber-routes-off.json
    FOR    ${prefix}    IN    @{prefixes}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core VPN Path Count Should Be    ${pe}    ${rd}    ${prefix}    0
    END
    Subscriber Kernel Routes Should Number    ${up1}    0
    Core VPN Path Count Should Be    ${pe}    ${rd}    ${pool}    1
    Verify No Session Flaps    ${subscribers}

# --- A VPP restart ---

A Restarted VPP Holds The VPN Labels Again And Forwards For The VRF
    [Documentation]    osvbng #585's report, in 1.0.0 too (osvbng-vpp
    ...    patch 0011): a VPN label is a kernel route through the VRF
    ...    device, which outlives VPP, so nothing announces it to a new
    ...    VPP and every labelled packet for the VRF was dropped until
    ...    bgpd restarted. up2's VPP is killed while it is backup; the
    ...    kernel keeps both labels, the agent has linux-cp read the
    ...    kernel again once the restore is over, and the new VPP holds
    ...    both demuxes over the VRF's tables. srg-1 moved to up2, both
    ...    families flow through it from the PE with no session flapped,
    ...    and the group goes back to up1.
    ${labels} =    Docker Exec Should Succeed    ${up2}    ip -n dataplane -f mpls route show proto bgp
    ${kernel} =    Get Regexp Matches    ${labels}    (?m)^(\\d+) dev ${vrf}    1
    Length Should Be    ${kernel}    2    up2's kernel holds the VRF labels ${kernel}: ${labels}
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    ${resyncs} =    Count Log Lines    ${up2}    kernel routes read again after the dataplane restart
    Kill VPP    ${up2}
    Wait For New Dataplane Epoch    ${up2}    ${epochs}
    Wait For New Log Line    ${up2}    kernel routes read again after the dataplane restart    ${resyncs}    30s
    ${labels} =    Docker Exec Should Succeed    ${up2}    ip -n dataplane -f mpls route show proto bgp
    ${after} =    Get Regexp Matches    ${labels}    (?m)^(\\d+) dev ${vrf}    1
    Should Be Equal    ${after}    ${kernel}    the kernel's VRF labels changed across the VPP restart, so the case proves nothing: ${labels}
    Wait Until Keyword Succeeds    30s    1s
    ...    MPLS FIB Holds VRF Demuxes    ${up2}    2
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    timeout=60s
    ${tx0} =    IPoE Sessions TX Packets    ${up2}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up2.json
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait Until Keyword Succeeds    30s    1s
    ...    Core VPN Best Path Should Be From    ${pe}    ${rd}    ${pool}    ${lo-up2}    200
    Wait Until Keyword Succeeds    30s    1s
    ...    IPoE Sessions TX Packets Exceed    ${up2}    ${tx0}
    Wait Until Keyword Succeeds    30s    1s
    ...    Demux Dispatched Both Families    ${up2}
    Verify No Session Flaps    ${subscribers}
    [Teardown]    Run Keywords
    ...    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    ...    AND    Wait For SRG State    ${cp}    up-lab-1    ACTIVE

A VPP Restart On The Active Member Is No Event To The Routing Stack
    [Documentation]    ADR 0120, DRI-1, DRI-2 and DRI-10: the kernel
    ...    devices that mirror the dataplane's interfaces are persistent
    ...    and the agent holds their carrier, so a VPP that has run its
    ...    healthy life and dies is relaunched under a routing stack
    ...    that is told nothing. The kernel sees no link down, no lost
    ...    carrier and nothing deleted. The LDP session with the P and
    ...    the BGP session with the PE are the ones of before on both
    ...    ends, and go on being used: each end reads the other's
    ...    KEEPALIVEs again and is still up after more of them than the
    ...    9 s hold time spans, which a session that only looks up is
    ...    not. The group stays on up1, the labels are back and every
    ...    flow runs with no session flapped.
    [Tags]    slow
    # A VPP that dies sooner is a failed relaunch and its carrier is
    # let go (vpp.HealthyLife, two minutes): the case waits for the
    # attachment to be that old, which no shorter wait can stand for.
    Wait Until Keyword Succeeds    180s    5s    Dataplane Attached Longer Than    ${up1}    125
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${bgp-up} =    BGP Session Counters    ${up1}    ip netns exec dataplane vtysh    ${lo-pe}
    ${bgp-pe} =    BGP Session Counters    ${pe}    vtysh    ${lo-up1}
    ${ldp-up} =    LDP Session Uptime    ${up1}    ip netns exec dataplane vtysh    ${lo-p1}
    ${ldp-p} =    LDP Session Uptime    ${p1}    vtysh    ${lo-up1}
    Docker Exec Should Succeed    ${up1}    ip -n dataplane monitor link address > /tmp/dri10.mon 2>&1 & echo $! > /tmp/dri10.pid
    Kill VPP    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs}
    Wait Until Keyword Succeeds    30s    1s
    ...    MPLS FIB Holds VRF Demuxes    ${up1}    2
    Wait Until Keyword Succeeds    30s    1s
    ...    BGP Session Read Keepalives Since    ${up1}    ip netns exec dataplane vtysh    ${lo-pe}    ${bgp-up}    4
    Wait Until Keyword Succeeds    30s    1s
    ...    BGP Session Read Keepalives Since    ${pe}    vtysh    ${lo-up1}    ${bgp-pe}    4
    ${events} =    Docker Exec Should Succeed    ${up1}    kill $(cat /tmp/dri10.pid); cat /tmp/dri10.mon
    Should Not Match Regexp    ${events}    (?m)state DOWN|NO-CARRIER|^Deleted    the kernel saw an interface event across the restart: ${events}
    ${after} =    LDP Session Uptime    ${up1}    ip netns exec dataplane vtysh    ${lo-p1}
    Should Be True    ${after} > ${ldp-up}    up1's LDP session with the P was reset: up ${after} s, ${ldp-up} s before the kill
    ${after} =    LDP Session Uptime    ${p1}    vtysh    ${lo-up1}
    Should Be True    ${after} > ${ldp-p}    the P's LDP session with up1 was reset: up ${after} s, ${ldp-p} s before the kill
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Verify No Session Flaps    ${subscribers}

# --- A router-id change ---

A Router Id Change Takes Effect After The Driver Clears The Process
    [Documentation]    OSPF6-13 (ADR 0059 point 5): ospf6d keeps the old
    ...    router id after a reload until the process is cleared, so
    ...    the driver clears it after the reload that changed it. A
    ...    commit moving up1's OSPFv3 router id, acknowledged as
    ...    entity-disruptive, shows on the P as a Full neighbor with the
    ...    new id and nothing else of the tree changes; the id is then
    ...    put back the same way. Cleared, the active member has no
    ...    OSPFv3 neighbor for a moment, and VRF customer-a is fed by
    ...    that instance, so the group moves to up2 (#775), and up1's
    ...    routing is rendered again for a backup. Its file is compared
    ...    once it reports the group BACKUP, which it does after that
    ...    reload; read before, the comparison fell inside it (the 1.1.0
    ...    cycle of 2026-12-22).
    ...    The id is put back alone, not with the whole
    ...    configuration, which would ask for the group on up1 again
    ...    while its process is being cleared.
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/ospfv3-router-id.json    entity-disruptive
    Wait Until Keyword Succeeds    30s    1s
    ...    Core OSPFv3 Full Neighbor Ids Should Contain    ${p1}    ${lo-up1-alt}
    # The old id's neighbor stays Full on the P until its dead interval
    # runs out (rfc2328 10.3 by rfc5340 4.1.3).
    Wait For OSPFv3 Full Neighbors On Core    ${p1}    3
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    FRR Reload Delta Should Be Empty    ${up1}
    Configure CP Acknowledging Should Succeed    ${cp}    ${CURDIR}/config/cp/ospfv3-router-id-back.json    entity-disruptive
    Wait Until Keyword Succeeds    30s    1s
    ...    Core OSPFv3 Full Neighbor Ids Should Contain    ${p1}    ${lo-up1}
    Wait For OSPFv3 Full Neighbors On Core    ${p1}    3
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${lo6-pe}/128    ospf6
    Verify No Session Flaps    ${subscribers}
    FRR Reload Delta Should Be Empty    ${up1}

*** Keywords ***
Deploy L3VPN Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy L3VPN Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    25-l3vpn    ${cover-nodes}

BGP Session Counters
    [Documentation]    One BGP neighbour as the daemon reached by the
    ...    vtysh given holds it: it must be Established, and the
    ...    KEEPALIVEs read from it and the times the session dropped are
    ...    returned for a later comparison.
    [Arguments]    ${node}    ${vtysh}    ${neighbor}
    ${out} =    Docker Exec Should Succeed    ${node}    ${vtysh} -c "show bgp neighbors ${neighbor} json"
    ${peers} =    Evaluate    json.loads($out)    modules=json
    ${peer} =    Evaluate    list($peers.values())[0]
    Should Be Equal    ${peer}[bgpState]    Established    ${node}'s BGP session with ${neighbor}
    ${counters} =    Create Dictionary    keepalives=${peer}[messageStats][keepalivesRecv]    dropped=${peer}[connectionsDropped]
    RETURN    ${counters}

BGP Session Read Keepalives Since
    [Documentation]    The session is the one counted before (it never
    ...    dropped) and has read at least the given number of KEEPALIVEs
    ...    more: the far end still holds it and the path carries it.
    [Arguments]    ${node}    ${vtysh}    ${neighbor}    ${before}    ${more}
    ${now} =    BGP Session Counters    ${node}    ${vtysh}    ${neighbor}
    Should Be Equal As Integers    ${now}[dropped]    ${before}[dropped]    ${node}'s BGP session with ${neighbor} dropped across the restart
    Should Be True    ${now}[keepalives] >= ${before}[keepalives] + ${more}    ${node} read ${now}[keepalives] KEEPALIVEs from ${neighbor}, ${before}[keepalives] before the kill

LDP Session Uptime
    [Documentation]    The seconds one LDP neighbour has been
    ...    OPERATIONAL, from the daemon reached by the vtysh given.
    [Arguments]    ${node}    ${vtysh}    ${neighbor}
    ${out} =    Docker Exec Should Succeed    ${node}    ${vtysh} -c "show mpls ldp neighbor"
    ${rows} =    Get Regexp Matches    ${out}    (?m)^ipv4\\s+${neighbor}\\s+OPERATIONAL\\s+\\S+\\s+(\\d+):(\\d+):(\\d+)    1    2    3
    Length Should Be    ${rows}    1    ${node} holds no OPERATIONAL LDP session with ${neighbor}: ${out}
    ${seconds} =    Evaluate    int($rows[0][0]) * 3600 + int($rows[0][1]) * 60 + int($rows[0][2])
    RETURN    ${seconds}

UP Route To The PE Carries A Label
    [Documentation]    The member's route to the PE's loopback in either
    ...    family, as zebra holds it, carries LDP's out-label.
    [Arguments]    ${up}    ${prefix}
    ${show} =    Set Variable If    ':' in '${prefix}'    show ipv6 route    show ip route
    ${t} =    UP JSON    ${up}    ${show} ${prefix}
    ${labels} =    Evaluate    [n.get("labels") for r in $t.get("${prefix}", []) for n in r.get("nexthops", []) if n.get("labels")]
    Should Not Be Empty    ${labels}    ${up}'s route to ${prefix} carries no label: ${t}

Dump VPN Export State
    [Documentation]    What up1's bgpd and zebra hold for the VRF's
    ...    export and what the PE sees, logged to the console when the
    ...    IPv4 pool's VPN route is missing. This is how the race of
    ...    2026-11-16 was read: a `router bgp vrf` reaching bgpd before
    ...    zebra had told it of the VRF device left a family's VPN label
    ...    unrequested (the label pool's ledger held one entry, the
    ...    requests none); the renderer now waits for the device.
    FOR    ${cmd}    IN    show bgp vrf ${vrf} ipv4 unicast    show bgp vrf ${vrf} ipv6 unicast    show bgp ipv4 vpn    show bgp ipv6 vpn    show ip route vrf ${vrf}    show ipv6 route vrf ${vrf}    show mpls table    show bgp labelpool summary    show bgp labelpool ledger    show bgp labelpool requests    show running-config
        ${out} =    Vtysh On UP    ${up1}    ${cmd}
        Log    == ${up1}: ${cmd}\n${out}    console=yes
    END
    FOR    ${cmd}    IN    show bgp ipv4 vpn    show bgp neighbors ${lo-up1}
        ${out} =    Vtysh On Core    ${pe}    ${cmd}
        Log    == ${pe}: ${cmd}\n${out}    console=yes
    END
    ${out} =    Netns Exec Should Succeed    ${up1}    ip -f mpls route
    Log    == ${up1} kernel labels\n${out}    console=yes
