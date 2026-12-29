# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
L2TP resilience, the exit test of ADR 0069 point 10 and of rule 10 for
L2TP (vbng #564; design/l2tp.md "The lab" and "Resilience contract").

The topology's header says who is where: srg-lac on up1 and up2 with
the LAC's PPPoE circuits, srg-lns on up3 and up4 with the LNS's tunnel
groups, bngblaster as client and LNS (`subscribers`), a second
bngblaster as client of our own LAC and LNS (`own`), pppd as a PPPoE
client (`pppoe`), xl2tpd as LAC (`lac`), and tests/29's CP pair on the
k3s node.

Four parts. Our LAC toward bngblaster's LNS, switched over and back.
Our LNS under xl2tpd's call, switched over and back, with the Router
Solicitation and the DHCPv6 Renew answered by the new active member.
Our LAC in front of our LNS over each underlay family, in ADOPT and in
RENEGOTIATE, the two groups switched over in one commit. Then the CP
leader killed under every tunnel. Throughout, the peer's tunnels and
sessions never leave Established and nothing renegotiates.

Every case makes the state it needs (the Ensure keywords) and moves the
groups back to their first members before it ends, so the suite runs
twice on one standing lab. The last case stops every client.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../frr.robot
Resource            ../gnmi.robot
Resource            ../k3s.robot
Resource            ../l2tp.robot

Suite Setup         Deploy Switchover Lab
Suite Teardown      Destroy Switchover Lab

*** Variables ***
${lab-name}         osvbng-l2tp-switchover
${lab-file}         ${CURDIR}/48-l2tp-switchover.clab.yml
${repo}             ${CURDIR}/../..
${cp}               clab-${lab-name}-cp
${cp2}              clab-${lab-name}-cp2
${k3s}              clab-${lab-name}-k3s
${up1}              clab-${lab-name}-up1
${up2}              clab-${lab-name}-up2
${up3}              clab-${lab-name}-up3
${up4}              clab-${lab-name}-up4
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${own}              clab-${lab-name}-own
${pppoe}            clab-${lab-name}-pppoe
${lac}              clab-${lab-name}-lac
${freeradius}       clab-${lab-name}-freeradius
# user2's Accept (config/freeradius/authorize, osvbng #585).
${static-address}   198.51.100.7
${framed-route}     192.0.2.64/29
${bridge}           osvbng-acc-l2s
${cover-nodes}      cp cp2 up1 up2 up3 up4
${cp-ns}            osvbng-cp
${lease}            osvbng-cp-shard-0
${sa-dir}           /tmp/vbng-lab/sa
${cp2-data}         /tmp/vbng-lab/cp2-data
# The reference Lease timings the CPs run with (tests/29).
${LEASE_DURATION}   15
${RETRY_PERIOD}     2
# rfc2661 5.8 at its defaults: 1, 2, 4, 8 and 8 seconds between the
# transmissions of a message and 8 after the last, the peer's whole
# cycle before it clears the tunnel (ADR 0070 point 6).
${PEER_CYCLE}       31
# The groups' local addresses (config/cp/config.json), the LNS pool,
# the members' loopbacks (the next hops the core's best path names) and
# the far ends.
${lac-addr}         192.0.2.1
${lac-addr6}        2001:db8:69::1
${lns-addr}         192.0.2.2
${lns-addr6}        2001:db8:69::2
${lns-pool}         10.1.1.0/24
${pool}             10.1.1
${slaac}            2001:db8:3:
${na-pool}          2001:db8:2:
${lo-up1}           10.254.0.1
${lo-up2}           10.254.0.2
${lo-up3}           10.254.0.3
${lo-up4}           10.254.0.4
${core-lo}          10.254.0.100
${blaster-lns}      10.100.0.10
${lac-ip}           10.100.5.11
# The core's links: to up1, up2, bngblaster's LNS, up3, up4.
${core-up1}         eth1
${core-up2}         eth2
${core-blaster}     eth3
${core-up3}         eth4
${core-up4}         eth5
${renewal-time}     15
${rs-node}          bng-srg-l2tp-rs
${rs-handed}        RS handed to the RA sender
# A 10 pps ping or flow across a move loses at most a second of it.
${MOVE_LOSS}        10

*** Test Cases ***
# --- Bootstrap ---

Every UP Attaches To Its Dataplane
    FOR    ${up}    IN    ${up1}    ${up2}    ${up3}    ${up4}
        Wait For UP Attached    ${up}
    END

One CP Leads And The Other Follows
    [Documentation]    tests/29's pair: one replica holds the shard's
    ...    Lease and serves, the other follows with zero lag.
    Wait Until Keyword Succeeds    120s    2s    Roles From The Lease
    Wait For Log Line    ${LEADER}    "msg":"osvbng-cp serving"    60s
    Wait For Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    30s

Configuration Commits Over gNMI To The Leader
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/config.json

Every Member Converges With Each Group On Its First Member
    [Documentation]    srg-lac active on up1 and backup on up2, srg-lns
    ...    active on up3 and backup on up4, every member holding its
    ...    groups' local addresses; the core's best path to each group's
    ...    addresses and to the LNS pool is the active member's.
    FOR    ${n}    IN    1    2    3    4
        Wait For Audit Clean    ${LEADER}    up-lab-${n}
    END
    Groups Should Be On    1    3
    FOR    ${lo}    IN    ${lo-up1}    ${lo-up2}    ${lo-up3}    ${lo-up4}
        Wait For Core BGP Peer Established    ${core}    ${lo}
    END
    Core Paths Should Follow    1    3

# --- Our LAC toward bngblaster's LNS (srg-lac) ---

Our LAC Opens The Tunnel From The Group's Local Address
    [Documentation]    L2TP-183, L2TP-190 (rfc2661 8.1, 8.2), L2TP-89
    ...    to L2TP-91 as bngblaster reads them (rfc2661 4.4.5), ADR 0069
    ...    points 2 and 4: bngblaster's two PPPoE sessions on ac-blaster
    ...    are handed to its LNS through one tunnel over UDP from the
    ...    group's local address, port 1701 at both ends; the ICCN's
    ...    proxy authentication names each subscriber with CHAP's type.
    ...    Both members of the group hold the tunnel and both bridge
    ...    members, the backup's gate closed.
    Ensure Blaster Sessions
    ${ours} =    L2TP Tunnel To    ${LEADER}    ${blaster-lns}
    L2TP Tunnel Should Read    ${ours}    local-address    ${lac-addr}
    L2TP Tunnel Should Read    ${ours}    resilience-group    srg-lac
    L2TP Tunnel Should Read    ${ours}    peer-port    1701
    L2TP Tunnel Should Read    ${ours}    sessions    2
    ${theirs} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    Should Be Equal    ${theirs}[peer-address]    ${lac-addr}
    ${sessions} =    L2TP Sessions On LNS    ${subscribers}
    ${names} =    Evaluate    sorted(s['peer-proxy-auth-name'] for s in $sessions)
    Should Be Equal    ${names}    ${{ ['blaster1', 'blaster2'] }}
    FOR    ${s}    IN    @{sessions}
        Should Be Equal As Integers    ${s}[peer-proxy-auth-type]    2    the Proxy Authen Type is not CHAP: ${s}
    END
    FOR    ${up}    IN    ${up1}    ${up2}
        ${block} =    L2TP Tunnel Show Block    ${up}    ${ours}[local-tunnel-id]
        Should Contain    ${block}    port 1701    ${up}: ${block}
    END

The LAC Group Switches Over With bngblaster's Tunnel Established
    [Documentation]    ADR 0069 points 5 and 10, L2TP-185 (rfc2661 8.1),
    ...    L2TP-TR-11 (TR-459 R-44), L2TP-138, L2TP-140 (rfc2661 6.5):
    ...    srg-lac moves to up2. The peer sees nothing: its tunnel and
    ...    both sessions stay Established under the same ids and the
    ...    same address and port, nothing renegotiates, and the frames
    ...    each subscriber's LCP echo puts on the tunnel keep crossing,
    ...    now encapsulated by up2. The control channel did not move:
    ...    the CP's Hello after the move, Session ID 0, goes out through
    ...    up2 and is acknowledged.
    Ensure Blaster Sessions
    ${ours} =    L2TP Tunnel To    ${LEADER}    ${blaster-lns}
    ${theirs} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    ${bridge} =    LAC Bridge Counts    up-lab-2
    Switch Groups    lac-up2.json    2    3
    ${capture} =    Start Core Capture    hello    ${core-blaster}    12    udp port 1701 and src host ${lac-addr}
    Wait Until Keyword Succeeds    20s    1s    LAC Bridge Should Have Moved On    up-lab-2    ${bridge}
    Wait Until Keyword Succeeds    20s    1s
    ...    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    ${blaster-lns}    data-packets-rx    ${theirs}[data-packets-rx]
    Wait Until Keyword Succeeds    20s    1s
    ...    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    ${blaster-lns}    control-packets-rx    ${theirs}[control-packets-rx]
    ${lines} =    Core Capture Lines    ${capture}    hello
    ${hellos} =    Evaluate    [l for l in $lines if 'HELLO' in l]
    Should Not Be Empty    ${hellos}    no Hello went out through up2: ${lines}
    Should Match Regexp    ${hellos}[0]    \\(\\d+/0\\)    a Hello with a Session ID other than 0: ${hellos}[0]
    The Blaster Tunnel Held    ${ours}    ${theirs}

The LAC Group Switches Back To up1 With bngblaster's Tunnel Established
    [Documentation]    The same move in the other direction (rule 10):
    ...    up1 takes the group back and encapsulates again.
    Ensure Blaster Sessions
    ${ours} =    L2TP Tunnel To    ${LEADER}    ${blaster-lns}
    ${theirs} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    Switch Groups    lac-up2.json    2    3
    ${bridge} =    LAC Bridge Counts    up-lab-1
    Switch Groups    lac-up1.json    1    3
    Wait Until Keyword Succeeds    20s    1s    LAC Bridge Should Have Moved On    up-lab-1    ${bridge}
    Wait Until Keyword Succeeds    20s    1s
    ...    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    ${blaster-lns}    data-packets-rx    ${theirs}[data-packets-rx]
    The Blaster Tunnel Held    ${ours}    ${theirs}

# --- Our LNS under xl2tpd's call (srg-lns) ---

xl2tpd's Call Is Served By The Active Member With Both Holding It
    [Documentation]    ADR 0069 point 4, ADR 0087 point 1: the tunnel
    ...    from xl2tpd lands on srg-lns's local address, the session is
    ...    on both members, and IP crosses it. L2TP-TR-23 (TR-459
    ...    R-108): only the active member generates the offloaded LCP
    ...    echo; the backup's count does not move.
    ${ours}    ${sub} =    Ensure LAC Call
    L2TP Tunnel Should Read    ${ours}    local-address    ${lns-addr}
    L2TP Tunnel Should Read    ${ours}    resilience-group    srg-lns
    ${active} =    L2TP Session Echo In VPP    ${up3}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    ${backup} =    L2TP Session Echo In VPP    ${up4}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Sleep    6s    three echo intervals
    ${active-after} =    L2TP Session Echo In VPP    ${up3}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    ${backup-after} =    L2TP Session Echo In VPP    ${up4}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${active-after}[sent] > ${active}[sent]    the active member sent no echo
    Should Be Equal As Integers    ${backup-after}[sent]    ${backup}[sent]    the backup member sent echoes
    LAC Pings Through    ${lac}    ppp0    ${core-lo}

A Packet Too Large For The Call Is Answered With What Fits
    [Documentation]    osvbng #910 (rfc792, rfc4443 3.2): as tests/10 has
    ...    it for PPPoE, for a call that ends at our LNS.
    Ensure LAC Call
    The Core Is Told What Fits The Session    ${core}    ${up3}    bng_l2tp

The LNS Group Switches Over With xl2tpd's Call Up
    [Documentation]    ADR 0069 points 5 and 10, L2TP-TR-10 (TR-459
    ...    R-43), L2TP-TR-23: srg-lns moves to up4 under a 10 pps ping
    ...    through the call. The tunnel and the call stay as they were,
    ...    pppd never renegotiates, the ping loses at most a second, the
    ...    echo moves to up4 and stops on up3, and the control channel
    ...    stays the CP's: its Hellos keep being acknowledged.
    ${ours}    ${sub} =    Ensure LAC Call
    ${log} =    pppd Log    ${lac}    plain
    ${pings} =    Ping Through The Call    move    200
    Sleep    3s    three seconds of pings before the move, the baseline it is judged from
    Switch Groups    lns-up4.json    1    4
    The LNS Call Held    ${ours}    ${sub}    ${up4}    ${up3}    ${log}
    Ping Should Have Lost At Most    move    ${MOVE_LOSS}

A Solicitation After A Switchover Is Answered By The New Active Member
    [Documentation]    L2TP-V6-8 (rfc4861 6.2.2; TR-459 4.4): with
    ...    srg-lns active on up4, a Router Solicitation out of the call
    ...    is handed to up4's RA sender and answered, and up3, backup
    ...    now, hands none.
    ${ours}    ${sub} =    Ensure LAC Call
    Switch Groups    lns-up4.json    1    4
    Wait Until Keyword Succeeds    20s    1s    LAC Should Have Heard An Advertisement    ${lac}
    ${handed-up4} =    VPP Node Error Count    ${LEADER}    up-lab-4    ${rs-node}    ${rs-handed}
    ${handed-up3} =    VPP Node Error Count    ${LEADER}    up-lab-3    ${rs-node}    ${rs-handed}
    ${report} =    LAC Sends Router Solicitations    ${lac}    --listen 3
    Should Not Be Empty    ${report}[ras]    no advertisement answered the solicitation: ${report}
    Should Start With    ${report}[ras][0][prefixes][0][prefix]    ${slaac}
    Wait Until Keyword Succeeds    10s    1s
    ...    Node Error Count Exceeds    ${LEADER}    up-lab-4    ${rs-node}    ${rs-handed}    ${handed-up4}
    ${after} =    VPP Node Error Count    ${LEADER}    up-lab-3    ${rs-node}    ${rs-handed}
    Should Be Equal As Integers    ${after}    ${handed-up3}    the backup member handed a solicitation to its RA sender
    [Teardown]    Switch Groups    lns-up3.json    1    3

A Renew After A Switchover Is Served From The Same Binding
    [Documentation]    rfc8415 18.2.4 and 18.3.4 across a move: dhcp6c
    ...    bound on the call before srg-lns moves to up4; its next
    ...    Renew is answered after the move from the same binding (the
    ...    same address and prefix under the same DUID, the expiry moved
    ...    on), dhcp6c never goes back to a Solicit or on to a Rebind,
    ...    and up4 holds the binding on the session.
    [Tags]    slow
    ${ours}    ${sub} =    Ensure LAC Call
    ${address}    ${prefix} =    Ensure dhcp6c Bound
    ${lease} =    L2TP Subscriber IPv6 Lease    ${LEADER}    ${sub}[id]
    ${solicits} =    dhcp6c Messages Sent    ${lac}    solicit
    ${rebinds} =    dhcp6c Messages Sent    ${lac}    rebind
    ${renews} =    dhcp6c Messages Sent    ${lac}    renew
    Switch Groups    lns-up4.json    1    4
    Wait Until Keyword Succeeds    ${{ 2 * ${renewal-time} + 10 }}s    1s
    ...    dhcp6c Should Have Sent More Than    ${lac}    renew    ${renews}
    Wait Until Keyword Succeeds    20s    1s
    ...    Lease Should Have Been Renewed    ${sub}    ${lease}[ia-na][expires-at]
    ${renewed} =    L2TP Subscriber IPv6 Lease    ${LEADER}    ${sub}[id]
    Should Be Equal    ${renewed}[ia-na][address]    ${address}
    Should Be Equal    ${renewed}[ia-pd][address]    ${prefix}
    Should Be Equal    ${renewed}[ia-na][duid]    ${lease}[ia-na][duid]
    ${ipv6} =    L2TP Session IPv6 In VPP    ${up4}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Equal    ${ipv6}[address]    ${address}    up4's session: ${ipv6}
    Should Be Equal    ${ipv6}[pd]    ${prefix}    up4's session: ${ipv6}
    ${n} =    dhcp6c Messages Sent    ${lac}    solicit
    Should Be Equal As Integers    ${n}    ${solicits}    dhcp6c went back to a Solicit
    ${n} =    dhcp6c Messages Sent    ${lac}    rebind
    Should Be Equal As Integers    ${n}    ${rebinds}    dhcp6c went on to a Rebind
    [Teardown]    Switch Groups    lns-up3.json    1    3

The LNS Group Switches Back To up3 With xl2tpd's Call Up
    [Documentation]    The same move in the other direction (rule 10).
    ${ours}    ${sub} =    Ensure LAC Call
    Switch Groups    lns-up4.json    1    4
    ${log} =    pppd Log    ${lac}    plain
    ${pings} =    Ping Through The Call    back    200
    Sleep    3s    three seconds of pings before the move, the baseline it is judged from
    Switch Groups    lns-up3.json    1    3
    The LNS Call Held    ${ours}    ${sub}    ${up3}    ${up4}    ${log}
    Ping Should Have Lost At Most    back    ${MOVE_LOSS}

The LNS Call's Address Follows srg-lns To Each Member
    [Documentation]    ADR 0118 (osvbng #585; OFR-1, OFR-2) for an LNS
    ...    session: with srg-lns's subscriber-routes set and the members
    ...    redistributing SUBSCRIBER, the core holds the call's /32 from
    ...    up3, active, and from no other member; srg-lns moved to up4,
    ...    the /32 follows, and back to up3. Unset, it leaves the core
    ...    and the pool is what the core holds, as before.
    ${ours}    ${sub} =    Ensure LAC Call
    ${ip}    ${peer} =    pppd IPv4 Addresses    ${lac}    ppp0
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-on.json
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    ${ip}/32    ${lo-up3}
    Core Should Hold No Path From    ${core}    ${ip}/32    ${lo-up4}
    Switch Groups    lns-up4.json    1    4
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    ${ip}/32    ${lo-up4}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${ip}/32    ${lo-up3}
    Switch Groups    lns-up3.json    1    3
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From    ${core}    ${ip}/32    ${lo-up3}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${ip}/32    ${lo-up4}
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-off.json
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Prefix Should Be Absent    ${core}    ${ip}/32
    LAC Call Is Up
    [Teardown]    Run Keywords
    ...    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-off.json
    ...    AND    Switch Groups    lns-up3.json    1    3

The LNS Advertises A RADIUS Static Address And Tagged Framed Route From The Member Holding The Call
    [Documentation]    osvbng #585 as its reporter runs it (ADR 0118):
    ...    user2's Accept from FreeRADIUS carries Framed-IP-Address
    ...    198.51.100.7, in no pool, and Framed-Route "192.0.2.64/29
    ...    0.0.0.0 200 tag 100". With srg-lns's subscriber-routes set and
    ...    the members redistributing SUBSCRIBER through SESSION-ROUTES
    ...    (tag 100 sets local preference 50, the reporter's route-map),
    ...    the call's pppd holds the static address, up3, active, hands
    ...    both routes to FRR with the tag, and the core learns the /32 at
    ...    the default local preference and the /29 at 50 from up3 alone.
    ...    srg-lns moved to up4, both follow, and back. Unset, both leave.
    Ensure LAC Call
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-on.json
    LAC Places A Call    ${lac}    static
    Wait Until Keyword Succeeds    45s    1s
    ...    pppd Local Address Should Be    ${lac}    ppp1    ${static-address}
    The Static Call Should Be Advertised From    ${up3}    ${lo-up3}    ${up4}    ${lo-up4}
    Switch Groups    lns-up4.json    1    4
    The Static Call Should Be Advertised From    ${up4}    ${lo-up4}    ${up3}    ${lo-up3}
    Switch Groups    lns-up3.json    1    3
    The Static Call Should Be Advertised From    ${up3}    ${lo-up3}    ${up4}    ${lo-up4}
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-off.json
    FOR    ${prefix}    IN    ${static-address}/32    ${framed-route}
        Wait Until Keyword Succeeds    30s    1s
        ...    Core Prefix Should Be Absent    ${core}    ${prefix}
    END
    [Teardown]    Run Keywords
    ...    LAC Disconnects    ${lac}    static
    ...    AND    Wait For pppd Gone    ${lac}    static
    ...    AND    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/subscriber-routes-off.json
    ...    AND    Switch Groups    lns-up3.json    1    3

# --- Our LAC in front of our LNS ---

Our LNS Adopts What Our LAC Proxies Over Each Underlay Family
    [Documentation]    L2TP-84 to L2TP-86, L2TP-89 to L2TP-92 (rfc2661
    ...    4.4.5), L2TP-RAD-42 (rfc2809 4.1.2.2), ADR 0077 points 4 to
    ...    8, ADR 0079: own's session on ac-own goes to our LNS's IPv4
    ...    local address and the one on ac-own6 to its IPv6 one. The
    ...    LAC sends the three proxy LCP AVPs and the proxy
    ...    authentication; the LNS adopts both halves, so the client
    ...    runs LCP and CHAP once, with the LAC, and IPCP with the LNS,
    ...    which addresses it from its pool. Each session's flows cross
    ...    both directions.
    Ensure Own Sessions
    ${v4} =    L2TP Tunnel To    ${LEADER}    ${lns-addr}
    L2TP Tunnel Should Read    ${v4}    local-address    ${lac-addr}
    ${v6} =    L2TP Tunnel To    ${LEADER}    ${lns-addr6}
    L2TP Tunnel Should Read    ${v6}    local-address    ${lac-addr6}
    ${lns-v4} =    L2TP Tunnel To    ${LEADER}    ${lac-addr}
    L2TP Tunnel Should Read    ${lns-v4}    local-address    ${lns-addr}
    ${lns-v6} =    L2TP Tunnel To    ${LEADER}    ${lac-addr6}
    L2TP Tunnel Should Read    ${lns-v6}    local-address    ${lns-addr6}
    FOR    ${tunnel}    IN    ${lns-v4}    ${lns-v6}
        ${sub} =    L2TP Subscriber Of Tunnel    ${LEADER}    ${tunnel}[id]
        L2TP Subscriber Should Read    ${sub}    role    LNS
        L2TP Subscriber Should Read    ${sub}    proxy-lcp    ADOPTED
        L2TP Subscriber Should Read    ${sub}    proxy-authentication    ADOPTED
    END
    FOR    ${tunnel}    IN    ${v4}    ${v6}
        ${sub} =    L2TP Subscriber Of Tunnel    ${LEADER}    ${tunnel}[id]
        L2TP Subscriber Should Read    ${sub}    proxy-lcp    SENT
        L2TP Subscriber Should Read    ${sub}    proxy-authentication    SENT
    END
    FOR    ${id}    IN    1    2
        ${address} =    Session Info Field    ${own}    ${id}    ipv4-address
        Should Start With    ${address}    ${pool}.
    END

The IPv6 Underlay Carries A Computed UDP Checksum
    [Documentation]    L2TP-U6-1, L2TP-U6-2, L2TP-U6-7, L2TP-U6-8
    ...    (rfc8200 8.1, rfc6936 4; ADR 0079 points 9 to 11): every
    ...    datagram of the IPv6 tunnel in either direction, control and
    ...    data, carries a UDP checksum that verifies, never zero. Read
    ...    on the core's links to the two active members, where
    ...    tcpdump checks each one.
    Ensure Own Sessions
    ${lac-side} =    Start Core Capture    sum-lac    ${core-up1}    6    ip6 and udp port 1701
    ${lns-side} =    Start Core Capture    sum-lns    ${core-up3}    6    ip6 and udp port 1701
    FOR    ${capture}    ${name}    IN    ${lac-side}    sum-lac    ${lns-side}    sum-lns
        ${lines} =    Core Capture Lines    ${capture}    ${name}
        ${packets} =    Evaluate    [l for l in $lines if ' > ' in l and '.1701' in l]
        Should Not Be Empty    ${packets}    no IPv6 L2TP on the ${name} link: ${lines}
        ${ok} =    Evaluate    [l for l in $lines if 'udp sum ok' in l]
        ${bad} =    Evaluate    [l for l in $lines if 'bad udp cksum' in l]
        Should Be Empty    ${bad}    datagrams with a checksum that does not verify: ${bad}
        Length Should Be    ${ok}    ${{ len($packets) }}    not every datagram's checksum verified: ${lines}
    END

Both Groups Switch Over In One Commit With Every Flow Running
    [Documentation]    ADR 0069 point 10, rule 10: srg-lac moves to up2
    ...    and srg-lns to up4 in one commit, under own's four flows.
    ...    Every tunnel stays Established under its ids at both ends,
    ...    no session renegotiates and each flow loses at most a second.
    Ensure Own Sessions
    ${before} =    Own Loss
    ${tunnels} =    Established L2TP Tunnels    ${LEADER}
    Switch Groups    both-second.json    2    4
    Wait Until Keyword Succeeds    20s    1s    Own Flows Should Run Past    ${before}
    Own Loss Since Should Be Within    ${before}    ${MOVE_LOSS}
    The Tunnels Held    ${tunnels}
    Verify No Session Flaps    ${own}

Both Groups Switch Back In One Commit With Every Flow Running
    [Documentation]    The same in the other direction.
    Ensure Own Sessions
    Switch Groups    both-second.json    2    4
    ${before} =    Own Loss
    ${tunnels} =    Established L2TP Tunnels    ${LEADER}
    Switch Groups    both-first.json    1    3
    Wait Until Keyword Succeeds    20s    1s    Own Flows Should Run Past    ${before}
    Own Loss Since Should Be Within    ${before}    ${MOVE_LOSS}
    The Tunnels Held    ${tunnels}
    Verify No Session Flaps    ${own}

With Proxy Renegotiated Our LNS Runs LCP And CHAP Itself
    [Documentation]    L2TP-192 (rfc2661 9.5), ADR 0077 point 6: with
    ...    the tunnel groups' profile at RENEGOTIATE, pppd's session on
    ...    ac-pppd is authenticated twice: by our LAC, then by our LNS,
    ...    which starts LCP again on the Opened link (pppd answers it as
    ...    rfc1661 4.1 has it) and challenges under its own name before
    ...    IPCP. The LNS reads both halves RENEGOTIATED and IP crosses.
    ...    bngblaster's client cannot be the client here: it acks the
    ...    LNS's Configure-Request without sending its own. A tunnel
    ...    runs under the l2tp profile its tunnel group named when it
    ...    was opened (design/l2tp.md "The tree"), so ac-pppd's set
    ...    keys a tunnel of its own by an assignment id, opened by this
    ...    call after the commit and closed when pppd stops.
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/renegotiate.json
    ${before} =    Established L2TP Tunnels    ${LEADER}    ${lac-addr}
    ${before_ids} =    Evaluate    [t['id'] for t in $before]
    Start pppd Client
    Wait Until Keyword Succeeds    45s    1s    pppd IPv4 Addresses    ${pppoe}    ppp0
    ${log} =    pppd Log    ${pppoe}    own
    ${challenges} =    Get Regexp Matches    ${log}    rcvd \\[CHAP Challenge [^\\]]*name = "([^"]+)"    1
    ${challengers} =    Evaluate    list(dict.fromkeys($challenges))
    Should Be Equal    ${challengers}    ${{ ['vbng-lab', 'osvbng-lns'] }}    the challenges pppd answered: ${log}
    ${requests} =    Get Regexp Matches    ${log}    rcvd \\[LCP ConfReq
    ${n} =    Get Length    ${requests}
    Should Be True    ${n} >= 2    pppd saw one LCP negotiation: ${log}
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${pppoe}    ppp0
    # The LNS's one new tunnel from our LAC carries pppd's session.
    ${after} =    Established L2TP Tunnels    ${LEADER}    ${lac-addr}
    ${new} =    Evaluate    (lambda ts, ids: [t for t in ts if t['id'] not in ids])($after, $before_ids)
    Length Should Be    ${new}    1    the LNS's tunnels from our LAC: ${before} then ${after}
    ${sub} =    L2TP Subscriber Of Tunnel    ${LEADER}    ${new}[0][id]
    L2TP Subscriber Should Read    ${sub}    proxy-lcp    RENEGOTIATED
    L2TP Subscriber Should Read    ${sub}    proxy-authentication    RENEGOTIATED
    Docker Exec Should Succeed    ${pppoe}    ip route replace ${core-lo}/32 dev ppp0
    LAC Pings Through    ${pppoe}    ppp0    ${core-lo}
    [Teardown]    Put Adopt Back

# --- The CP takeover ---

Killing The Leader Resumes Every Tunnel Inside The Peer's Cycle
    [Documentation]    ADR 0070 points 5 and 6, ADR 0084 point 5,
    ...    L2TP-138: with every tunnel of the suite established (to
    ...    bngblaster's LNS, from xl2tpd, and our own two each way) and
    ...    a ping running through xl2tpd's call, the leader is killed
    ...    where it stands. The follower takes the Lease, resumes every
    ...    tunnel from its record and sends its Hello at once: the first
    ...    control message bngblaster's LNS takes after the kill comes
    ...    inside the peer's retransmission cycle of ${PEER_CYCLE} s,
    ...    so no peer clears a tunnel.
    Ensure Blaster Sessions
    Ensure Own Sessions
    ${ours}    ${sub} =    Ensure LAC Call
    ${tunnels} =    Established L2TP Tunnels    ${LEADER}
    Length Should Be    ${tunnels}    6    the tunnels before the kill: ${tunnels}
    ${pings} =    Ping Through The Call    takeover    600
    ${theirs} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    ${acquisitions} =    Count Log Lines    ${FOLLOWER}    "msg":"lease acquired"
    ${rx} =    L2TP Tunnel Counter On LNS    ${subscribers}    ${blaster-lns}    control-packets-rx
    Kill CP    ${LEADER}
    ${killed-at} =    Evaluate    time.time()    modules=time
    Wait Until Keyword Succeeds    ${PEER_CYCLE}s    0.2s
    ...    L2TP Tunnel Counter On LNS Should Exceed    ${subscribers}    ${blaster-lns}    control-packets-rx    ${rx}
    ${heard} =    Evaluate    round(time.time() - ${killed-at}, 2)    modules=time
    Log    bngblaster's LNS took the new leader's first message ${heard} s after the kill, the cycle ${PEER_CYCLE} s    console=yes
    Should Be True    ${heard} < ${PEER_CYCLE}    the first message came ${heard} s after the kill
    Wait For New Log Line    ${FOLLOWER}    "msg":"lease acquired"    ${acquisitions}    10s
    Roles Are    ${FOLLOWER_NAME}    ${LEADER_NAME}
    Set Suite Variable    ${TAKEOVER_TUNNELS}    ${tunnels}
    Set Suite Variable    ${TAKEOVER_BLASTER}    ${theirs}

No Tunnel Or Session Flapped Across The Takeover
    [Documentation]    What the takeover left: the new leader holds the
    ...    same six tunnels Established under the same ids; bngblaster's
    ...    tunnel is the same one with no session renegotiated; own's
    ...    flows run on; xl2tpd's call carried the ping through it; and
    ...    the old leader is back as a follower.
    Wait Until Keyword Succeeds    30s    1s    The Tunnels Held    ${TAKEOVER_TUNNELS}
    ${theirs} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    Should Be Equal As Integers    ${theirs}[tunnel-id]    ${TAKEOVER_BLASTER}[tunnel-id]
    Wait For L2TP Sessions On LNS    ${subscribers}    2
    Verify No Session Flaps    ${subscribers}
    Verify No Session Flaps    ${own}
    ${before} =    Own Loss
    Wait Until Keyword Succeeds    20s    1s    Own Flows Should Run Past    ${before}
    Ping Should Have Lost At Most    takeover    ${MOVE_LOSS}    timeout=90s
    The Old Leader Follows Again

No Session Flapped And Every Flow Is Verified
    [Documentation]    The end of the suite's state: every client stops,
    ...    bngblaster's reports show no session renegotiated over the
    ...    whole run, and own's flows verified with none paused.
    Stop pppd Client
    Stop BNG Blaster    ${own}
    ${flapped} =    Verify Report    ${own}    2    flows=2
    Should Be Equal As Integers    ${flapped}    0    own's sessions renegotiated
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Report Field    ${subscribers}    $r.get("sessions-flapped", 0)
    Should Be Equal As Integers    ${flapped}    0    bngblaster's sessions renegotiated
    Docker Exec    ${lac}    pkill -KILL -x dhcp6c
    Stop xl2tpd    ${lac}

*** Keywords ***
Deploy Switchover Lab
    [Documentation]    tests/29's Deploy Takeover Lab: the deploy blocks
    ...    on the CPs, which wait for the node's token, so it runs in the
    ...    background while the service account is made.
    ${standing} =    Lab Is Standing    ${lab-file}
    IF    ${standing}
        Roles From The Lease
        RETURN
    END
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Create Directory    ${TEST_LOG_DIR}
    Run And Return Rc And Output    sudo rm -rf ${CP_DATA} ${cp2-data} ${sa-dir}
    Run And Return Rc And Output    sudo mkdir -p ${CP_DATA} ${cp2-data} ${sa-dir}
    Run And Return Rc And Output    sudo chown $(id -u):$(id -g) ${sa-dir}
    ${deploy} =    Start Process
    ...    ${CLAB_DEPLOY} -t ${lab-file} --reconfigure
    ...    shell=True    stdout=${TEST_LOG_DIR}/${lab-name}-deploy.log    stderr=STDOUT
    TRY
        Wait Until Keyword Succeeds    180s    2s    Kubectl Should Succeed    get    --raw    /readyz
        Make The Service Account
    EXCEPT    AS    ${error}
        # tests/29: a deploy left running holds the deploy lock while
        # the CPs wait for a token that never comes.
        Stop A Background Deploy    ${deploy}    ${lab-file}
        Fail    ${error}
    END
    ${result} =    Wait For Process    ${deploy}    timeout=300s    on_timeout=kill
    Log    ${result.stdout}
    Should Be Equal As Integers    ${result.rc}    0    containerlab deploy failed: ${result.stdout}
    FreeRADIUS Ready    ${freeradius}

Make The Service Account
    [Documentation]    tests/29's: the chart's ServiceAccount and Role,
    ...    then the node's CA, the namespace and a token, the token last.
    Kubectl Should Succeed    create    namespace    ${cp-ns}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    helm template osvbng-cp ${repo}/deploy/helm/osvbng-cp -n ${cp-ns} -s templates/rbac.yaml | docker exec -i ${k3s} kubectl apply -n ${cp-ns} -f -
    Should Be Equal As Integers    ${rc}    0    ${out}
    ${ca} =    Docker Exec Should Succeed    ${k3s}    cat /var/lib/rancher/k3s/server/tls/server-ca.crt
    Create File    ${sa-dir}/ca.crt    ${ca}\n
    Create File    ${sa-dir}/namespace    ${cp-ns}
    ${token} =    Kubectl Should Succeed    create    token    osvbng-cp    -n    ${cp-ns}    --duration\=24h
    Create File    ${sa-dir}/token    ${token}

Destroy Switchover Lab
    FOR    ${blaster}    IN    ${subscribers}    ${own}
        Run Keyword And Ignore Error    Stop BNG Blaster    ${blaster}
    END
    Destroy Topology    ${lab-file}    ${cp}    ${cp2}    ${up1}    ${up2}    ${up3}    ${up4}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    48-l2tp-switchover    ${cover-nodes}

Lease Holder
    ${holder} =    Kubectl Should Succeed    get    lease    -n    ${cp-ns}    ${lease}    -o    jsonpath={.spec.holderIdentity}
    RETURN    ${holder}

Roles From The Lease
    ${holder} =    Lease Holder
    Should Be True    $holder in ('cp', 'cp2')    the Lease names "${holder}"
    ${other} =    Set Variable If    '${holder}' == 'cp'    cp2    cp
    Roles Are    ${holder}    ${other}

Roles Are
    [Arguments]    ${leader}    ${follower}
    Set Suite Variable    ${LEADER_NAME}    ${leader}
    Set Suite Variable    ${FOLLOWER_NAME}    ${follower}
    Set Suite Variable    ${LEADER}    clab-${lab-name}-${leader}
    Set Suite Variable    ${FOLLOWER}    clab-${lab-name}-${follower}

Kill CP
    [Documentation]    The replica dies where it stands: no release, no
    ...    goodbye to the UPs or to any peer.
    [Arguments]    ${container}
    ${rc}    ${out} =    Run And Return Rc And Output    docker kill -s KILL ${container}
    Should Be Equal As Integers    ${rc}    0    ${out}

The Old Leader Follows Again
    [Documentation]    tests/29's: the killed replica is started again
    ...    and follows the new leader.
    ${followings} =    Count Log Lines    ${FOLLOWER}    "msg":"osvbng-cp following"
    Start CP    ${FOLLOWER}
    Wait For New Log Line    ${FOLLOWER}    "msg":"osvbng-cp following"    ${followings}    60s

Groups Should Be On
    [Documentation]    srg-lac active on up<lac> and srg-lns on up<lns>,
    ...    each group's other member backup.
    [Arguments]    ${lac-member}    ${lns-member}
    ${lac-other} =    Evaluate    3 - ${lac-member}
    ${lns-other} =    Evaluate    7 - ${lns-member}
    Wait For SRG State    ${LEADER}    up-lab-${lac-member}    ACTIVE    srg=srg-lac
    Wait For SRG State    ${LEADER}    up-lab-${lac-other}    BACKUP    srg=srg-lac
    Wait For SRG State    ${LEADER}    up-lab-${lns-member}    ACTIVE    srg=srg-lns
    Wait For SRG State    ${LEADER}    up-lab-${lns-other}    BACKUP    srg=srg-lns

Core Paths Should Follow
    [Documentation]    The core's best path to srg-lac's local address
    ...    is up<lac>'s, and to srg-lns's address and pool up<lns>'s.
    [Arguments]    ${lac-member}    ${lns-member}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${lac-addr}/32    10.254.0.${lac-member}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${lns-addr}/32    10.254.0.${lns-member}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Best Path Should Be From    ${core}    ${lns-pool}    10.254.0.${lns-member}

Switch Groups
    [Documentation]    Commits one of config/cp's active-member files and
    ...    waits for the groups and the core to follow. A file that
    ...    names where the groups already are changes nothing.
    [Arguments]    ${file}    ${lac-member}    ${lns-member}
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/${file}
    Groups Should Be On    ${lac-member}    ${lns-member}
    Core Paths Should Follow    ${lac-member}    ${lns-member}

Blaster Sessions Are Up
    [Documentation]    bngblaster's two sessions on ac-blaster, both at
    ...    its LNS through our one tunnel to it.
    Sessions Established Should Be    ${subscribers}    2
    L2TP Tunnel Sessions Should Be    ${LEADER}    ${blaster-lns}    2
    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    L2TP Sessions On LNS Should Be    ${subscribers}    2

Ensure Blaster Sessions
    [Documentation]    The state the LAC cases need, made by the case:
    ...    left alone when it stands, else bngblaster started again with
    ...    the groups on their first members.
    ${ready} =    Run Keyword And Return Status    Blaster Sessions Are Up
    IF    ${ready}    RETURN
    Switch Groups    both-first.json    1    3
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Start BNG Blaster In Background    ${subscribers}
    Wait Until Keyword Succeeds    60s    1s    Blaster Sessions Are Up

LAC Bridge Counts
    [Documentation]    A member's LAC bridge in both directions (tests/45):
    ...    PPP frames from a PPPoE session encapsulated into the tunnel,
    ...    and data from the LNS bridged back to the PPPoE session.
    [Arguments]    ${logical}
    ${up} =    VPP Node Error Count    ${LEADER}    ${logical}    bng-l2tp-bridge-encap    encapsulated
    ${down} =    VPP Node Error Count    ${LEADER}    ${logical}    bng-l2tp-input4    bridged
    RETURN    ${{ {'up': $up, 'down': $down} }}

LAC Bridge Should Have Moved On
    [Arguments]    ${logical}    ${before}
    ${now} =    LAC Bridge Counts    ${logical}
    Should Be True    ${now}[up] > ${before}[up]    ${logical} encapsulated nothing into the tunnel (still ${now}[up])
    Should Be True    ${now}[down] > ${before}[down]    ${logical} bridged nothing back from the LNS (still ${now}[down])

The Blaster Tunnel Held
    [Documentation]    After a move: our tunnel to bngblaster's LNS is
    ...    the same one at the same address and port, bngblaster's is
    ...    the same tunnel with both sessions, and no session flapped.
    [Arguments]    ${ours}    ${theirs}
    ${now} =    L2TP Tunnel To    ${LEADER}    ${blaster-lns}
    FOR    ${leaf}    IN    id    local-tunnel-id    peer-tunnel-id    local-address    peer-port
        L2TP Tunnel Should Read    ${now}    ${leaf}    ${ours}[${leaf}]
    END
    L2TP Tunnel Should Read    ${now}    sessions    2
    ${after} =    L2TP Tunnel On LNS    ${subscribers}    ${blaster-lns}
    Should Be Equal As Integers    ${after}[tunnel-id]    ${theirs}[tunnel-id]
    Should Be Equal As Integers    ${after}[peer-tunnel-id]    ${theirs}[peer-tunnel-id]
    Should Be Equal    ${after}[peer-address]    ${lac-addr}
    L2TP Sessions On LNS Should Be    ${subscribers}    2
    Verify No Session Flaps    ${subscribers}

LAC Call Is Up
    [Documentation]    xl2tpd's one call: pppd runs with an address of
    ...    the pool, the one established tunnel from the LAC carries one
    ...    session, and both members of srg-lns hold it. Returns the
    ...    tunnel's state and the subscriber's l2tp block.
    pppd PID    ${lac}    plain
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac}    ppp0
    Should Start With    ${local-ip}    ${pool}.
    ${ours} =    L2TP Tunnel To    ${LEADER}    ${lac-ip}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    ${sub} =    L2TP Subscriber Of Tunnel    ${LEADER}    ${ours}[id]
    FOR    ${up}    IN    ${up3}    ${up4}
        L2TP Session Echo In VPP    ${up}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    END
    RETURN    ${ours}    ${sub}

pppd Local Address Should Be
    [Arguments]    ${lac}    ${interface}    ${expected}
    ${local}    ${peer} =    pppd IPv4 Addresses    ${lac}    ${interface}
    Should Be Equal    ${local}    ${expected}    ${interface} holds ${local}, want ${expected}

The Static Call Should Be Advertised From
    [Documentation]    user2's /32 and tagged /29 are the active member's
    ...    subscriber routes, the /29's realm and FRR's tag 100, and the
    ...    core holds both from it alone, the /29 at the policy's local
    ...    preference 50; the backup holds no subscriber route.
    [Arguments]    ${active}    ${lo-active}    ${backup}    ${lo-backup}
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${static-address}/32    ${lo-active}    100
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Path From Should Have Local Preference    ${core}    ${framed-route}    ${lo-active}    50
    Wait Until Keyword Succeeds    30s    1s
    ...    Core Should Hold No Path From    ${core}    ${static-address}/32    ${lo-backup}
    Core Should Hold No Path From    ${core}    ${framed-route}    ${lo-backup}
    ${routes} =    Subscriber Kernel Routes    ${active}
    Should Match Regexp    ${routes}    blackhole 192\\.0\\.2\\.64/29 .*realm 100
    Should Match Regexp    ${routes}    blackhole 198\\.51\\.100\\.7
    ${route} =    Docker Exec Should Succeed    ${active}    ip netns exec dataplane vtysh -c "show ip route ${framed-route}"
    Should Contain    ${route}    tag 100    FRR on ${active} reads no tag: ${route}
    Subscriber Kernel Routes Should Number    ${backup}    0

Ensure LAC Call
    [Documentation]    The state the LNS cases need, made by the case:
    ...    left alone when it stands, else a fresh xl2tpd and call with
    ...    the groups on their first members. xl2tpd tells us nothing
    ...    when it stops, so a call it left is ended by the member's
    ...    echo timeout and its tunnel cleared as an operator would. The
    ...    core's loopback is routed into the call, the far end of every
    ...    ping.
    ${ready} =    Run Keyword And Return Status    LAC Call Is Up
    IF    not ${ready}
        Switch Groups    both-first.json    1    3
        Docker Exec    ${lac}    pkill -KILL -x dhcp6c
        Stop xl2tpd    ${lac}
        ${left} =    Live L2TP Tunnels From    ${LEADER}    ${lac-ip}
        FOR    ${tunnel}    IN    @{left}
            Run Keyword And Ignore Error    Clear L2TP Tunnel    ${LEADER}    ${tunnel}[id]
        END
        Wait For No Live L2TP Tunnels From    ${LEADER}    ${lac-ip}
        Start xl2tpd    ${lac}
        LAC Places A Call    ${lac}    plain
    END
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s    LAC Call Is Up
    Docker Exec Should Succeed    ${lac}    ip route replace ${core-lo}/32 dev ppp0
    RETURN    ${ours}    ${sub}

Ensure dhcp6c Bound
    [Documentation]    dhcp6c on the call, bound: left alone when it
    ...    runs and holds both arms, else started. Returns the IA_NA
    ...    address and the delegated prefix.
    ${running} =    dhcp6c Is Running    ${lac}
    IF    not ${running}    Start dhcp6c    ${lac}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac}    ${na-pool}
    RETURN    ${address}    ${prefix}

The LNS Call Held
    [Documentation]    After a move of srg-lns: the tunnel and the call
    ...    are the same, pppd logged nothing of a renegotiation since the
    ...    log given, the echo is generated by the new active and no
    ...    longer by the old, and the tunnel's Hellos are acknowledged.
    [Arguments]    ${ours}    ${sub}    ${active}    ${backup}    ${log}
    ${hellos} =    L2TP Tunnel Counter    ${ours}    hellos-sent
    ${now}    ${sub-now} =    LAC Call Is Up
    FOR    ${leaf}    IN    id    local-tunnel-id    peer-tunnel-id    peer-port
        L2TP Tunnel Should Read    ${now}    ${leaf}    ${ours}[${leaf}]
    END
    Should Be Equal    ${sub-now}[id]    ${sub}[id]
    ${old} =    L2TP Session Echo In VPP    ${backup}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    ${new} =    L2TP Session Echo In VPP    ${active}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Sleep    6s    three echo intervals
    ${old-after} =    L2TP Session Echo In VPP    ${backup}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    ${new-after} =    L2TP Session Echo In VPP    ${active}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${new-after}[sent] > ${new}[sent]    ${active} generates no echo
    Should Be Equal As Integers    ${old-after}[sent]    ${old}[sent]    ${backup} still generates echoes while backup
    Should Be True    ${new-after}[missed] <= 1 and not ${new-after}[timed-out]    the echoes are not answered: ${new-after}
    Wait Until Keyword Succeeds    15s    1s
    ...    L2TP Tunnel Counter To Should Reach    ${LEADER}    ${lac-ip}    hellos-sent    ${{ ${hellos} + 1 }}
    ${after} =    pppd Log    ${lac}    plain
    ${since} =    Evaluate    $after[len($log):]
    Should Not Contain    ${since}    LCP ConfReq    pppd renegotiated LCP: ${since}
    Should Not Contain    ${since}    IPCP ConfReq    pppd renegotiated IPCP: ${since}

LAC Pings Through
    [Documentation]    tests/46's: three pings out of a pppd interface,
    ...    bound to it, answered.
    [Arguments]    ${node}    ${ifname}    ${target}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${node}    ping -c 3 -i 0.3 -W 2 -I ${ifname} ${target}

Lease Should Have Been Renewed
    [Documentation]    tests/46's: the IA_NA expires later than the
    ...    instant given, so a Reply to a Renew moved it on.
    [Arguments]    ${sub}    ${expiry}
    ${lease} =    L2TP Subscriber IPv6 Lease    ${LEADER}    ${sub}[id]
    Should Be True    int($lease['ia-na']['expires-at']) > int($expiry)    the IA_NA still expires at ${expiry}: ${lease}

Ping Through The Call
    [Documentation]    A 10 pps ping of the core's loopback out of the
    ...    call, count packets long, detached; its summary in
    ...    /tmp/ping-<name>.txt in the LAC node.
    [Arguments]    ${name}    ${count}
    Docker Exec    ${lac}    rm -f /tmp/ping-${name}.txt
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${lac} sh -c "ping -c ${count} -i 0.1 -W 1 -I ppp0 ${core-lo} > /tmp/ping-${name}.txt 2>&1"
    Should Be Equal As Integers    ${rc}    0    ${out}
    RETURN    ${name}

Ping Summary
    [Arguments]    ${name}
    ${out} =    Docker Exec Should Succeed    ${lac}    grep -E "packets transmitted" /tmp/ping-${name}.txt
    ${m} =    Get Regexp Matches    ${out}    (\\d+) packets transmitted, (\\d+) received    1    2
    Should Not Be Empty    ${m}    ${out}
    RETURN    ${m}[0][0]    ${m}[0][1]

Ping Should Have Lost At Most
    [Documentation]    Waits for the ping to end and bounds its loss.
    [Arguments]    ${name}    ${most}    ${timeout}=40s
    ${sent}    ${received} =    Wait Until Keyword Succeeds    ${timeout}    1s    Ping Summary    ${name}
    ${lost} =    Evaluate    ${sent} - ${received}
    Log    the ping through the call lost ${lost} of ${sent}    console=yes
    Should Be True    ${lost} <= ${most}    the ping through the call lost ${lost} of ${sent}

Own Sessions Are Up
    [Documentation]    own's two sessions, each through our LAC to our
    ...    LNS (one tunnel per underlay family), with all four flows
    ...    verified.
    Sessions Established Should Be    ${own}    2
    Verify Traffic Flowing    ${own}    2    flows=2
    L2TP Tunnel Sessions Should Be    ${LEADER}    ${lns-addr}    1
    L2TP Tunnel Sessions Should Be    ${LEADER}    ${lns-addr6}    1

Ensure Own Sessions
    ${ready} =    Run Keyword And Return Status    Own Sessions Are Up
    IF    ${ready}    RETURN
    Switch Groups    both-first.json    1    3
    Run Keyword And Ignore Error    Stop BNG Blaster    ${own}
    Start BNG Blaster In Background    ${own}
    Wait Until Keyword Succeeds    60s    1s    Own Sessions Are Up

Own Loss
    [Documentation]    own's per session and direction loss and receive
    ...    counts, from session-info.
    ${counts} =    Create Dictionary
    FOR    ${id}    IN    1    2
        ${rc}    ${out} =    BNG Blaster CLI Command    ${own}    session-info session-id ${id}
        Should Be Equal As Integers    ${rc}    0    ${out}
        ${t} =    Evaluate    json.loads($out)["session-info"]["session-traffic"]    modules=json
        Set To Dictionary    ${counts}    ${id}=${t}
    END
    RETURN    ${counts}

Own Flows Should Run Past
    [Documentation]    Every flow of both sessions has received more than
    ...    it had.
    [Arguments]    ${before}
    ${now} =    Own Loss
    FOR    ${id}    IN    1    2
        FOR    ${dir}    IN    upstream    downstream
            ${key} =    Set Variable    ${dir}-ipv4-rx-packets
            Should Be True    ${now}[${id}][${key}] > ${before}[${id}][${key}] + 20    session ${id} ${dir} did not run on: ${now}[${id}]
        END
    END

Own Loss Since Should Be Within
    [Arguments]    ${before}    ${most}
    ${now} =    Own Loss
    FOR    ${id}    IN    1    2
        FOR    ${dir}    IN    upstream    downstream
            ${key} =    Set Variable    ${dir}-ipv4-loss
            ${lost} =    Evaluate    ${now}[${id}][${key}] - ${before}[${id}][${key}]
            Log    session ${id} lost ${lost} ${dir} packets across the move    console=yes
            Should Be True    ${lost} <= ${most}    session ${id} lost ${lost} ${dir} packets
        END
    END

The Tunnels Held
    [Documentation]    The tunnels established before are established
    ...    now under the same ids, addresses and ports.
    [Arguments]    ${before}
    ${now} =    Established L2TP Tunnels    ${LEADER}
    ${was} =    Evaluate    sorted((t['id'], t['local-tunnel-id'], t['peer-tunnel-id'], t['local-address'], t['peer-address'], t['peer-port']) for t in $before)
    ${is} =    Evaluate    sorted((t['id'], t['local-tunnel-id'], t['peer-tunnel-id'], t['local-address'], t['peer-address'], t['peer-port']) for t in $now)
    Should Be Equal    ${is}    ${was}    the established tunnels changed

Start pppd Client
    [Documentation]    pppd on circuit ac-pppd from a clean start: one
    ...    still running is killed first and its log emptied.
    Stop pppd Client
    Docker Exec Should Succeed    ${pppoe}    : > /var/log/pppd-own.log
    ${rc}    ${out} =    Run And Return Rc And Output    docker exec -d ${pppoe} pppd call own
    Should Be Equal As Integers    ${rc}    0    ${out}

Stop pppd Client
    [Documentation]    SIGTERM, pppd's own close, then whatever is left
    ...    killed.
    # The image carries pidof, not pkill.
    Docker Exec    ${pppoe}    kill -TERM $(pidof pppd)
    Wait Until Keyword Succeeds    15s    1s    pppd Should Be Gone    ${pppoe}    own
    Docker Exec    ${pppoe}    kill -KILL $(pidof pppd)

Put Adopt Back
    Stop pppd Client
    Configure CP Should Succeed    ${LEADER}    ${CURDIR}/config/cp/adopt.json

Start Core Capture
    [Documentation]    tcpdump -vv (each UDP checksum verified) on one
    ...    of the core's links in its namespace, for the seconds given,
    ...    into ${TEST_LOG_DIR}/48-<name>.txt.
    [Arguments]    ${name}    ${ifname}    ${seconds}    ${filter}
    ${file} =    Set Variable    ${TEST_LOG_DIR}/48-${name}.txt
    Create Directory    ${TEST_LOG_DIR}
    Remove File    ${file}
    Remove File    ${file}.err
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${core}
    ${handle} =    Start Process    sudo    nsenter    -t    ${pid}    -n    timeout    -s    INT    ${seconds}
    ...    tcpdump    -i    ${ifname}    -l    -nn    -vv    ${filter}
    ...    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}

Core Capture Lines
    [Arguments]    ${handle}    ${name}
    Wait For Process    ${handle}    timeout=60s
    ${out} =    Get File    ${TEST_LOG_DIR}/48-${name}.txt
    ${lines} =    Evaluate    [l for l in $out.splitlines() if l.strip()]
    RETURN    ${lines}
