# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
Phase 1 step 2 exit (ADR 0021, ADR 0028, research/transport-
composition-and-srg.md) with step 8's routing (ADR 0038 points 6 and
13, research/routing.md RT-3, RT-5): a CP-managed switchover of a
two-UP resilience group in both directions while three IPoE
subscribers, one per handover shape (untagged, dot1q, qinq), keep
session traffic flowing; then VPP killed on the backup member. One
bngblaster run spans the whole suite: sessions-flapped must stay 0
across both moves and every flow must be verified at the end. The
lease is 60 s with T1 at 15 s, so the subscribers renew through
whichever member is active and the renewal across the move is asserted
(DH4-29).

The core is an FRR router peering with both members (iBGP from their
loopbacks, OSPF on the links). The pool rides the group as its
SrgPrefix: the active member advertises it with the pool's active
policy (local preference 200), the backup with the backup policy (50)
while advertise-when-backup is set and not at all once it is cleared.
The downstream moves by the core's best path, which is asserted after
every move together with an empty frr-reload delta on each member (the
in-place flip of ADR 0038 point 6 leaves the rendered file and the
running configuration equal).

The dual-stack half (#203, ADR 0040, ADR 0042): the three subscribers
run dual stack, each with an IA_NA from the ipv6 pool and an IA_PD
from the pd pool, both riding the group as its v6 SrgPrefixes in the
BGP ipv6 unicast family exactly as the IPv4 pool does; the switchover
both ways carries the six flows per session with each family's loss
within a second, the IPv6 renewal is answered through the new active
member from the same lease, and the core's v6 paths move with the
IPv4 one.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../ndclient.robot
Resource            ../gnmi.robot

Suite Setup         Deploy Switchover Lab
Suite Teardown      Destroy Switchover Lab

*** Variables ***
${lab-name}         osvbng-srg-switchover
${lab-file}         ${CURDIR}/03-srg-switchover.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${bridge}           osvbng-acc
${cover-nodes}      cp up1 up2
${session-count}    3
${virtual-mac}      02:00:5e:00:01:01
${gateway}          10.1.1.1
${pool}             10.1.1.0/24
${pool6}            2001:db8:2::/64
${pd-pool}          2001:db8:200::/40
${blaster-net}      10.100.0.0/24
${blaster-net6}     2001:db8:ffff::/64
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${uplink6-up1}      2001:db8:ffff:1::1
${uplink6-up2}      2001:db8:ffff:2::1
# Six session-traffic flows per dual-stack session: IPv4, the IA_NA
# address and the delegated prefix's ::1, each both ways.
${flows}            6
# The IPv6 half (ADR 0041, ADR 0042): the group's global gateway is the
# loopback's address, its link-local the virtual MAC's EUI-64; the
# scripted client holds a session staged on both members (step 6 part
# 1, the CP's DHCPv6 being part 2) on the untagged circuit.
${gateway6}         2001:db8:1::1
${gateway6-ll}      fe80::5eff:fe00:101
${client-mac}       02:a0:00:00:00:01
${client-ll}        fe80::a0:ff:fe00:1
${client-ip6}       2001:db8:1::100
${client-pd}        2001:db8:100::/56
${client-pd-host}   2001:db8:100::1
${far-ipv6}         2001:db8:ffff::1
${ra-interval}      6
# The announce entries per activation (ADR 0037, ADR 0041 point 6):
# three encapsulations times the IPv4 gateway, the IPv6 gateway and
# the group's link-local.
${announce-entries}    9
# The switchover budget for the downstream: the 4.5.47.2 sequence
# (the new member reports active, then the old member is told backup,
# about 100 ms apart) plus one in-place network update per member and
# one BGP update each to the core, whose best path moves on the second.
${move-budget}      2.0
# The subscriber that sends no DHCP (ADR 0105): its circuit is the last
# case's own, committed and removed there (config/cp/rs-circuit.json).
${rs-mac}           02:a0:00:00:00:21
${rs-vlan}          105
${rs-pool}          2001:db8:a000::/48
${rs-stop}          /tmp/rs-answerer.stop
# The session-traffic flow families bngblaster counts loss on.
@{families}         ipv4    ipv6    ipv6pd

*** Test Cases ***
# --- Bootstrap ---

Both UPs Attach To Their Dataplane
    Wait For UP Attached    ${up1}
    Wait For UP Attached    ${up2}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Both Members Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Audit Clean    ${cp}    up-lab-2

Group Is Active On up1 And Backup On up2
    [Documentation]    OS-27 (ADR 0044 point 6): each member's state in
    ...    the group carries what the CP placed for it and what it last
    ...    reported, side by side; a watch opens on the groups for the
    ...    moves below. SWR-1, SWR-9 (ADR 0066 point 1): a member's
    ...    condition is NOT_READY until its OSPF and BGP have converged
    ...    and UP from then on, whatever state it holds the group in;
    ...    the group was activated on up1 all the same, nobody being
    ...    active for it (point 5). The watch opens once both are UP,
    ...    so the moves below are the switchover's alone.
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Member Leaf Should Be    ${cp}    up-lab-1    requested-state    ACTIVE
    Member Leaf Should Be    ${cp}    up-lab-2    requested-state    BACKUP
    Wait For Member Ready    ${cp}    up-lab-1
    Wait For Member Ready    ${cp}    up-lab-2
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-1
    ${members-watch} =    Start gNMI Watch    ${cp}    /access/resilience-groups    members
    Set Suite Variable    ${members-watch}

# --- Routing: both members peer with the core ---

Both Members Peer With The Core
    [Documentation]    ADR 0038 points 1 and 7: FRR on each member runs
    ...    OSPF on the mirrored uplink and sources iBGP from the mirrored
    ...    loopback; the core sees two Full adjacencies and two
    ...    Established sessions.
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}

The Core Prefers The Active Member's Path
    [Documentation]    RT-3 (R-135), RT-5 (6.7.6 Table 49): the active
    ...    member advertises the pool with local preference 200, the
    ...    backup with 50 because advertise-when-backup is set; the
    ...    core's best path and its kernel route point at up1.
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path Count Should Be    ${core}    ${pool}    2
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    200
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up2}    50
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1

The Core Prefers The Active Member's Path For The IPv6 Pools
    [Documentation]    The IPv6 twin (ADR 0042 point 4, RT-3): the ipv6
    ...    pool and the pd pool are the group's v6 SrgPrefixes, carried
    ...    in the ipv6 unicast family over the same iBGP sessions with
    ...    the same policies; the core's best paths and its kernel
    ...    routes point at up1's uplink.
    FOR    ${prefix}    IN    ${pool6}    ${pd-pool}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Path Count Should Be    ${core}    ${prefix}    2
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up1}
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up1}    200
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up2}    50
        Core Route Should Be Via    ${core}    ${prefix}    ${uplink6-up1}
    END

Both Members Hold The Core's Routes
    [Documentation]    RT-13 and ADR 0038 point 7: the blaster's network
    ...    behind the core reaches each member's kernel RIB by OSPF and
    ...    linux-cp mirrors it into VPP's table, where the upstream is
    ...    forwarded.
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up1}    ${blaster-net}    ospf
    Wait Until Keyword Succeeds    30s    1s
    ...    UP RIB Should Have    ${up2}    ${blaster-net}    ospf
    UP FIB Should Contain    ${up1}    ${blaster-net}
    UP FIB Should Contain    ${up2}    ${blaster-net}

The Rendered Configuration Is What FRR Runs
    [Documentation]    ADR 0038 point 6: frr-reload's test of the
    ...    rendered file against the running configuration is empty on
    ...    both members.
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

# --- Static: three shapes online through the active member ---

Subscribers Come Online Through up1
    [Documentation]    Dual stack on the three encapsulations (ADR 0040
    ...    point 2): one session per subscriber with its IPv4 address,
    ...    its IA_NA and its IA_PD, six flows each verified both ways.
    # The punt counts before the subscribers, so the backup's are read
    # as a delta on a standing lab whose last run punted through up2
    # (ADR 0063: a case asserts what it changed).
    ${punts_up1_before} =    Punts Through    ${cp}    up-lab-1
    ${punts_up2_before} =    Punts Through    ${cp}    up-lab-2
    Set Suite Variable    ${punts_up1_before}
    Set Suite Variable    ${punts_up2_before}
    # The commits as a delta too: the CP's log outlives a lab-sync and a
    # second run of the suite on a standing lab (found 2026-11-26, the
    # count read 9 for 3 on the third run).
    ${committed_before} =    Count Log Lines    ${cp}    "msg":"session committed"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    ${committed_now} =    Count Log Lines    ${cp}    "msg":"session committed"
    ${committed} =    Evaluate    ${committed_now} - ${committed_before}
    Should Be Equal As Integers    ${committed}    ${session-count}    ${committed} sessions committed for ${session-count} dual-stack subscribers

Every Session Is Listed With up1 Forwarding It
    [Documentation]    OS-28, OS-40 (ADR 0044 point 6): the subscribers
    ...    tree holds every session once, in srg-1 with up-lab-1 as its
    ...    forwarding member, the same tree whichever member is asked
    ...    about; a watch opens on the tree for the moves below.
    Wait For Subscribers Over gNMI    ${cp}    ${session-count}
    Every Subscriber Should Read    ${cp}    status    ESTABLISHED    ${session-count}
    Every Subscriber Should Read    ${cp}    resilience-group    srg-1
    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1
    ${watch} =    Start gNMI Watch    ${cp}    /subscriber-management/subscribers    srg
    Set Suite Variable    ${watch}

Sessions Are Installed On The Backup Member
    [Documentation]    Hot standby (SRG-17): the shared session entities
    ...    reach every member with both families, so a switchover
    ...    installs nothing.
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up2}    ${session-count}

Backup Member Punts Nothing
    [Documentation]    SRG-10 (R-108, DH4-30): the access bridge floods
    ...    the subscribers' broadcasts to both members; the backup's
    ...    punt gate drops them so the CP never answers through it. The
    ...    CP's punt line names the member it came through.
    ${through-up1} =    Punts Through    ${cp}    up-lab-1
    ${punts} =    Punts Through    ${cp}    up-lab-2
    Should Be True    ${through-up1} - ${punts_up1_before} >= ${session-count}    only ${through-up1} punts came through the active member (${punts_up1_before} before the subscribers)
    Should Be Equal As Integers    ${punts}    ${punts_up2_before}    the backup punted ${punts} frames (${punts_up2_before} before the subscribers)

The Gateway Answers A Ping From The Active Member Only
    [Documentation]    TR-459 R-109 and R-108 (#182): the bridge is made
    ...    to forget the virtual MAC again and again while the three
    ...    sessions ping the gateway, so the requests flood to both
    ...    members. The active answers every one (one reply per request,
    ...    no error) and the backup refuses every one at ethernet-input,
    ...    the virtual MAC having left its port with the group's state,
    ...    so no reply from the backup's port pulls the MAC away: the
    ...    upstream keeps being counted on the active.
    Gateway Pings Are Answered By The Active Alone    ${up1}    ${up2}    up-lab-2    acc-up1

# --- IPv6: the UP half on a staged session (ADR 0041, ADR 0042) ---

A Static IPv6 Session Is Staged On Both Members
    [Documentation]    The IA_NA /128, the delegated prefix and the
    ...    client's link-local on the untagged circuit of both members,
    ...    with the group's virtual MAC as the local MAC, and the
    ...    circuit's RA listener (design/dhcpv6-ipoe.md, "The lab"): the
    ...    control plane's own IPv6 session entity is part 2's, the
    ...    driver's programming of the same entry is unit tested.
    Stage IPv6 Session In VPP    ${up1}    ${client-mac}    ${client-ll}    ${client-ip6}    ${client-pd}    ${virtual-mac}
    Stage IPv6 Session In VPP    ${up2}    ${client-mac}    ${client-ll}    ${client-ip6}    ${client-pd}    ${virtual-mac}

The Circuit's RA Is On The Bridge At The Interval With The Configured Content
    [Documentation]    rfc4861 4.2, 6.2.3 and 6.2.4 (DH6-305, DH6-306,
    ...    DH6-308, DH6-351, DH6-355, DH6-356), rfc8106 5.1 and 5.2
    ...    (DH6-437, DH6-440): the active member advertises on the
    ...    circuit with a listener, from the virtual MAC's link-local
    ...    with hop limit 255, M and O set, Cur Hop Limit 64, Router
    ...    Lifetime 18 (3 x the interval), the MTU option 1500, RDNSS and
    ...    DNSSL with lifetime 3 x the interval, the source link-layer
    ...    option the virtual MAC, no prefix option (ADR 0041 point 3);
    ...    two RAs at most the interval apart within three intervals.
    ${ras} =    Client Listens For RAs    ${subscribers}    eth1    ${client-mac}    ${${ra-interval} * 3}
    ${n} =    Get Length    ${ras}
    Should Be True    ${n} >= 2    ${n} RAs in ${${ra-interval} * 3}s: ${ras}
    ${ra} =    Get From List    ${ras}    -1
    Reply Should Be An RA    ${ra}    ${virtual-mac}
    Should Be Equal    ${ra}[src]    ${gateway6-ll}    RA source ${ra}[src]
    Should Be Equal As Integers    ${ra}[cur_hop_limit]    64
    Should Be Equal As Integers    ${ra}[router_lifetime]    ${${ra-interval} * 3}
    Should Be Equal As Integers    ${ra}[mtu]    1500
    Should Be Equal    ${ra}[rdnss][0]    2001:db8::53
    Should Be Equal As Integers    ${ra}[rdnss_lifetime]    ${${ra-interval} * 3}
    Should Be Equal    ${ra}[dnssl][0]    lab.example
    Should Be Empty    ${ra}[prefixes]    an IPoE circuit advertised a prefix: ${ra}[prefixes]
    ${gap} =    Evaluate    $ras[-1]['time'] - $ras[-2]['time']
    Should Be True    ${gap} <= ${ra-interval} + 1    RAs ${gap}s apart with interval ${ra-interval}

An RS Is Answered Within Half A Second And Unicast To The Solicitor
    [Documentation]    rfc4861 6.2.6 (DH6-361, DH6-362): the answer comes
    ...    after a random delay of at most MAX_RA_DELAY_TIME (0.5 s),
    ...    unicast to the solicitor that gave its link-layer address
    ...    (ADR 0041 point 2).
    ${ra} =    Client Router Solicitation    ${subscribers}    eth1    ${client-mac}
    Reply Should Be An RA    ${ra}    ${virtual-mac}
    Should Be Equal    ${ra}[dst_mac]    ${client-mac}    the RS answer was not unicast to the solicitor
    Should Be Equal    ${ra}[dst]    ${client-ll}
    Should Be True    ${ra}[delay] <= 0.7    the RS was answered after ${ra}[delay]s

An NS For The Gateway's Link-Local And Global Is Answered By The Active Member Only
    [Documentation]    TR-459 6.2.2, R-110 (DH6-289, DH6-292, DH6-293);
    ...    rfc4861 7.2.4 (DH6-393 to DH6-396): the bridge's entry for the
    ...    virtual MAC is deleted before each NS so it floods to both
    ...    members; one NA per NS with R, S and O set and the virtual
    ...    MAC, for the link-local the group derived (ADR 0041 point 4)
    ...    and the global gateway alike; the backup's dropped count moves.
    ${replied0}    ${backup0} =    SRG NA Replied In VPP    ${up2}
    FOR    ${target}    IN    ${gateway6-ll}    ${gateway6}
        Forget MAC On Bridge    acc-up1    ${virtual-mac}
        ${na} =    Client Neighbor Solicitation    ${subscribers}    eth1    ${client-mac}    ${target}    --multicast
        Reply Should Be An NA For    ${na}    ${target}    ${virtual-mac}
        Should Be Equal    ${na}[src]    ${target}    the NA was not sourced from the targeted address
    END
    ${replied}    ${backup} =    SRG NA Replied In VPP    ${up2}
    Should Be True    ${backup} > ${backup0}    the backup member saw no flooded NS (${backup})
    Should Be Equal As Integers    ${replied}    ${replied0}    the backup member answered an NS
    ${replied}    ${backup} =    SRG NA Replied In VPP    ${up1}
    Should Be True    ${replied} >= 2    the active member answered ${replied} NS

An Echo From The Subscriber's Link-Local To The Gateway's Is Answered
    [Documentation]    rfc4443 4.2 (osvbng #1043): a CPE tests its
    ...    default router by pinging the address its Router
    ...    Advertisements come from, and one whose WAN holds a
    ...    link-local alone does it from that. The reply leaves through
    ...    the session, by the route to the client's link-local in the
    ...    circuit's link-local table: from the gateway's link-local and
    ...    the virtual MAC, to the client's. Unanswered, the reply met a
    ...    glean that solicits a client whose advertisements are dropped.
    Gateway Link-Local Answers The Subscriber's Echo

A DAD NS For The Gateway Is Defended
    [Documentation]    rfc4862 5.4.3 and 5.4.5 (DH6-427, DH6-428): a probe
    ...    from the unspecified address for the gateway's address is
    ...    answered to all-nodes with S=0, so a CPE never takes the
    ...    gateway's address (DH6-396).
    ${na} =    Client Neighbor Solicitation    ${subscribers}    eth1    ${client-mac}    ${gateway6}    --dad
    Reply Should Be An NA For    ${na}    ${gateway6}    ${virtual-mac}    ${False}
    Should Be Equal    ${na}[dst]    ff02::1    the DAD defence was not multicast to all-nodes

An NS For A Subscriber Address Is Unanswered
    [Documentation]    rfc4861 7.2.3 and 7.2.8 (DH6-389, DH6-408): no
    ...    proxy ND; the session is the neighbor entry and a subscriber's
    ...    address is reached through it. Dropped and counted.
    ${dropped0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    NS for a target that is not a gateway, dropped
    ${na} =    Client Neighbor Solicitation    ${subscribers}    eth1    ${client-mac}    ${client-ip6}    --multicast
    Reply Should Be Silence    ${na}
    ${dropped} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    NS for a target that is not a gateway, dropped
    Should Be True    ${dropped} > ${dropped0}    the NS for a subscriber address was not counted

An RA From The Subscriber Side Is Dropped And Counted
    [Documentation]    rfc8106 7.2, rfc6104 (DH6-445; ADR 0041 point 7):
    ...    the RA guard. The rogue RA is dropped at the ND node on both
    ...    members and the circuit's own RA keeps its content.
    ${guard0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    RA or redirect from the subscriber side, dropped
    Client Sends A Rogue RA    ${subscribers}    eth1    ${client-mac}
    Wait Until Keyword Succeeds    10s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-srg-nd    RA or redirect from the subscriber side, dropped    ${guard0}

IPv6 Upstream From The Address And From The Delegated Prefix Is Forwarded And Counted
    [Documentation]    ADR 0042 point 3 (rfc8987 R-3 as DH6-208; rfc7084
    ...    WAA-9 as DH6-462): the circuit's FIB admits the session's /128
    ...    and any address inside its delegated prefix with the session's
    ...    MAC, counted on the session, both on the active member.
    ${rx0} =    IPoE Sessions RX6 Packets    ${up1}
    Client Sends IPv6    ${subscribers}    eth1    ${client-mac}    ${client-ip6}    ${far-ipv6}    20    50
    Wait Until Keyword Succeeds    5s    0.5s    IPoE Sessions RX6 Packets Exceed    ${up1}    ${rx0}
    ${rx1} =    IPoE Sessions RX6 Packets    ${up1}
    Should Be True    ${rx1} >= ${rx0} + 20    ${rx1} counted after 20 from the address (was ${rx0})
    Client Sends IPv6    ${subscribers}    eth1    ${client-mac}    ${client-pd-host}    ${far-ipv6}    20    50
    Wait Until Keyword Succeeds    5s    0.5s    IPoE Sessions RX6 Packets Exceed    ${up1}    ${rx1}
    ${rx2} =    IPoE Sessions RX6 Packets    ${up1}
    Should Be True    ${rx2} >= ${rx1} + 20    ${rx2} counted after 20 from the delegated prefix (was ${rx1})

A Spoofed IPv6 Source Is Dropped And Counted
    [Documentation]    TR-459 6.8.1.5, BCP 38 (ADR 0042 point 3): a global
    ...    source that names no session on the circuit is dropped at the
    ...    input node and counted; the session's counter stands still.
    ${rx0} =    IPoE Session RX6 Packets In VPP    ${up1}    ${client-ip6}
    ${spoof0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input6    no_session
    Client Sends IPv6    ${subscribers}    eth1    ${client-mac}    2001:db8:1::200    ${far-ipv6}    10    50
    Wait Until Keyword Succeeds    10s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-ipoe-input6    no_session    ${spoof0}
    ${rx1} =    IPoE Session RX6 Packets In VPP    ${up1}    ${client-ip6}
    Should Be Equal As Integers    ${rx1}    ${rx0}    a spoofed source was counted on the staged session (the blaster sessions forward their own IPv6 meanwhile)

A Link-Local Source To A Global Destination Is Dropped
    [Documentation]    rfc4291 2.5.6 (ADR 0042 point 3): a router never
    ...    forwards a link-local source off the link; the input node
    ...    drops and counts it where it passes the same source to the
    ...    link (the RS and NS above).
    ${off0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-ipoe-input6    off_link
    Client Sends IPv6    ${subscribers}    eth1    ${client-mac}    ${client-ll}    ${far-ipv6}    10    50
    Wait Until Keyword Succeeds    10s    1s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-ipoe-input6    off_link    ${off0}

# --- Switchover to up2 ---

The Active Member's Dataplane Restart Is Refused
    [Documentation]    ADR 0049 point 3 (DPR-2): up1 reports the group
    ...    active, so the operator's restart without the
    ...    acknowledgement is FailedPrecondition and VPP is untouched;
    ...    the procedure moves the group away first.
    ${pid} =    VPP PID    ${up1}
    Invoke Action Should Fail    ${cp}    /user-planes/user-plane[name=up-lab-1]/restart-dataplane    FailedPrecondition
    ${same} =    VPP PID    ${up1}
    Should Be Equal    ${same}    ${pid}    a refused restart restarted VPP

Switchover To up2 Announces The Sessions And Moves The Core's Path
    [Documentation]    ADR 0037 (SRG-22): the new active announces the
    ...    group's gateway on each of the three encapsulations as an
    ...    rfc5227 ARP Announcement from the virtual MAC the instant its
    ...    group reads active in bng_srg. ADR 0038 point 6 (RT-3): the
    ...    members update their network lines in place and the core's
    ...    best path moves to up2 within the budget, so the downstream
    ...    is counted on up2 and no subscriber lost more than a second
    ...    in either direction.
    Sleep    10s    traffic before the move, the baseline its loss is measured from
    ${up}    ${down} =    Loss Of Every Session
    Set Suite Variable    ${loss-before-move}    ${up}
    Set Suite Variable    ${downstream-before-move}    ${down}
    Activate Member And Time The Move    ${up2}    ${CURDIR}/config/cp/active-up2.json    2

Switchover To up2 Activates The New Member First
    [Documentation]    SRG-16 (4.5.47.2): up2 reports ACTIVE before up1
    ...    is told BACKUP.
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For Log Line    ${up2}    "msg":"srg announced"    10s    "entries":${announce-entries}
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s

Every Session's Forwarding Member Moves With The Switchover
    [Documentation]    OS-28 (ADR 0044 point 6): forwarding-member is the
    ...    one leaf of each entry the switchover changes; the ON_CHANGE
    ...    watch opened before the move carries one update per session
    ...    naming up-lab-2, and a Get agrees. Nothing else of the entry
    ...    moved: the addresses and the group are what they were.
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${session-count}
    Every Subscriber Should Read    ${cp}    resilience-group    srg-1
    Every Subscriber Should Read    ${cp}    status    ESTABLISHED
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    srg    forwarding-member    up-lab-2    ${session-count}

The Members' Operational State Moves With The Switchover
    [Documentation]    OS-27 (ADR 0044 points 3 and 6): each member's
    ...    operational-state in the group is what it last reported, the
    ...    requested state what the CP placed, and the watch opened on
    ...    the groups before the move carries each member's update in
    ...    the 4.5.47.2 order, up2 ACTIVE before up1 BACKUP.
    Wait For Member State    ${cp}    up-lab-2    ACTIVE
    Wait For Member State    ${cp}    up-lab-1    BACKUP
    Member Leaf Should Be    ${cp}    up-lab-2    requested-state    ACTIVE
    Member Leaf Should Be    ${cp}    up-lab-1    requested-state    BACKUP
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-2
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    members    operational-state    ACTIVE    2
    ${up2-active} =    Watch First Update Of    members    member[user-plane=up-lab-2]    operational-state    ACTIVE
    ${up1-backup} =    Watch First Update Of    members    member[user-plane=up-lab-1]    operational-state    BACKUP
    Should Be True    ${up2-active} >= 0 and ${up1-backup} >= 0    the watch missed a member's move (${up2-active}, ${up1-backup})
    Should Be True    ${up2-active} < ${up1-backup}    up1 reported BACKUP before up2 reported ACTIVE (4.5.47.2)

The CLI Shows The Group's Members
    [Documentation]    OS-37 (ADR 0044 point 10): the product's CLI
    ...    prints the srg view as one row per member of each group, the
    ...    requested and operational states the tree carries through
    ...    gnmic, here up2 ACTIVE and up1 BACKUP after the move; the
    ...    move back is read the same way below.
    CLI Members Should Match The Tree    ${cp}    up-lab-2    up-lab-1

Traffic Crosses up2 While It Is Active
    [Documentation]    The access port's receive counter on up2 moves
    ...    (3 sessions at 10 pps upstream for 15 s): the bridge moved
    ...    the virtual MAC on the announce and the core sends the
    ...    downstream to up2, so no subscriber lost more than a second
    ...    of traffic across the move.
    ${before} =    Access RX Frames    ${up2}
    Sleep    15s    the 15 s up2's access frames are counted over
    ${after} =    Access RX Frames    ${up2}
    ${delta} =    Evaluate    ${after} - ${before}
    Log    up2 access rx while active: ${delta} frames    console=yes
    Should Be True    ${delta} >= 300    traffic did not move to up2 (${delta} frames)
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

A Circuit Joining And Leaving The Active Group Keeps Its Virtual MAC
    [Documentation]    ADR 0047 (rule 12): a spare circuit on the
    ...    group's port, added and then removed while up2 carries the
    ...    sessions, changes the group in place on both members; the
    ...    virtual MAC never leaves up2's port and the sessions lose no
    ...    more than they did across the move.
    A Circuit Joins And Leaves The Group In Place    ${cp}    up-lab-2    up-lab-1
    ...    ${CURDIR}/config/cp/spare-circuit.json    /access/circuits/circuit[id=ac-spare]
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

The Core Follows The Move To up2
    [Documentation]    RT-3, RT-5: up2 now advertises with the active
    ...    policy and up1 with the backup policy; the core's route points
    ...    at up2 and both members' rendered files match what FRR runs
    ...    after the in-place flip (ADR 0038 point 6).
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up2}    200
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    50
    Core Route Should Be Via    ${core}    ${pool}    10.100.2.1
    FOR    ${prefix}    IN    ${pool6}    ${pd-pool}
        Core Best Path Should Be From    ${core}    ${prefix}    ${lo-up2}
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up2}    200
        Core Path From Should Have Local Preference    ${core}    ${prefix}    ${lo-up1}    50
        Core Route Should Be Via    ${core}    ${prefix}    ${uplink6-up2}
    END
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

The Gateway Answers A Ping From up2 Only
    [Documentation]    The refusal follows the group's state (rule 10):
    ...    up2 answers now and up1, backup, refuses.
    Gateway Pings Are Answered By The Active Alone    ${up2}    ${up1}    up-lab-1    acc-up2

The Gateway's Link-Local Answers The Subscriber's Echo Through up2
    [Documentation]    osvbng #1043 after the move (rule 10): the route
    ...    to the client's link-local is on every member, and the member
    ...    that is active now answers.
    Gateway Link-Local Answers The Subscriber's Echo

Renewals Arrive Through up2 And Are Acked From The Same Lease
    [Documentation]    DH4-29 (rfc2131 4.4.5, ADR 0028): the 60 s lease
    ...    renews at T1 (15 s) as a unicast to the server identifier,
    ...    which is the group's gateway on every member; after the
    ...    move the renewal is punted through up2 and the CP ACKs it
    ...    with the address the subscriber already holds, nothing
    ...    re-established. The old member punts nothing once backup.
    ${through-up1} =    Punts Through    ${cp}    up-lab-1
    ${through-up2} =    Punts Through    ${cp}    up-lab-2
    ${acks} =    Count Log Lines    ${cp}    "msg":"dhcp reply","type":5
    ${replies6} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"reply"
    ${advertises} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"advertise"
    Wait Until Keyword Succeeds    30s    1s
    ...    Punts Through Exceed    ${cp}    up-lab-2    ${through-up2}
    Wait For New Log Line    ${cp}    "msg":"dhcp reply","type":5    ${acks}    30s
    # The IPv6 twin (DH6-110, ADR 0040 point 4): the Renew at T1 names
    # the configured DUID-EN, identical on every member, and is
    # answered from the same arms with no new Advertise or Solicit.
    Wait For New Log Line    ${cp}    "msg":"dhcpv6 reply","type":"reply"    ${replies6}    30s
    ${advertises-after} =    Count Log Lines    ${cp}    "msg":"dhcpv6 reply","type":"advertise"
    Should Be Equal As Integers    ${advertises-after}    ${advertises}    a subscriber solicited again across the move
    ${after-up1} =    Punts Through    ${cp}    up-lab-1
    Should Be Equal As Integers    ${after-up1}    ${through-up1}    up1 punted while backup
    Sessions In VPP Should Be    ${up2}    ${session-count}
    IPv6 Sessions In VPP Should Be    ${up2}    ${session-count}
    Verify No Session Flaps    ${subscribers}
    ${naks} =    Count Log Lines    ${cp}    "msg":"dhcp nak"
    Should Be Equal As Integers    ${naks}    0    a renewal was NAKed across the move

The Drained Member's Dataplane Restarts Without Touching The Sessions
    [Documentation]    ADR 0049 point 8 (DPR-7, DPR-8), ADR 0022 point 3:
    ...    with the group on up2, up1 forwards nothing and the restart
    ...    needs no acknowledgement. A new VPP on up1, the action's
    ...    answer the new epoch, every session back in up1's VPP from
    ...    the mirror with the group backup, and no subscriber lost
    ...    more than it did across the move; the switchover back below
    ...    runs onto the restarted member.
    ${pid} =    VPP PID    ${up1}
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    ${out} =    Invoke Action    ${cp}    /user-planes/user-plane[name=up-lab-1]/restart-dataplane    {"message": "drained restart"}
    ${new} =    VPP PID    ${up1}
    Should Not Be Equal    ${new}    ${pid}    the action did not start a new VPP on up1
    Wait For New Dataplane Epoch    ${up1}    ${epochs}    60s
    ${epoch} =    State Leaf    ${cp}    /user-planes/user-plane[name=up-lab-1]/state/dataplane-epoch
    Should Be Equal As Integers    ${out}[dataplane-epoch]    ${epoch}
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Sleep    5s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}

# --- Switchover back to up1 ---

Switchover Back To up1 Announces The Sessions And Moves The Core's Path
    [Documentation]    ADR 0037 and ADR 0038 point 6 in the other
    ...    direction (rule 10): up1's group leaves backup, its announce
    ...    moves the virtual MAC back, its network line goes back to
    ...    the active policy and the core's best path follows within
    ...    the budget.
    ${up}    ${down} =    Loss Of Every Session
    Set Suite Variable    ${loss-before-move}    ${up}
    Set Suite Variable    ${downstream-before-move}    ${down}
    Activate Member And Time The Move    ${up1}    ${CURDIR}/config/cp/active-up1.json    1

Switchover Back To up1
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For Log Line    ${up1}    "msg":"srg announced"    10s    "entries":${announce-entries}
    Sleep    10s    traffic after the move, so a loss that came with it is in the count
    Loss Since The Move Should Be Within A Second    ${loss-before-move}    ${downstream-before-move}
    Verify No Session Flaps    ${subscribers}
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up2}    50
    Core Route Should Be Via    ${core}    ${pool}    10.100.1.1
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}

The Gateway Answers A Ping From up1 Only Again
    Gateway Pings Are Answered By The Active Alone    ${up1}    ${up2}    up-lab-2    acc-up1

Every Session's Forwarding Member Moves Back
    [Documentation]    OS-28, OS-40 in the other direction (rule 10): the
    ...    leaf names up-lab-1 again on every session, and the watch saw
    ...    the move each way (the initial updates named up-lab-1 once per
    ...    session already, so the second move doubles that count).
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}
    ${back} =    Evaluate    ${session-count} * 2
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    srg    forwarding-member    up-lab-1    ${back}
    ${lines} =    Stop gNMI Watch    srg    ${watch}
    Log Many    @{lines}

The Members' Operational State Moves Back
    [Documentation]    OS-27 in the other direction (rule 10): up1
    ...    ACTIVE and up2 BACKUP again on the members, the watch saw
    ...    both moves in order.
    Wait For Member State    ${cp}    up-lab-1    ACTIVE
    Wait For Member State    ${cp}    up-lab-2    BACKUP
    ${active} =    Group Active Member    ${cp}
    Should Be Equal    ${active}    up-lab-1
    Wait Until Keyword Succeeds    30s    1s
    ...    Watch Should Have Updates Of Leaf With Value    members    operational-state    BACKUP    2
    ${lines} =    Stop gNMI Watch    members    ${members-watch}
    Log Many    @{lines}
    ${up1-active} =    Evaluate    max(i for i, l in enumerate($lines) if 'member[user-plane=up-lab-1]' in l and '/operational-state ' in l and l.endswith(' "ACTIVE"'))
    ${up2-backup} =    Evaluate    max(i for i, l in enumerate($lines) if 'member[user-plane=up-lab-2]' in l and '/operational-state ' in l and l.endswith(' "BACKUP"'))
    Should Be True    ${up1-active} < ${up2-backup}    up2 reported BACKUP before up1 reported ACTIVE on the way back (4.5.47.2)
    CLI Members Should Match The Tree    ${cp}    up-lab-1    up-lab-2

The Announce Action Sends The Group's Announcement
    [Documentation]    ADR 0044 point 8, ADR 0037 (rule 10): with the
    ...    group active on up1 and backup on up2, the group's announce
    ...    action answers announced-to up-lab-1 alone; up1 re-announces
    ...    as at its activation (the same entry count, the agent
    ...    logging it as the operator's action) and the bridge carries the rfc5227 ARP
    ...    Announcement of the gateway from the virtual MAC once per
    ...    encapsulation; up2, backup, announces nothing.
    ${announced1} =    SRG Announced In VPP    ${up1}
    ${announced2} =    SRG Announced In VPP    ${up2}
    ${lines} =    Count Log Lines    ${up1}    "msg":"srg announce done"
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${capture-file} =    Set Variable    ${out-dir}/${lab-name}-announce-action.pcap.txt
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${virtual-mac} and ether dst ff:ff:ff:ff:ff:ff    ${capture-file}
    ${out} =    Invoke Action    ${cp}    /access/resilience-groups/resilience-group[name=srg-1]/announce    {"message": "lab re-announce"}
    Should Be Equal    ${out}[announced-to]    ${{ ['up-lab-1'] }}
    Wait For New Log Line    ${up1}    "msg":"srg announce done"    ${lines}    10s
    ${line} =    Last Log Line    ${up1}    "msg":"srg announced"
    Should Contain    ${line}    "entries":${announce-entries}    the operator's announce went to another entry count: ${line}
    Sleep    2s    tcpdump hands on what the bridge carried within its buffer's second, and the capture is read after it
    ${frames} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    ${times} =    ARP Announcement Times In Capture    ${frames}    ${virtual-mac}    ${gateway}
    Length Should Be    ${times}    ${session-count}    one ARP Announcement of the gateway per encapsulation
    ${after1} =    SRG Announced In VPP    ${up1}
    ${after2} =    SRG Announced In VPP    ${up2}
    Should Be True    ${after1} > ${announced1}    up1's bng_srg counted no announce
    Should Be Equal As Integers    ${after2}    ${announced2}    up2 announced while backup
    Log Line Present    ${cp}    "msg":"action"    "target":"/access/resilience-groups/resilience-group[name=srg-1]/announce"

The CLI's Announce Sends The Group's Announcement
    [Documentation]    OS-37: `osvbng announce srg-1` is the same action
    ...    over the same RPC: it answers announced-to up-lab-1, up1
    ...    re-announces as the operator's, and the CP's audit line
    ...    carries the CLI's message.
    ${lines} =    Count Log Lines    ${up1}    "msg":"srg announce done"
    ${out} =    CLI Action    ${cp}    announce    srg-1
    Should Be Equal    ${out}[announced-to]    up-lab-1
    Wait For New Log Line    ${up1}    "msg":"srg announce done"    ${lines}    10s
    Log Line Present    ${cp}    "msg":"action"    "target":"/access/resilience-groups/resilience-group[name=srg-1]/announce","input":"{\\"message\\":\\"lab\\"}"

The srg And errors Shows Answer On osvbng-show
    [Documentation]    OS-39 (ADR 0044 point 5, ADR 0038 point 8): the
    ...    srg show is bng_srg's own row per member, the group active
    ...    on up1 with its virtual MAC, its gateways and the announce
    ...    and ARP counters the moves above left, backup on up2 with
    ...    the ARP requests it dropped while backup; the errors show is
    ...    the stats segment's node counters with the full reason text,
    ...    the RA guard's row among them, nothing at zero.
    ${row} =    SRG Show Row    ${cp}    up-lab-1
    Should Be True    ${row}[active]    srg-1 is not active on up1: ${row}
    Should Be Equal    ${row}[virtual_mac]    ${virtual-mac}
    Should Be True    ${row}[gateways] >= 2 and ${row}[interfaces] >= 1    ${row}
    Should Be True    ${row}[announced] >= 1 and ${row}[arp_replied] >= 1    up1 announced ${row}[announced] times and replied ${row}[arp_replied] ARP requests
    ${row} =    SRG Show Row    ${cp}    up-lab-2
    Should Be True    not ${row}[active]    srg-1 is not backup on up2: ${row}
    Should Be True    ${row}[arp_dropped_backup] >= 1    up2 dropped no ARP request while backup: ${row}
    ${rows} =    Show    ${cp}    errors    up-lab-1
    Should Not Be Empty    ${rows}
    FOR    ${r}    IN    @{rows}
        Should Be True    ${r}[count] > 0    a zero row in the errors show: ${r}
        Should Not Be Empty    ${r}[node]
        Should Not Be Empty    ${r}[reason]
    END
    ${guard} =    Show Rows Matching    ${rows}    node    bng-srg-nd    reason    RA or redirect from the subscriber side, dropped
    Should Not Be Empty    ${guard}    the RA guard's row is not in the errors show
    ${n} =    VPP Node Error Count    ${cp}    up-lab-1    bng-srg-nd    RA or redirect from the subscriber side, dropped
    Should Be Equal As Integers    ${n}    ${guard}[0][count]

# --- Advertise-when-backup cleared ---

Without Advertise-When-Backup The Backup's Path Is Absent
    [Documentation]    RT-5 (6.7.6 Table 49, 6.9.17): with the group's
    ...    Route Advertisement State flag cleared, a backup member
    ...    advertises nothing; the backup's network line leaves by
    ...    frr-reload on up2 and the core keeps the active's path alone.
    ...    The sessions are untouched (a hitless change).
    ${reloads} =    Count Log Lines    ${up2}    "msg":"routing configuration reloaded"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/no-backup-advertise.json
    Wait For New Log Line    ${up2}    "msg":"routing configuration reloaded"    ${reloads}    30s
    Wait Until Keyword Succeeds    15s    1s
    ...    Core Path Count Should Be    ${core}    ${pool}    1
    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    Verify No Session Flaps    ${subscribers}

# --- VPP kill on the backup member ---

VPP Killed On The Backup Comes Back As Backup With Its Routes
    [Documentation]    The Srg is a mirrored entity like any other: the
    ...    relaunched dataplane is reprogrammed as BACKUP with its
    ...    sessions, and the CP's audit of it comes back clean. ADR
    ...    0038 point 10: FRR is not restarted; the mirror pairs return
    ...    with the new VPP life, OSPF re-forms and the core's routes
    ...    are back in the member's VPP table.
    ${pid} =    VPP PID    ${up2}
    ${bgpd} =    FRR Daemon PID    ${up2}    bgpd
    ${epochs} =    Count Log Lines    ${up2}    dataplane epoch started
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Kill VPP    ${up2}
    Wait For New Dataplane Epoch    ${up2}    ${epochs}
    ${new} =    VPP PID    ${up2}
    Should Not Be Equal    ${new}    ${pid}    VPP pid unchanged
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait For New Audit Clean    ${cp}    ${audits}
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait Until Keyword Succeeds    60s    1s
    ...    UP FIB Should Contain    ${up2}    ${blaster-net}
    Wait For Core BGP Peer Established    ${core}    ${lo-up2}
    ${after} =    FRR Daemon PID    ${up2}    bgpd
    Should Be Equal    ${after}    ${bgpd}    bgpd was restarted across the dataplane epoch

# --- Port failure: the member acts first, the CP decides who serves ---

Active Member Holds Its Group Backup When Its Port Fails And Needs No CP
    [Documentation]    TR-459 4.4.7 second paragraph (RT-7, SRG-14; ADR
    ...    0038 point 9), with promote-on-port-down cleared so nothing
    ...    but the member acts: up1's access link is taken down on the
    ...    bridge. up1 reports the port down and the group BACKUP/DOWN
    ...    at once (R-35, R-117, 6.9.18), bng_srg holds the group backup
    ...    and the pool leaves the core (advertise-when-backup is off
    ...    since the earlier case, so the withdraw is complete), while
    ...    the CP changes nothing. The link back, up1 is active again by
    ...    itself, announces (ADR 0037) and advertises the pool again.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/promote-off.json
    Wait For Log Line    ${cp}    "msg":"component converged","component":"access"    30s
    ${promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    ${announced} =    Count Log Lines    ${up1}    "msg":"srg announced"
    Set Bridge Port Link    acc-up1    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    20s
    SRG Condition Should Be    ${cp}    up-lab-1    DOWN
    ${detail} =    Member Leaf    ${cp}    up-lab-1    detail
    Should Contain    ${detail}    access0    the member's detail does not name the port: "${detail}"
    Port Link Should Be    ${cp}    up-lab-1    core0    up
    SRG Show State Should Be    ${cp}    up-lab-1    backup
    Wait For Log Line    ${up1}    "msg":"srg follows its logical port"    10s    "active":false
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Path Count Should Be    ${core}    ${pool}    0
    SRG State Should Be    ${cp}    up-lab-2    BACKUP
    ${after} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    Should Be Equal As Integers    ${after}    ${promoted}    the CP promoted with promote-on-port-down cleared
    Set Bridge Port Link    acc-up1    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE    20s
    SRG Condition Should Be    ${cp}    up-lab-1    UP
    ${detail} =    Member Leaf    ${cp}    up-lab-1    detail
    Should Be Equal    ${detail}    ${EMPTY}    a detail stayed on the member after its port returned: "${detail}"
    SRG Show State Should Be    ${cp}    up-lab-1    active
    Wait For New Log Line    ${up1}    "msg":"srg announced"    ${announced}    10s
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up1}    200
    FRR Reload Delta Should Be Empty    ${up1}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}
    Verify No Session Flaps    ${subscribers}

The CP Promotes The Healthy Member When The Active Member Reports Its Port Down
    [Documentation]    TR-459 4.4.7 and 4.5.47.4 at the CP (ADR 0038
    ...    point 9), promote-on-port-down set again: up1's access link
    ...    down, up1 reports the port and flips first (its port report,
    ...    R-117, and its own flip precede the CP's generation; the
    ...    BACKUP/DOWN report follows the flip), then the CP commits
    ...    active-member to up2 as a generation of its own and
    ...    the 4.5.47.2 switchover runs from it: up2 announces and
    ...    advertises, the core's best path follows and the sessions
    ...    flow through up2. up1's link returning does not revert the
    ...    choice.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/promote-on.json
    ${converged} =    Count Log Lines    ${cp}    "msg":"component converged","component":"access"
    ${promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    ${downs} =    Count Log Lines    ${cp}    "logical_up":"up-lab-1"    access0=down
    ${rx0} =    IPoE Sessions RX Packets    ${up2}
    ${tx0} =    IPoE Sessions TX Packets    ${up2}
    Set Bridge Port Link    acc-up1    down
    Wait For New Log Line    ${cp}    "msg":"promoted on port down"    ${promoted}    10s
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    20s
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    20s
    ${followed} =    Last Log Line    ${up1}    "msg":"srg follows its logical port"    "active":false
    ${t-follow} =    Log Line Time    ${followed}
    ${first-down} =    Evaluate    ${downs} + 1
    ${reported} =    Log Line Number    ${cp}    "logical_up":"up-lab-1"    ${first-down}    access0=down
    ${t-report} =    Log Line Time    ${reported}
    ${promote} =    Last Log Line    ${cp}    "msg":"promoted on port down"
    ${t-promote} =    Log Line Time    ${promote}
    Log    up1 followed its port at ${t-follow}, the CP logged its port report at ${t-report} and promoted up2 at ${t-promote}    console=yes
    Should Be True    ${t-follow} <= ${t-promote}    up1 flipped after the CP promoted (${t-follow} vs ${t-promote})
    Should Be True    ${t-report} <= ${t-promote}    the CP promoted before up1's port report (${t-report} vs ${t-promote})
    Wait For SRG Condition    ${cp}    up-lab-1    UP
    Should Contain    ${promote}    "active_member":"up-lab-2"
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up2}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo-up2}    200
    Core Route Should Be Via    ${core}    ${pool}    10.100.2.1
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions RX Packets Exceed    ${up2}    ${rx0}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions TX Packets Exceed    ${up2}    ${tx0}
    Wait For New Log Line    ${cp}    "msg":"component converged","component":"access"    ${converged}    30s
    Set Bridge Port Link    acc-up1    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up
    Sleep    3s    three seconds in which the group must not move back: there is nothing to wait for
    SRG State Should Be    ${cp}    up-lab-1    BACKUP
    SRG State Should Be    ${cp}    up-lab-2    ACTIVE
    ${after} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    Should Be True    ${after} == ${promoted} + 1    the CP promoted ${after} times in all, expected one more than ${promoted}
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    Verify No Session Flaps    ${subscribers}

# --- Track Logical Port: the members decide ---

Under Track Logical Port The Members Swap On Their Ports Alone
    [Documentation]    TR-459 4.5.47.3, 4.5.47.4 and the 6.7.6 Table 49
    ...    rules (RT-10, SRG-19; ADR 0038 point 9): the group is set to
    ...    track-logical-port with up1's access link down and up2's up,
    ...    so up2 finds itself active and up1 backup (4.5.47.3 steps 2
    ...    and 6, Up-backup). The bridge ports are then swapped in both
    ...    orders, down then up and up then down, and the members swap
    ...    with no CP action: no generation is committed and nothing is
    ...    promoted; the core's best path and the traffic follow the
    ...    member whose port is up. The access network must bring up
    ...    one member's port at a time (6.7.6: the members are assumed
    ...    linked by an active-backup connection on the access side):
    ...    in the up-then-down order both members are active until the
    ...    other port goes, the documented requirement, not a defect.
    Set Bridge Port Link    acc-up1    down
    Wait For Port Link    ${cp}    up-lab-1    access0    down
    ${converged} =    Count Log Lines    ${cp}    "msg":"component converged","component":"access"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/track-on.json
    Wait For New Log Line    ${cp}    "msg":"component converged","component":"access"    ${converged}    30s
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    20s
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    20s
    SRG Condition Should Be    ${cp}    up-lab-1    UP
    ${generations} =    Count Log Lines    ${cp}    "msg":"component converged","component":"access"
    ${promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    # Down, then up: up2 withdraws on its port, up1 takes over on its.
    Set Bridge Port Link    acc-up2    down
    Wait For SRG State    ${cp}    up-lab-2    BACKUP    20s
    SRG Condition Should Be    ${cp}    up-lab-2    UP
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Path Count Should Be    ${core}    ${pool}    0
    Set Bridge Port Link    acc-up1    up
    Tracked Member Takes Over    ${up1}    up-lab-1    ${lo-up1}    10.100.1.1
    # Up, then down: both ports up means both members active until the
    # access network takes one away.
    Set Bridge Port Link    acc-up2    up
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE    20s
    SRG State Should Be    ${cp}    up-lab-1    ACTIVE
    Set Bridge Port Link    acc-up1    down
    Wait For SRG State    ${cp}    up-lab-1    BACKUP    20s
    Tracked Member Takes Over    ${up2}    up-lab-2    ${lo-up2}    10.100.2.1
    ${after-generations} =    Count Log Lines    ${cp}    "msg":"component converged","component":"access"
    ${after-promoted} =    Count Log Lines    ${cp}    "msg":"promoted on port down"
    Should Be Equal As Integers    ${after-generations}    ${generations}    the CP committed a generation during the tracked swaps
    Should Be Equal As Integers    ${after-promoted}    ${promoted}    the CP promoted during the tracked swaps
    FRR Reload Delta Should Be Empty    ${up1}
    FRR Reload Delta Should Be Empty    ${up2}
    Verify No Session Flaps    ${subscribers}

Tracking Off Hands The Group Back To The CP
    [Documentation]    track-logical-port cleared with active-member
    ...    up2 (where the members left it): up2 stays active, up1 is
    ...    requested backup and its port returning changes nothing.
    ${converged} =    Count Log Lines    ${cp}    "msg":"component converged","component":"access"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/track-off.json
    Wait For New Log Line    ${cp}    "msg":"component converged","component":"access"    ${converged}    30s
    Set Bridge Port Link    acc-up1    up
    Wait For Port Link    ${cp}    up-lab-1    access0    up
    Sleep    3s    three seconds in which the group must not move back: there is nothing to wait for
    SRG State Should Be    ${cp}    up-lab-1    BACKUP
    SRG State Should Be    ${cp}    up-lab-2    ACTIVE
    Verify No Session Flaps    ${subscribers}

# --- The whole run ---

No Session Flapped And Every Flow Is Verified
    Verify No Session Flaps    ${subscribers}
    Verify Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated across the moves

# --- Admission with a member away (#366) ---

Subscribers Are Admitted With The Backup Stopped
    [Documentation]    ADR 0036 point 6 and ADR 0040 point 11 as amended
    ...    2026-11-10 (SGA-1 to SGA-3; TR-459 4.5.47.1, R-174): the
    ...    group is active on up2 and up1 is its backup. up1 is stopped
    ...    dead and the CP declares its association down; the three
    ...    dual-stack subscribers then come online through up2 alone,
    ...    each DISCOVER and Solicit admitted with the absent member
    ...    logged by name and none refused, and forward.
    Wait For Sessions Gone From VPP    ${up1}
    Wait For Sessions Gone From VPP    ${up2}
    Wait For IPv6 Sessions Gone From VPP    ${up2}
    Wait For SRG State    ${cp}    up-lab-2    ACTIVE
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    ${refused} =    Count Log Lines    ${cp}    admission refused
    Set Suite Variable    ${refused-before}    ${refused}
    ${declared} =    Count Log Lines    ${cp}    "msg":"association declared down, heartbeats missed"
    ${epochs} =    Count Log Lines    ${up1}    dataplane epoch started
    Set Suite Variable    ${epochs-before-boot}    ${epochs}
    Stop Member    ${up1}
    Wait For New Log Line    ${cp}    "msg":"association declared down, heartbeats missed"    ${declared}    30s
    Log Line Present    ${cp}    "msg":"association declared down, heartbeats missed"    "logical_up":"up-lab-1"
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${session-count}
    Wait For Sessions In VPP    ${up2}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up2}    ${session-count}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Log Line Present    ${cp}    "msg":"admission with a member absent"    "logical_up":"up-lab-1"
    ${refused} =    Count Log Lines    ${cp}    admission refused
    Should Be Equal As Integers    ${refused}    ${refused-before}    an admission was refused with the backup away
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-2    ${session-count}

The Booted Backup Holds The Sessions Admitted While It Was Away
    [Documentation]    SGA-4 (TR-459 4.4.1): up1 boots from its disk,
    ...    associates and takes the group's sessions from its full sync,
    ...    the released ones its mirror still held swept, so it holds
    ...    exactly the three, its audit comes back clean and it reports
    ...    the group BACKUP.
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Boot Stopped Member    ${up1}
    Wait For New Dataplane Epoch    ${up1}    ${epochs-before-boot}
    Wait For Sessions In VPP    ${up1}    ${session-count}
    Wait For IPv6 Sessions In VPP    ${up1}    ${session-count}
    Wait For New Audit Clean    ${cp}    ${audits}
    Wait Until Keyword Succeeds    30s    1s
    ...    Sessions In VPP Should Be Exactly    ${up1}    ${session-count}
    Wait For SRG State    ${cp}    up-lab-1    BACKUP
    Wait For OSPF Full Neighbors On Core    ${core}    2
    Wait For Core BGP Peer Established    ${core}    ${lo-up1}
    Verify No Session Flaps    ${subscribers}

Switchover To The Returned Backup Carries Them
    [Documentation]    SGA-4, rule 10: the member that caught up serves
    ...    the sessions admitted while it was away. The group moves to
    ...    up1, the core's best path follows and every flow runs on with
    ...    no session renegotiated.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo-up1}
    Wait For Traffic Flowing    ${subscribers}    ${session-count}    flows=${flows}
    Wait Until Keyword Succeeds    30s    1s
    ...    Every Subscriber Should Read    ${cp}    forwarding-member    up-lab-1    ${session-count}
    Verify No Session Flaps    ${subscribers}
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    ${session-count}    flows=${flows}
    Should Be Equal As Integers    ${flapped}    0    ${flapped} session(s) renegotiated across the return

# --- A session a Router Solicitation started (#659) ---

A Session A Router Solicitation Started Keeps Its RA Link And Its Probe Across A Switchover Both Ways
    [Documentation]    Rule 10 for ADR 0104 point 2 and ADR 0105 point 4
    ...    (RST-5 to RST-8; TR-459 R-108; rfc4861 7.2.2, rfc8273
    ...    sections 4 and 5). A subscriber on ac-rs (the case's own
    ...    circuit, VLAN 105, removed again at the end) solicits and
    ...    sends no DHCP. Its session, its RA link and its probe are on
    ...    both members, and only the active one probes. The group
    ...    moves to up2 and back while the subscriber answers: each
    ...    time the new member takes the probe over with no miss
    ...    counted, the member that stood down sends no more, the
    ...    session outlives three intervals where two misses would end
    ...    it, the subscriber's solicitation is answered with its own
    ...    prefix and its upstream is counted on the new member. The
    ...    probes the subscriber heard are all the group's, never more
    ...    than two intervals and the move apart. Then it falls silent
    ...    and the probe ends the session on both members.
    [Tags]    slow
    [Teardown]    Remove The RS Circuit
    ${timeouts} =    State Leaf Or Empty    ${cp}    /subscriber-management/statistics/state/counters/keepalive-timeouts
    ${answerer} =    A Subscriber Solicits On The RS Circuit
    Sleep    4s    the subscriber's solicitation interval
    ${out} =    ND Client    ${subscribers}    eth1    ${rs-mac}    rs    pre=--vlan ${rs-vlan} --timeout 5
    Reply Should Be An RA    ${out}[reply]    ${virtual-mac}
    ${prefix} =    The One SLAAC Prefix Of    ${out}[reply]
    Should Start With    ${prefix}    2001:db8:a000:    prefix ${prefix}
    FOR    ${up}    IN    ${up1}    ${up2}
        ${sessions} =    Execute VPP Command    ${up}    show bng_ipoe sessions
        Should Contain    ${sessions}    client ${rs-mac} pd ${prefix}/64    no session of the prefix on ${up}: ${sessions}
    END
    Sleep    11s    two probe intervals on up1
    ${sent}    ${missed}    ${row} =    SLAAC Link Probe Counts    ${up1}    ${rs-mac}
    Should Be True    ${sent} >= 2 and ${missed} == 0    up1 sent ${sent} probes and missed ${missed} while active
    ${sent}    ${missed}    ${row} =    SLAAC Link Probe Counts    ${up2}    ${rs-mac}
    Should Be True    ${sent} == 0 and ${missed} == 0    up2 sent ${sent} probes and missed ${missed} while backup
    The RS Session Follows The Group    ${CURDIR}/config/cp/active-up2.json    ${up2}    up-lab-2    ${up1}    up-lab-1    ${lo-up2}    ${prefix}
    The RS Session Follows The Group    ${CURDIR}/config/cp/active-up1.json    ${up1}    up-lab-1    ${up2}    up-lab-2    ${lo-up1}    ${prefix}
    ${now} =    State Leaf Or Empty    ${cp}    /subscriber-management/statistics/state/counters/keepalive-timeouts
    Should Be Equal    ${now}    ${timeouts}    a keepalive timeout was counted while the subscriber answered
    # The subscriber's own record of the probes across both moves.
    Docker Exec Should Succeed    ${subscribers}    touch ${rs-stop}
    ${result} =    Wait For Process    ${answerer}    timeout=10s
    ${heard} =    Evaluate    json.loads($result.stdout)    modules=json
    ${times} =    Evaluate    [p["time"] for p in $heard["probes"]]
    ${gap} =    Evaluate    round(max(b - a for a, b in zip($times, $times[1:])), 2)
    Log    the subscriber heard ${{ len($times) }} probes, never more than ${gap}s apart    console=yes
    FOR    ${probe}    IN    @{heard}[probes]
        Should Be Equal    ${probe}[src]    ${gateway6-ll}    probe source ${probe}[src]
        Should Be Equal    ${probe}[src_mac]    ${virtual-mac}
        Should Be Equal    ${probe}[source_link_layer]    ${virtual-mac}
    END
    # A member that is backup lets its interval pass unsent, so the
    # first probe after a move is up to one interval late.
    Should Be True    ${gap} <= 2 * 5 + ${move-budget}    ${gap}s between two probes across the moves
    # Silence: two misses in a row on up1, the report, Lost Carrier.
    Wait Until Keyword Succeeds    30s    1s    SLAAC Link Should Not Be In VPP    ${up1}    ${rs-mac}
    Wait Until Keyword Succeeds    10s    0.5s    SLAAC Link Should Not Be In VPP    ${up2}    ${rs-mac}
    FOR    ${up}    IN    ${up1}    ${up2}
        ${sessions} =    Execute VPP Command    ${up}    show bng_ipoe sessions
        Should Not Contain    ${sessions}    client ${rs-mac}    the session outlived its subscriber on ${up}: ${sessions}
    END
    ${now} =    State Leaf Or Empty    ${cp}    /subscriber-management/statistics/state/counters/keepalive-timeouts
    Should Be True    int("${now}" or 0) == int("${timeouts}" or 0) + 1    ${now} keepalive timeouts, ${timeouts} before the silence

A Circuit Removed By A Commit Takes Its Session With It On Both Members
    [Documentation]    osvbng #659 (Brandon, 2026-12-14; rule 12): the
    ...    commit that deletes a circuit ends the sessions on it with
    ...    Admin Reset. The subscriber of ac-rs has its session, its RA
    ...    link and its probe on both members; the circuit is deleted
    ...    under it: the control plane ends the session, neither member
    ...    keeps the link or the session on an interface that is gone,
    ...    and both audit clean afterwards with no delete refused. Before
    ...    this the session stayed established and placed nowhere, the
    ...    link stayed in bng_srg on a deleted interface and every sweep
    ...    failed at it.
    [Teardown]    Remove The RS Circuit
    A Subscriber Solicits On The RS Circuit
    ${refused1} =    Count Log Lines    ${up1}    "msg":"sweep delete failed"
    ${refused2} =    Count Log Lines    ${up2}    "msg":"sweep delete failed"
    ${cleared} =    Count Log Lines    ${cp}    "msg":"circuit cleared by the operator"    "circuit":"ac-rs","sessions_ended":1
    Delete CP Config Acknowledging Should Succeed    ${cp}    /access/circuits/circuit[id=ac-rs]    entity-disruptive
    Wait Until Keyword Succeeds    10s    0.5s
    ...    Log Count Exceeds    ${cp}    "msg":"circuit cleared by the operator","circuit":"ac-rs","sessions_ended":1    ${cleared}
    FOR    ${up}    IN    ${up1}    ${up2}
        Wait Until Keyword Succeeds    10s    0.5s    SLAAC Link Should Not Be In VPP    ${up}    ${rs-mac}
        ${sessions} =    Execute VPP Command    ${up}    show bng_ipoe sessions
        Should Not Contain    ${sessions}    client ${rs-mac}    the session outlived its circuit on ${up}: ${sessions}
    END
    # Two audits of each member after the delete (one every 10 s here).
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Wait For New Audit Clean    ${cp}    ${{ ${audits} + 3 }}    40s
    ${mismatches} =    Count Log Lines    ${cp}    "msg":"audit mismatch, resyncing"
    Sleep    11s    one more audit of each member
    ${now} =    Count Log Lines    ${cp}    "msg":"audit mismatch, resyncing"
    Should Be Equal As Integers    ${now}    ${mismatches}    a member was resynced after the circuit left
    ${now} =    Count Log Lines    ${up1}    "msg":"sweep delete failed"
    Should Be Equal As Integers    ${now}    ${refused1}    up1 refused a delete
    ${now} =    Count Log Lines    ${up2}    "msg":"sweep delete failed"
    Should Be Equal As Integers    ${now}    ${refused2}    up2 refused a delete

*** Keywords ***
Gateway Link-Local Answers The Subscriber's Echo
    Forget MAC On Bridge    acc-up1    ${virtual-mac}
    Forget MAC On Bridge    acc-up2    ${virtual-mac}
    ${reply} =    Client Echo Request    ${subscribers}    eth1    ${client-mac}    ${gateway6-ll}
    Should Not Be Equal    ${reply}    ${None}    the gateway's link-local did not answer an echo from ${client-ll}
    Should Be Equal    ${reply}[src]    ${gateway6-ll}    the echo reply left from ${reply}[src]
    Should Be Equal    ${reply}[dst]    ${client-ll}    the echo reply went to ${reply}[dst]
    Should Be Equal    ${reply}[src_mac]    ${virtual-mac}    the echo reply left from ${reply}[src_mac]

A Subscriber Solicits On The RS Circuit
    [Documentation]    The group on up1, the case's circuit committed,
    ...    the subscriber answering the router's probes in the
    ...    background (the handle is returned) and its session, started
    ...    by its solicitation alone, on both members.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/active-up1.json
    Wait For SRG State    ${cp}    up-lab-1    ACTIVE
    Wait For SRG State    ${cp}    up-lab-2    BACKUP
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/rs-circuit.json
    Docker Exec Should Succeed    ${subscribers}    rm -f ${rs-stop}
    ${answerer} =    Start Process    docker    exec    ${subscribers}    python3    ${ND_CLIENT}
    ...    --iface    eth1    --mac    ${rs-mac}    --vlan    ${rs-vlan}    --timeout    300
    ...    ns-answer    --stop-file    ${rs-stop}
    # The circuit is realized on the members some time after the
    # commit returns; a solicitation of an installed session changes
    # nothing (RST-4), so the subscriber solicits until it has one, at
    # the rate rfc4861 6.3.7 gives a host.
    Wait Until Keyword Succeeds    40s    4s    A Solicitation Has The Link On    ${up1}
    Wait Until Keyword Succeeds    10s    0.5s    SLAAC Link Should Be In VPP    ${up2}    ${rs-mac}
    RETURN    ${answerer}

A Solicitation Has The Link On
    [Arguments]    ${up}
    ND Client    ${subscribers}    eth1    ${rs-mac}    rs    pre=--vlan ${rs-vlan} --timeout 2
    Wait Until Keyword Succeeds    3s    0.5s    SLAAC Link Should Be In VPP    ${up}    ${rs-mac}

The RS Session Follows The Group
    [Documentation]    Commits the group's new active member and reads
    ...    the session of the solicitation on both members across
    ...    three probe intervals: longer than the two misses that end
    ...    it, so a member that took over with a stale count, or a
    ...    backup that judged its own intervals, would have reported
    ...    the subscriber by the end.
    [Arguments]    ${config}    ${new}    ${new_logical}    ${old}    ${old_logical}    ${lo}    ${prefix}
    Configure CP Should Succeed    ${cp}    ${config}
    Wait For SRG State    ${cp}    ${new_logical}    ACTIVE
    Wait For SRG State    ${cp}    ${old_logical}    BACKUP
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${rs-pool}    ${lo}
    ${old_sent}    ${old_missed}    ${row} =    SLAAC Link Probe Counts    ${old}    ${rs-mac}
    ${new_sent}    ${new_missed}    ${row} =    SLAAC Link Probe Counts    ${new}    ${rs-mac}
    Sleep    16s    three probe intervals on ${new}
    ${sent}    ${missed}    ${row} =    SLAAC Link Probe Counts    ${new}    ${rs-mac}
    Should Be True    ${sent} >= ${new_sent} + 2    ${new} sent ${sent} probes, ${new_sent} before it was active
    Should Be True    ${missed} == ${new_missed} and ${row} == 0    ${new} missed ${missed} intervals (${new_missed} before), ${row} in a row
    ${sent}    ${missed}    ${row} =    SLAAC Link Probe Counts    ${old}    ${rs-mac}
    Should Be Equal As Integers    ${sent}    ${old_sent}    ${old} probed after it stood down
    Should Be True    ${missed} == ${old_missed} and ${row} == 0    ${old} missed ${missed} intervals as backup (${old_missed} before), ${row} in a row
    ${out} =    ND Client    ${subscribers}    eth1    ${rs-mac}    rs    pre=--vlan ${rs-vlan} --timeout 5
    Reply Should Be An RA    ${out}[reply]    ${virtual-mac}
    Should Be Equal    ${out}[reply][dst_mac]    ${rs-mac}    the RA went to ${out}[reply][dst_mac]
    ${again} =    The One SLAAC Prefix Of    ${out}[reply]
    Should Be Equal    ${again}    ${prefix}    ${new} advertises ${again}
    ${rx0} =    IPoE Session RX6 Packets Of    ${new}    ${rs-mac}
    ND Client    ${subscribers}    eth1    ${rs-mac}    send    --src ${prefix}1234 --dst ${far-ipv6} --count 20 --pps 50    pre=--vlan ${rs-vlan}
    Wait Until Keyword Succeeds    5s    0.5s    IPoE Session RX6 Packets Of Should Be    ${new}    ${rs-mac}    ${rx0} + 20

Remove The RS Circuit
    [Documentation]    The answerer stopped whatever the outcome, and
    ...    the circuit taken out of the group again: the cases before
    ...    this one count three encapsulations in its announce.
    Docker Exec    ${subscribers}    touch ${rs-stop}
    Delete CP Config Acknowledging Should Succeed    ${cp}    /access/circuits/circuit[id=ac-rs]    entity-disruptive

Sessions In VPP Should Be Exactly
    [Arguments]    ${up}    ${expected}
    ${n} =    Sessions In VPP    ${up}
    Should Be Equal As Integers    ${n}    ${expected}    ${up} holds ${n} sessions, not ${expected}

Gateway Pings Are Answered By The Active Alone
    [Documentation]    Starts the sessions' ICMP clients (ten requests
    ...    each, two a second) toward the gateway while the bridge's
    ...    entry for the virtual MAC on the active's port is deleted
    ...    every half second, so the requests flood to both members.
    ...    The active's replies re-teach the bridge each time; the
    ...    backup refuses what reaches it at ethernet-input, since the
    ...    virtual MAC left its port with the group's state (the
    ...    "l3 mac mismatch" count moves, #182's finding), and every
    ...    client gets one reply per request with no error.
    [Arguments]    ${active}    ${backup}    ${backup-logical}    ${active-port}
    ${refused0} =    VPP Node Error Count    ${cp}    ${backup-logical}    ethernet-input    l3 mac mismatch
    ${rx0} =    IPoE Sessions RX Packets    ${active}
    ICMP Clients Start    ${subscribers}
    FOR    ${i}    IN RANGE    10
        Forget MAC On Bridge    ${active-port}    ${virtual-mac}
        Sleep    0.5s    the pace of ten forgets over the five seconds the clients send in
    END
    Wait Until Keyword Succeeds    15s    1s
    ...    ICMP Clients Sent At Least    ${subscribers}    ${session-count}    10
    Sleep    1s    the replies to the last requests arrive
    ICMP Clients Should Have Every Reply    ${subscribers}
    ${refused} =    VPP Node Error Count    ${cp}    ${backup-logical}    ethernet-input    l3 mac mismatch
    Log    ${backup} refused ${refused} frames for a MAC that is not its while backup (was ${refused0})    console=yes
    Should Be True    ${refused} > ${refused0}    no flooded gateway echo reached ${backup} (${refused})
    IPoE Sessions RX Packets Exceed    ${active}    ${rx0}
    Verify No Session Flaps    ${subscribers}

Activate Member And Time The Move
    [Documentation]    Commits the group's new active with a capture
    ...    running on the access bridge and asserts, from the instant
    ...    bng_srg on that member holds the group active: the announce
    ...    (one rfc5227 ARP Announcement of the gateway from the virtual
    ...    MAC per encapsulation on the bridge within a second, the
    ...    plugin's count agreeing), the upstream counted on the new
    ...    member within a second, and the routing (ADR 0038 point 6):
    ...    the core's best path on the new member's loopback and the
    ...    downstream counted on the new member within the move budget.
    ...    The announce leaves twice (ADR 0083, SRG-25): at the
    ...    activation, and again when the CP has the old member's report
    ...    of backup, since the old member sent from the virtual MAC
    ...    until it was stood down; once backup it sends nothing from
    ...    it (SRG-24), so the second announce is the bridge's last
    ...    word. The gNMI Set runs
    ...    in the background while bng_srg is polled, because the
    ...    activation is observed from the plugin, not from the Set's
    ...    return: gnmic is a docker run whose own start-up took seven
    ...    seconds on a loaded box and the announce had long left when
    ...    it returned (found 2026-10-23).
    [Arguments]    ${up}    ${config}    ${member}
    ${rx0} =    IPoE Sessions RX Packets    ${up}
    ${tx0} =    IPoE Sessions TX Packets    ${up}
    ${rx60} =    IPoE Sessions RX6 Packets    ${up}
    ${announced0} =    SRG Announced In VPP    ${up}
    ${na0} =    SRG NA Sent In VPP    ${up}
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${capture-file} =    Set Variable    ${out-dir}/${lab-name}-announce-${member}.pcap.txt
    # Broadcast and all-nodes multicast from the virtual MAC, matched on
    # the addresses: a protocol filter such as "arp" misses the
    # double-tagged frame once the kernel has stripped its outer tag.
    ${capture} =    Start Bridge Capture    ${bridge}    ether src ${virtual-mac} and (ether dst ff:ff:ff:ff:ff:ff or ether dst 33:33:00:00:00:01)    ${capture-file}
    # The IPv6 upstream across the move: the staged session's flow at
    # 10 pps from its address, counted on the new member within a
    # second of the activation (ADR 0042, the IPv6 twin of the
    # bngblaster flows).
    ${flow} =    Start Client IPv6 Flow    ${subscribers}    eth1    ${client-mac}    ${client-ip6}    ${far-ipv6}    600    10
    ${set} =    Start Process    ${CONFIGURE_CP}    ${cp}    ${config}    stderr=STDOUT
    Wait Until Keyword Succeeds    30s    0.2s
    ...    SRG State In VPP Should Be    ${up}    active
    ${t0} =    Evaluate    time.time()    modules=time
    # The Set's process is waited for once everything is timed: it is a
    # container whose end takes seconds on a node with a slow disk, and
    # waited for here it was counted as the upstream's (5.2 s and 12.9 s
    # beside an announce of 0.3 s).
    Wait Until Keyword Succeeds    10s    0.1s
    ...    IPoE Sessions RX Packets Exceed    ${up}    ${rx0}
    ${elapsed} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    IPoE Sessions RX6 Packets Exceed    ${up}    ${rx60}
    ${elapsed6} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Core Best Path Should Be From    ${core}    ${pool}    10.254.0.${member}
    ${converged} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Core Best Path Should Be From    ${core}    ${pool6}    10.254.0.${member}
    Wait Until Keyword Succeeds    10s    0.1s
    ...    Core Best Path Should Be From    ${core}    ${pd-pool}    10.254.0.${member}
    ${converged6} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    Wait Until Keyword Succeeds    10s    0.1s
    ...    IPoE Sessions TX Packets Exceed    ${up}    ${tx0}
    ${downstream} =    Evaluate    round(time.time() - $t0, 2)    modules=time
    ${result} =    Wait For Process    ${set}    timeout=60s
    Should Be Equal As Integers    ${result.rc}    0    gNMI Set refused: ${result.stdout}
    # The counters are read after the second the capture waits, as the
    # capture is: the closing announce (ADR 0083) can leave after the
    # downstream is first counted (the nightly of 2026-12-08 read 3 of
    # 6 at 0.62 s with the sixth on the bridge at 0.72 s).
    Sleep    1s    the second the capture waits, as the comment above has it
    ${announced} =    SRG Announced In VPP    ${up}
    ${sent} =    Evaluate    ${announced} - ${announced0}
    ${na} =    SRG NA Sent In VPP    ${up}
    ${na-sent} =    Evaluate    ${na} - ${na0}
    ${frames} =    Stop Bridge Capture    ${capture}    ${bridge}    ${capture-file}
    Terminate Process    ${flow}    kill=true
    ${times} =    ARP Announcement Times In Capture    ${frames}    ${virtual-mac}    ${gateway}
    ${n} =    Get Length    ${times}
    ${first} =    Evaluate    round(min(float(x) for x in $times) - $t0, 2) if $times else None
    ${last} =    Evaluate    round(max(float(x) for x in $times) - $t0, 2) if $times else None
    # The IPv6 half of the announce (ADR 0041 point 6): one unsolicited
    # NA per gateway address (the global and the link-local) per
    # encapsulation, and the RA burst on the circuit with the listener
    # (point 1), all within the activation second.
    # Underscored names: a hyphenated variable cannot be read as a
    # Python name inside Evaluate.
    ${na_global} =    NA Announcement Times In Capture    ${frames}    ${virtual-mac}    ${gateway6}
    ${na_ll} =    NA Announcement Times In Capture    ${frames}    ${virtual-mac}    ${gateway6-ll}
    ${ra_times} =    RA Times In Capture    ${frames}    ${virtual-mac}
    ${n-na} =    Evaluate    len($na_global) + len($na_ll)
    ${last-na} =    Evaluate    round(max(float(x) for x in $na_global + $na_ll) - $t0, 2) if $na_global or $na_ll else None
    ${first-ra} =    Evaluate    round(min(float(x) for x in $ra_times) - $t0, 2) if $ra_times else None
    Log    ${up}: ${sent} announcements counted, ${n} on the bridge between ${first}s and ${last}s of the group going active, ${na-sent} NAs counted and ${n-na} on the bridge, the last ${last-na}s after activation, the first RA ${first-ra}s after, upstream counted after ${elapsed}s (IPv6 after ${elapsed6}s), the core's best path moved after ${converged}s, downstream counted after ${downstream}s    console=yes
    # Every count is doubled: the activation's announce and the closing
    # one (ADR 0083).
    Should Be Equal As Integers    ${sent}    ${${session-count} * 2}    ${up} sent ${sent} announcements for ${session-count} encapsulations announced twice
    Should Be Equal As Integers    ${n}    ${${session-count} * 2}    ${n} ARP Announcements reached the bridge: ${frames}
    Should Be Equal As Integers    ${na-sent}    ${${session-count} * 4}    ${up} sent ${na-sent} NAs for ${session-count} encapsulations and two gateway addresses announced twice
    Should Be Equal As Integers    ${n-na}    ${${session-count} * 4}    ${n-na} NAs reached the bridge: ${frames}
    Should Be True    ${last-na} <= 1.0    the last NA left ${last-na}s after activation
    Should Not Be Empty    ${ra_times}    no RA on the bridge within the activation second: ${frames}
    Should Be True    ${first-ra} <= 1.0    the first RA left ${first-ra}s after activation
    Should Be True    ${last} <= 1.0    the last announcement left ${last}s after activation
    Should Be True    ${first} >= -1.0    an announcement left ${first}s before the group read active
    Should Be True    ${elapsed} <= 1.0    the upstream reached ${up} ${elapsed}s after activation
    Should Be True    ${elapsed6} <= 1.0    the IPv6 upstream reached ${up} ${elapsed6}s after activation
    Should Be True    ${converged} <= ${move-budget}    the core's best path moved to ${up} ${converged}s after activation
    Should Be True    ${converged6} <= ${move-budget}    the core's v6 best paths moved to ${up} ${converged6}s after activation
    Should Be True    ${downstream} <= ${move-budget}    the downstream reached ${up} ${downstream}s after activation

Tracked Member Takes Over
    [Documentation]    Under tracking a member whose port came up is
    ...    active by its own decision: the CP hears it, it announces
    ...    (ADR 0037), the core's best path moves to it and the upstream
    ...    and downstream are counted on it.
    [Arguments]    ${up}    ${logical_up}    ${lo}    ${next_hop}
    ${rx0} =    IPoE Sessions RX Packets    ${up}
    ${tx0} =    IPoE Sessions TX Packets    ${up}
    Wait For SRG State    ${cp}    ${logical_up}    ACTIVE    20s
    SRG Show State Should Be    ${cp}    ${logical_up}    active
    Wait For Log Line    ${up}    "msg":"srg follows its logical port"    10s    "active":true
    Wait Until Keyword Succeeds    15s    0.5s
    ...    Core Best Path Should Be From    ${core}    ${pool}    ${lo}
    Core Path From Should Have Local Preference    ${core}    ${pool}    ${lo}    200
    Core Route Should Be Via    ${core}    ${pool}    ${next_hop}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions RX Packets Exceed    ${up}    ${rx0}
    Wait Until Keyword Succeeds    10s    0.5s
    ...    IPoE Sessions TX Packets Exceed    ${up}    ${tx0}

Loss Of Every Session
    [Documentation]    bngblaster's sequence gaps per session in both
    ...    directions, the baseline a move is measured against.
    ${up} =    Create List
    ${down} =    Create List
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            Append To List    ${up}    ${loss}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            Append To List    ${down}    ${loss}
        END
    END
    RETURN    ${up}    ${down}

Loss Since The Move Should Be Within A Second
    [Documentation]    Each session's flows run at 10 pps; the sequence
    ...    gaps counted since the baseline bound the outage that
    ...    subscriber saw across the move, upstream (the bridge's MAC
    ...    move) and downstream (the core's path move).
    [Arguments]    ${upstream}    ${downstream}
    ${i} =    Set Variable    ${0}
    FOR    ${id}    IN RANGE    1    ${session-count} + 1
        FOR    ${family}    IN    @{families}
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    upstream-${family}-loss
            ${delta-up} =    Evaluate    ${loss} - $upstream[${i}]
            ${loss} =    Session Traffic Field    ${subscribers}    ${id}    downstream-${family}-loss
            ${delta-down} =    Evaluate    ${loss} - $downstream[${i}]
            Log    session ${id} ${family} lost ${delta-up} upstream and ${delta-down} downstream packets across the move    console=yes
            Should Be True    ${delta-up} <= 10    session ${id}'s ${family} upstream was down for more than a second (${delta-up} packets lost)
            Should Be True    ${delta-down} <= 10    session ${id}'s ${family} downstream was down for more than a second (${delta-down} packets lost)
            ${i} =    Evaluate    ${i} + 1
        END
    END

Deploy Switchover Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy Switchover Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}    ${up2}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    03-srg-switchover    ${cover-nodes}
