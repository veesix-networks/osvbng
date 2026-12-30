# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The L2TP LNS against xl2tpd as the LAC and pppd as the subscriber behind
it (vbng #561, design/l2tp.md "The lab" and "An LNS session, step by
step" with ADR 0087; research/l2tp.md "xl2tpd" and "Linux kernel
pppol2tp" for what the oracle does and cannot do). AAA is LOCAL. Two
tunnel groups, each in a resilience group of its own, since the member
holds one tunnel group at a local address: tg-lac, whose peers are the
two LACs, at srg-1's 192.0.2.1, and tg-flood, whose one peer is an
address of the core host the raw sender binds, at srg-2's 192.0.2.2.

Two LACs, because xl2tpd picks its data path when it starts: lac1 runs
with `force userspace` (pppd on a pty: the frames are what LCP agreed,
and the Length bit is the section's to set) and lac2 on the host
kernel's pppol2tp (0xFF 0x03 before every frame, never the Length
bit). lac2's peer entry holds a secret and lac1's does not. A LAC
section is one kind of call: `plain` (CHAP), `pap`, `lenbit` on lac1,
`kernel` and `auth` (the LAC challenges too) on lac2. Each section's
pppd carries the section's name as its linkname, so the suite finds a
call's pppd, its interface (ppp0) and its log by the section.

What the oracle cannot send is sent by tests/lib/l2tp-send.py from the
core host: a first SCCRQ from an address outside every peer, one with
another Ver in its header, a flood of them, and two calls on one
tunnel (xl2tpd holds one call per section and one tunnel per section).

xl2tpd sends no Calling Number, so a session is selected on our side
by its tunnel (the one established tunnel from the LAC's address) and
its session ids.

IPv6 inside a session (vbng #593, design/l2tp.md "IPv6 inside an LNS
session", ADR 0087 points 22 to 27) is the last ten cases. The member
advertises by itself every ra-interval, so a case that proves the
answer to a Router Solicitation sends it with tests/lib/rs-send.py at
a moment it chose: more than MIN_DELAY_BETWEEN_RAS after the last
advertisement and well before the next unsolicited one is due, and it
reads the member's counters beside the arrival time. DHCPv6 is
wide-dhcpv6's dhcp6c beside pppd, which speaks DHCPv6 and nothing
else, so the Router Solicitation, SLAAC and the default route of a
LAC stay its kernel's. The subscriber profile `homes` gives a session
all three sources (a SLAAC prefix, an IA_NA address, a delegated
prefix); `homes-dhcp6` has no SLAAC source, and the one case that
needs it puts tg-lac on it over gNMI and puts `homes` back.

Every case makes its own state (Ensure Session, Quiet The LACs) and
reads counters as deltas, so the suite runs twice on a standing lab
and a case runs alone (ADR 0063).

What this suite does not prove, for the reasons research/l2tp.md
gives: proxy LCP and proxy authentication (xl2tpd sends neither), data
sequencing, hidden AVPs, a LAC on a source port other than 1701, an
IPv6 underlay (xl2tpd is IPv4 only), a wrong Challenge Response (the
Go tests'), an accounting Stop (tests/47) and a switchover (tests/48),
which is also where a solicitation and a Renew after a switchover are
proven (ADR 0087 point 27). A solicitation that fails rfc4861 6.1.1
(L2TP-V6-1) and one on a backup member (L2TP-V6-8) are the perf
scenario's byte checks: the LAC's kernel will not send the first and
this lab has one member.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../gnmi.robot
Resource            ../l2tp.robot

Suite Setup         Deploy L2TP LNS Lab
Suite Teardown      Destroy L2TP LNS Lab

*** Variables ***
${lab-name}         osvbng-l2tp-lns
${lab-file}         ${CURDIR}/46-l2tp-lns.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${lac1}             clab-${lab-name}-lac1
${lac2}             clab-${lab-name}-lac2
${core}             clab-${lab-name}-core
${kea}              clab-${lab-name}-kea
# What kea-dhcp6 gives a relayed session (ADR 0106): the text an
# address of its pool starts with, 2001:db8:2::e00 to ::e4f, and the
# shape of a /56 of its pd-pool 2001:db8:3f0::/44. Neither is in a
# range the control plane's own pools hand out first.
${kea-na-pool}      2001:db8:2::e
${kea-pd-pattern}    ^2001:db8:3f[0-9a-f]:[0-9a-f:]*/56$
${cover-nodes}      cp up1
${logical-up}       up-lab-1
# srg-1's local address in the default instance: the address the LACs
# open their tunnels to (ADR 0069 point 3), tg-lac's. srg-2's is
# tg-flood's, the raw sender's.
${local}            192.0.2.1
${flood-local}      192.0.2.2
${lac1-ip}          10.100.0.11
${lac2-ip}          10.100.0.12
# The host behind the core, in the core link's own subnet.
${core-ip}          10.100.0.2
${core-ip6}         2001:db8:ffff::2
# Two more addresses of the core host, for the raw sender: the one peer
# of tg-flood, and a source no tunnel group's peers hold.
${flood-ip}         10.100.0.21
${outside-ip}       10.100.0.99
# What the configuration gives a subscriber: the pool's first three
# octets, the gateway (ci-lo0's address) and the SLAAC pool's prefix.
${pool}             10.1.1
${gateway}          10.1.1.1
${slaac}            2001:db8:3:
# The tunnel profile's host-name: the Host Name of our SCCRP and the
# Name of our CHAP Challenge (ADR 0087 point 7).
${host-name}        osvbng-lns
# The l2tp profile's echo leaves.
${echo-interval}    2
${echo-misses}      3
${SEND}             /lib/l2tp-send.py
${UDP_TOOL}         /lib/udp-tool.py
# What the configuration gives a subscriber over DHCPv6 (vbng #593):
# the text an address of the IA_NA pool starts with, and the shape of
# a /56 of the pd-pool 2001:db8:300::/40.
${na-pool}          2001:db8:2:
${pd-pattern}       ^2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56$
# The l2tp profile's ipv6 leaves, and the Router Lifetime the LNS makes
# of the first (three intervals).
${ra-interval}      6
${ra-lifetime}      18
${dns6}             2001:db8::53
${preferred}        60
${valid}            120
${renewal-time}     15
# rfc4861 10: MAX_RA_DELAY_TIME and MIN_DELAY_BETWEEN_RAS, in seconds.
${ra-delay}         0.5
${ra-floor}         3
# The suite's own timing. A solicitation leaves ${ra-quiet} s after the
# last advertisement seen: past the floor, so its answer is not held
# back, and ${ra-interval} s minus that before the next unsolicited
# one, so what arrives inside the delay is the answer. ${ra-margin} is
# what an arrival time may be off by here (the member's RA process
# waking, the tunnel, the reader's own scheduling).
${ra-quiet}         3.5
${ra-margin}        0.3
# A flood from one session: ${flood-count} solicitations at
# ${flood-rate} a second.
${flood-count}      300
${flood-rate}       100
# The member's node for a solicitation out of an L2TP session and its
# counters as the stats segment names them (the node registers its
# reasons as text): handed to the RA sender, over the session's intake
# limit, failing rfc4861 6.1.1, and on a session with no RA state.
${rs-node}          bng-srg-l2tp-rs
${rs-handed}        RS handed to the RA sender
${rs-limited}       RS over the per-session intake limit, dropped
${rs-invalid}       RS failing rfc4861 validation, dropped
${rs-no-ra}         RS on a session without RA parameters, dropped
# The l2tp component's DHCPv6 counters under statistics/state/counters
# (design/l2tp.md: the pppoe leaves' names).
${dhcp6-advertises}    dhcpv6-advertises
${dhcp6-replies}    dhcpv6-replies
${dhcp6-releases}    dhcpv6-releases
${dhcp6-declines}    dhcpv6-declines

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    ${logical-up}

The Member Holds The Group's Local Address
    [Documentation]    L2TP-TR-1 (ADR 0069 point 2): the address the
    ...    LACs open their tunnels to is the group's, held by the
    ...    member before any tunnel exists.
    Wait Until Keyword Succeeds    30s    1s
    ...    Member Should Own Local Address    ${up1}    srg-1    ${local}
    Wait Until Keyword Succeeds    30s    1s
    ...    Member Should Own Local Address    ${up1}    srg-2    ${flood-local}

A Tunnel And A Session Come Up From The Minimal AVP Set
    [Documentation]    L2TP-59, L2TP-67, L2TP-97, L2TP-101, L2TP-134 to
    ...    L2TP-136, L2TP-142, L2TP-174, L2TP-175, L2TP-V3-4, L2TP-TR-10,
    ...    L2TP-TR-11 (rfc2661 5.1, 6.1 to 6.3, 6.6 to 6.8, 7.2.1 and
    ...    7.4.2; ADR 0087 points 1 and 2): xl2tpd's SCCRQ, ICRQ and
    ...    ICCN are the least a LAC may send (no Tie Breaker, no
    ...    Challenge, Bearer Type 0, no Calling or Called Number, no
    ...    proxy AVP). The tunnel group accepts the SCCRQ from its
    ...    peer's address and port 1701, each side holds the other's
    ...    assigned ids, the session is installed on the member at the
    ...    ICCN and, with no proxy AVP to adopt, the LNS runs LCP,
    ...    authentication and IPCP itself through the pipeline.
    Quiet The LACs
    ${before} =    L2TP Counters    ${cp}
    ${drops} =    L2TP Drops    ${cp}
    ${circuit} =    L2TP Circuit Counters In VPP    ${up1}    ${lac1-ip}/32
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    # The tunnel as we hold it: a responder's, of the tunnel group whose
    # peers hold the LAC's address.
    L2TP Tunnel Should Read    ${ours}    role    LNS
    L2TP Tunnel Should Read    ${ours}    state    ESTABLISHED
    L2TP Tunnel Should Read    ${ours}    circuit    tg-lac
    L2TP Tunnel Should Read    ${ours}    network-instance    default
    L2TP Tunnel Should Read    ${ours}    resilience-group    srg-1
    L2TP Tunnel Should Read    ${ours}    tunnel-profile    lns
    L2TP Tunnel Should Read    ${ours}    local-address    ${local}
    L2TP Tunnel Should Read    ${ours}    peer-address    ${lac1-ip}
    L2TP Tunnel Should Read    ${ours}    peer-port    1701
    L2TP Tunnel Should Read    ${ours}    local-host-name    ${host-name}
    L2TP Tunnel Should Read    ${ours}    peer-host-name    lac1
    L2TP Tunnel Should Read    ${ours}    peer-vendor-name    xelerance.com
    L2TP Tunnel Should Read    ${ours}    peer-receive-window    4
    L2TP Tunnel Should Read    ${ours}    sessions    1
    Should Not Be True    $ours.get('authenticated', False)    a tunnel with no secret reads authenticated
    # The same tunnel as xl2tpd holds it: its Local is our peer's id and
    # its Remote the id our SCCRP assigned.
    ${log} =    xl2tpd Log    ${lac1}
    ${ids} =    Get Regexp Matches    ${log}    Connection established to 192\\.0\\.2\\.1, 1701\\.\\s+Local: (\\d+), Remote: (\\d+)    1    2
    Should Not Be Empty    ${ids}    xl2tpd logged no established connection: ${log}
    Should Be Equal As Integers    ${ids}[-1][0]    ${ours}[peer-tunnel-id]    the Assigned Tunnel ID of the SCCRQ
    Should Be Equal As Integers    ${ids}[-1][1]    ${ours}[local-tunnel-id]    the Assigned Tunnel ID of our SCCRP
    # The session: an LNS's, with nothing adopted from the LAC.
    L2TP Subscriber Should Read    ${sub}    role    LNS
    L2TP Subscriber Should Read    ${sub}    tunnel    ${ours}[id]
    L2TP Subscriber Should Read    ${sub}    proxy-lcp    RENEGOTIATED
    L2TP Subscriber Should Read    ${sub}    proxy-authentication    RENEGOTIATED
    L2TP Subscriber Should Read    ${sub}    calling-number    ${EMPTY}
    Should Be True    int($sub['local-session-id']) > 0 and int($sub['peer-session-id']) > 0    the session ids: ${sub}
    ${state} =    Subscriber State    ${cp}    ${sub}[id]
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac1}    ppp0
    Should End With    ${state}[access-protocol]    L2TP
    Should Be Equal    ${state}[status]    ESTABLISHED
    Should Be Equal    ${state}[circuit]    tg-lac
    Should Be Equal    ${state}[resilience-group]    srg-1
    Should Be Equal    ${state}[username]    user1
    Should Be Equal    ${state}[ipv4-address]    ${local-ip}
    # An LNS session has no MAC (ADR 0071 point 2, ADR 0087 point 5).
    Dictionary Should Not Contain Key    ${state}    mac-address
    Should Be Equal    ${peer-ip}    ${gateway}    the address IPCP gave pppd for its peer
    # The entities on the member, by the ids both ends hold.
    ${tunnel} =    L2TP Tunnel Show Block    ${up1}    ${ours}[local-tunnel-id]
    Should Match Regexp    ${tunnel}    \\] ${local} id ${ours}[local-tunnel-id] to ${lac1-ip} port 1701 id ${ours}[peer-tunnel-id] vrf 0, 1 session\\(s\\)    the tunnel entity: ${tunnel}
    Should Not Contain    ${tunnel}    UNREACHABLE
    ${session} =    L2TP Session Show Block    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Match Regexp    ${session}    peer-id ${sub}[peer-session-id] ${local-ip} vrf 0 mtu \\d+ mss \\d+ \\d+ group srg-1    the session entity: ${session}
    Should Not Contain    ${session}    backup
    # One tunnel and one call accepted, none opened by us, nothing
    # refused or dropped on the way, and the first SCCRQ inside the
    # tunnel group's own setup limit.
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-accepted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-accepted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-opened    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-opened    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-refused    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-refused    0
    ${drops-after} =    L2TP Drops    ${cp}
    Should Be Equal    ${drops-after}    ${drops}    the component dropped on a clean setup
    ${circuit-after} =    L2TP Circuit Counters In VPP    ${up1}    ${lac1-ip}/32
    Should Be True    ${circuit-after}[setup-rx] > ${circuit}[setup-rx]    the SCCRQ was not redirected by tg-lac's circuit: ${circuit-after}
    Should Be Equal As Integers    ${circuit-after}[setup-limited]    ${circuit}[setup-limited]
    Should Be Equal As Integers    ${circuit-after}[peer-refused]    ${circuit}[peer-refused]

LCP CHAP And PAP Complete Against pppd
    [Documentation]    L2TP-192, L2TP-RAD-43 (rfc1661 5.3 and 6.2,
    ...    rfc1994, rfc1334; ADR 0077 point 6, ADR 0087 point 7): the
    ...    LNS negotiates LCP and authenticates the subscriber itself
    ...    through the pipeline, CHAP first with the tunnel profile's
    ...    host-name as the Name of its Challenge, and PAP for a peer
    ...    that Naks CHAP. One profile (CHAP_THEN_PAP) serves both.
    # CHAP: pppd refuses PAP.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    CHAP authentication succeeded
    ${log} =    pppd Log    ${lac1}    plain
    Should Match Regexp    ${log}    rcvd \\[CHAP Challenge [^\\]]*name = "${host-name}"\\]    the Name of our Challenge: ${log}
    Should Not Contain    ${log}    PAP authentication
    ${state} =    Subscriber State    ${cp}    ${sub}[id]
    Should Be Equal    ${state}[username]    user1
    L2TP Subscriber Should Read    ${sub}    proxy-authentication    RENEGOTIATED
    # PAP: pppd refuses CHAP, Naks our offer and is asked again.
    ${before} =    L2TP Counters    ${cp}
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    pap
    Wait For pppd Log    ${lac1}    pap    PAP authentication succeeded
    ${log} =    pppd Log    ${lac1}    pap
    Should Match Regexp    ${log}    sent \\[LCP ConfNak [^\\]]*<auth pap>    pppd did not Nak CHAP for PAP: ${log}
    Should Not Contain    ${log}    CHAP authentication
    ${state} =    Subscriber State    ${cp}    ${sub}[id]
    Should Be Equal    ${state}[username]    user3
    Should Be Equal    ${state}[status]    ESTABLISHED
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-accepted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-refused    0
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}

IPCP And IPv6CP Complete Against pppd
    [Documentation]    L2TP-189, L2TP-TR-19 (rfc1332 3.2, rfc5072 4,
    ...    rfc1661 5.8; ADR 0087 points 5 and 6): pppd asks for Van
    ...    Jacobson compression in IPCP, which the LNS rejects, and
    ...    IPCP opens with the pool's address and the gateway; with
    ...    +ipv6 IPv6CP opens and each side holds a link-local of the
    ...    interface identifiers agreed, ours suggested with no MAC to
    ...    derive it from. pppd's own Echo-Requests are answered by the
    ...    member in Opened (the echo offload). The last block needs
    ...    the Router Advertisement the member sends for an LNS session
    ...    (ADR 0087 point 6, a osvbng-vpp change of vbng #561): the
    ...    SLAAC prefix and the default route pppd's kernel learns from
    ...    it, and IPv6 forwarded both ways.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac1}    ppp0
    Should Start With    ${local-ip}    ${pool}.
    Should Be Equal    ${peer-ip}    ${gateway}
    ${log} =    pppd Log    ${lac1}    plain
    Should Match Regexp    ${log}    sent \\[IPCP ConfReq [^\\]]*<compress VJ    pppd did not ask for VJ compression, so its rejection is unproven: ${log}
    Should Match Regexp    ${log}    rcvd \\[IPCP ConfRej [^\\]]*<compress VJ    the LNS did not reject IP-Compression-Protocol: ${log}
    # IPv6CP: the link-local pair.
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    ${link-local} =    pppd IPv6 Addresses    ${lac1}    ppp0    link
    Should Not Be Empty    ${link-local}    ppp0 holds no link-local address after IPv6CP
    ${log} =    pppd Log    ${lac1}    plain
    ${lls} =    Get Regexp Matches    ${log}    local\\s+LL address (fe80::[0-9a-f:]+)[\\s\\S]*?remote LL address (fe80::[0-9a-f:]+)    1    2
    Should Not Be Empty    ${lls}    pppd logged no link-local pair: ${log}
    Should Not Be Equal    ${lls}[-1][0]    ${lls}[-1][1]    both ends hold one interface identifier
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Block Should Contain    ${sub}    ipv6 slaac ${slaac}
    # pppd's Echo-Requests (every 2 s, five misses drop its link) are
    # answered by the member.
    ${replied} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    echo_replied
    Wait Until Keyword Succeeds    15s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    echo_replied    ${replied}
    pppd PID    ${lac1}    plain
    # From here on: the member's Router Advertisement (ADR 0087 point 6).
    ${packets} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Wait Until Keyword Succeeds    20s    1s
    ...    pppd Should Hold A Global Address In    ${lac1}    ppp0    ${slaac}
    ${routes} =    Docker Exec Should Succeed    ${lac1}    ip -6 route show default dev ppp0
    Should Contain    ${routes}    default    no IPv6 default route through ppp0: ${routes}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ppp0 ${core-ip6}
    ${packets-after} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${packets-after}[rx6] > ${packets}[rx6] and ${packets-after}[tx6] > ${packets}[tx6]    IPv6 did not move both ways: ${packets-after}

Traffic Forwards Both Ways
    [Documentation]    L2TP-13, L2TP-14, L2TP-58, L2TP-66, L2TP-103,
    ...    L2TP-TR-1 to L2TP-TR-3, L2TP-TR-7 (rfc2661 3.1 and 5.3; ADR
    ...    0073 points 1 to 4): the member decapsulates what the LAC
    ...    sends with our ids and encapsulates toward the LAC with its
    ...    ids, to the port its SCCRQ came from. A ping and a UDP
    ...    exchange started by the subscriber, and both started by the
    ...    host behind the core, each answered through the tunnel.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac1}    ppp0
    ${errors} =    L2TP Input Errors
    ${decap} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    decapsulated
    ${encap} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-encap4    encapsulated
    ${packets} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    # The LAC is on the core link itself, so the host's address is
    # routed into the session for the exchanges: what the LAC node
    # answers the host with (an Echo Reply, a datagram) goes through
    # the tunnel as what it sends does, not across the link.
    Docker Exec Should Succeed    ${lac1}    ip route replace ${core-ip}/32 dev ppp0
    # ICMP, from each end.
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${core}    ping -c 3 -i 0.3 -W 2 ${local-ip}
    # UDP, from each end.
    Run And Return Rc And Output    docker exec -d ${core} python3 ${UDP_TOOL} echo --port 7046 --seconds 10
    Run And Return Rc And Output    docker exec -d ${lac1} python3 ${UDP_TOOL} echo --port 7047 --seconds 10
    Sleep    1s    the two echo servers bind
    ${out} =    Docker Exec Should Succeed    ${lac1}    python3 ${UDP_TOOL} send --dst ${core-ip} --dport 7046 --bind ${local-ip} --count 3 --wait-reply 3
    ${up} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${up}[reply_from]    ${core-ip}    the subscriber's datagram was not answered through the tunnel: ${up}
    ${out} =    Docker Exec Should Succeed    ${core}    python3 ${UDP_TOOL} send --dst ${local-ip} --dport 7047 --count 3 --wait-reply 3
    ${down} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${down}[reply_from]    ${local-ip}    the host's datagram was not answered by the subscriber: ${down}
    # What the member counted: both directions, on this session, with
    # nothing dropped at the input.
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    decapsulated    ${decap}
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-encap4    encapsulated    ${encap}
    ${packets-after} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${packets-after}[rx] >= ${packets}[rx] + 10 and ${packets-after}[tx] >= ${packets}[tx] + 10    the session carried less than the exchanges sent: ${packets} then ${packets-after}
    ${errors-after} =    L2TP Input Errors
    Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames of a forwarding session
    # The entities carry both ends' ids and the group.
    ${tunnel} =    L2TP Tunnel Show Block    ${up1}    ${ours}[local-tunnel-id]
    Should Match Regexp    ${tunnel}    \\] ${local} id ${ours}[local-tunnel-id] to ${lac1-ip} port 1701 id ${ours}[peer-tunnel-id] vrf 0, 1 session\\(s\\)    ${tunnel}
    Should Not Contain    ${tunnel}    UNREACHABLE
    Session Block Should Contain    ${sub}    group srg-1
    [Teardown]    Docker Exec    ${lac1}    ip route del ${core-ip}/32 dev ppp0

A Second Session Joins The Tunnel
    [Documentation]    L2TP-96 (rfc2661 5.1, "multiple sessions may
    ...    exist within the tunnel"): a second ICRQ on the established
    ...    tunnel is a second call on it, with a session id of its own,
    ...    and the first session is not disturbed. xl2tpd cannot place
    ...    it: it holds one call per section and one tunnel per
    ...    section, and a call placed by its tunnel's number ("c <id>"
    ...    on the control pipe) ends xl2tpd 1.3.18 in a segmentation
    ...    fault as the call is established. The raw sender is the LAC
    ...    here, as tg-flood's peer: it opens a tunnel, places two
    ...    calls on it and speaks no PPP, so the proof is the control
    ...    channel's and the LNS's own LCP: each call is answered with
    ...    an id of its own, both are sessions of the one tunnel on the
    ...    CP and on the member, and the LNS's Configure-Requests keep
    ...    coming on the first session's id after the second is up.
    ...    PPP to the end on a second session of one tunnel is not
    ...    proven on this rig.
    Quiet The LACs
    Wait For No Live L2TP Tunnels From    ${cp}    ${flood-ip}
    ${before} =    L2TP Counters    ${cp}
    Docker Exec Should Succeed    ${core}    : > /tmp/l2tp-calls.json
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${core} sh -c "python3 ${SEND} --src ${flood-ip} --dst ${flood-local} --tunnel-id 4605 --calls 2 --wait 12 > /tmp/l2tp-calls.json"
    Should Be Equal As Integers    ${rc}    0    the sender did not start: ${out}
    # While the sender holds the tunnel: one tunnel from its address,
    # two sessions on it, here and on the member.
    Wait For L2TP Tunnel Sessions    ${cp}    ${flood-ip}    2    10s
    ${ours} =    L2TP Tunnel To    ${cp}    ${flood-ip}
    L2TP Tunnel Should Read    ${ours}    circuit    tg-flood
    L2TP Tunnel Should Read    ${ours}    peer-tunnel-id    4605
    Wait For L2TP Sessions In VPP    ${up1}    2    10s
    ${tunnel} =    L2TP Tunnel Show Block    ${up1}    ${ours}[local-tunnel-id]
    Should Contain    ${tunnel}    2 session(s)    ${tunnel}
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-accepted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-accepted    2
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-refused    0
    # The sender's side, once it has closed the tunnel with its StopCCN.
    ${out} =    Wait Until Keyword Succeeds    25s    1s
    ...    Docker Exec Should Succeed    ${core}    test -s /tmp/l2tp-calls.json && cat /tmp/l2tp-calls.json
    ${report} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${report}[error]    ${None}    the exchange did not complete: ${report}
    Should Be Equal As Integers    ${report}[tunnel][peer]    ${ours}[local-tunnel-id]    the Assigned Tunnel ID of our SCCRP
    ${first}    ${second} =    Set Variable    ${report}[calls]
    # Each ICRP came to the Session ID its ICRQ assigned and carries an
    # id of ours, a different one for each call.
    Should Be Equal As Integers    ${first}[icrp-session-id]    ${first}[assigned]
    Should Be Equal As Integers    ${second}[icrp-session-id]    ${second}[assigned]
    Should Be True    ${first}[peer] > 0 and ${second}[peer] > 0 and ${first}[peer] != ${second}[peer]    two calls of one tunnel share a session id: ${report}[calls]
    # The LNS runs LCP on each: Configure-Requests (0xC021, code 1) to
    # each call's own id, and to the first after the second was up.
    ${lcp} =    Evaluate    [d for d in $report['data'] if d['tunnel-id'] == 4605 and d['ppp'].startswith('ff03c02101')]
    ${to-first-after} =    Evaluate    [d for d in $lcp if d['session-id'] == $first['assigned'] and d['at'] > $second['at']]
    ${to-second} =    Evaluate    [d for d in $lcp if d['session-id'] == $second['assigned']]
    Should Not Be Empty    ${to-first-after}    the first session heard nothing from the LNS after the second call: ${report}[data]
    Should Not Be Empty    ${to-second}    the second session heard nothing from the LNS: ${report}[data]
    # The StopCCN ended the tunnel and both sessions.
    Wait For No Live L2TP Tunnels From    ${cp}    ${flood-ip}
    Wait For L2TP Sessions In VPP    ${up1}    0

Both PPP Framing Forms Are Received
    [Documentation]    L2TP-103, L2TP-TR-20 (rfc2661 5.3, rfc1662 3.2;
    ...    ADR 0072 point 3, ADR 0079 point 4): the LNS accepts ACFC
    ...    and rejects PFC, and asks for ACFC itself. On the userspace
    ...    path the frames of pppd's LCP negotiation carry 0xFF 0x03
    ...    and, once LCP agreed ACFC, everything after it comes
    ...    without, pppd's own Echo-Requests included (the host's
    ...    ppp_async keeps the octets only on LCP codes 1 to 7); on the
    ...    kernel path the host's pppol2tp writes them before every
    ...    frame. The form is read on the wire as it reaches the member
    ...    (the two octets behind the six octet data header), and
    ...    under each the session forwards with nothing dropped at the
    ...    input: the member decides per packet.
    # The userspace path: both forms on one session, so the capture
    # starts before the call and holds the session's LCP negotiation.
    Quiet The LACs
    ${with} =    Start UP Capture    with-ac    25    src host ${lac1-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0 and udp[14:2] \=\= 0xff03
    ${without} =    Start UP Capture    without-ac    25    src host ${lac1-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0 and udp[14:2] !\= 0xff03
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    20s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    ${log} =    pppd Log    ${lac1}    plain
    Should Match Regexp    ${log}    rcvd \\[LCP ConfRej [^\\]]*<pcomp>    the LNS did not reject PFC: ${log}
    Should Match Regexp    ${log}    rcvd \\[LCP ConfAck [^\\]]*<accomp>    the LNS did not accept ACFC: ${log}
    Should Match Regexp    ${log}    rcvd \\[LCP ConfReq [^\\]]*<accomp>    the LNS did not ask for ACFC: ${log}
    ${errors} =    L2TP Input Errors
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    ${with-lines} =    UP Capture Lines    ${with}    with-ac
    ${without-lines} =    UP Capture Lines    ${without}    without-ac
    # pppd leaves the octets out of what it sends only when LCP gave it
    # leave to (rfc1661 6.6: the option is the receiver's to grant),
    # which the LNS's own Configure-Request does.
    Should Not Be Empty    ${without-lines}    no frame without 0xFF 0x03 reached the member from the userspace LAC: pppd did not compress the address and control fields after LCP
    Should Not Be Empty    ${with-lines}    no frame with 0xFF 0x03 (pppd's LCP negotiation) reached the member from the userspace LAC
    ${errors-after} =    L2TP Input Errors
    Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames of the userspace LAC
    # The kernel path: 0xFF 0x03 on every frame.
    L2TP Kernel Modules Should Be Loaded
    ${ours}    ${sub} =    Ensure Session    ${lac2}    ${lac2-ip}    kernel
    ${command} =    pppd Command Line    ${lac2}    kernel
    Should Contain    ${command}    pppol2tp    xl2tpd in lac2 did not take the kernel data path (its pppd runs as: ${command})
    ${errors} =    L2TP Input Errors
    ${with} =    Start UP Capture    with-ac    6    src host ${lac2-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0 and udp[14:2] \=\= 0xff03
    ${without} =    Start UP Capture    without-ac    6    src host ${lac2-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0 and udp[14:2] !\= 0xff03
    LAC Pings Through    ${lac2}    ppp0    ${core-ip}
    ${with-lines} =    UP Capture Lines    ${with}    with-ac
    ${without-lines} =    UP Capture Lines    ${without}    without-ac
    Should Not Be Empty    ${with-lines}    no data message reached the member from the kernel LAC
    Should Be Empty    ${without-lines}    the kernel path sent a frame without 0xFF 0x03
    ${errors-after} =    L2TP Input Errors
    Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames of the kernel LAC

Data With The Length Bit Is Received
    [Documentation]    L2TP-6, L2TP-8, L2TP-12 (rfc2661 3.1: "If the
    ...    Length (L) bit is 1, the Length field is present"; ADR 0079
    ...    point 1): with `length bit = yes` the userspace LAC sets L
    ...    on every data message. Read on the wire as it reaches the
    ...    member, every data message of the LAC carries the bit, and
    ...    the session forwards with none counted truncated or of a bad
    ...    length.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    lenbit
    ${errors} =    L2TP Input Errors
    ${decap} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    decapsulated
    ${set} =    Start UP Capture    length-set    6    src host ${lac1-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0x40
    ${clear} =    Start UP Capture    length-clear    6    src host ${lac1-ip} and udp port 1701 and udp[8] & 0xc0 \=\= 0
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    ${set-lines} =    UP Capture Lines    ${set}    length-set
    ${clear-lines} =    UP Capture Lines    ${clear}    length-clear
    Should Not Be Empty    ${set-lines}    no data message with the Length bit reached the member
    Should Be Empty    ${clear-lines}    a data message of the lenbit section came without the Length bit
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    decapsulated    ${decap}
    ${errors-after} =    L2TP Input Errors
    Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames that carry the Length field

A Tunnel Comes Up With A Challenge
    [Documentation]    L2TP-62, L2TP-63, L2TP-98, L2TP-99, L2TP-158,
    ...    L2TP-163 (rfc2661 4.4.3, 5.1.1; ADR 0075 point 7): lac2's
    ...    peer entry holds a secret and its `auth` section challenges.
    ...    The SCCRQ carries a Challenge, our SCCRP its Response and
    ...    our own Challenge (xl2tpd checks the first and would close
    ...    the tunnel on a wrong one), the SCCCN the Response we check,
    ...    and the tunnel is established and reads authenticated. A
    ...    wrong secret is the Go tests'.
    Quiet The LACs
    ${before} =    L2TP Counters    ${cp}
    Start xl2tpd    ${lac2}
    LAC Places A Call    ${lac2}    auth
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac2}    ${lac2-ip}    auth
    L2TP Tunnel Should Read    ${ours}    role    LNS
    L2TP Tunnel Should Read    ${ours}    circuit    tg-lac
    L2TP Tunnel Should Read    ${ours}    peer-host-name    lac2
    Should Be True    $ours.get('authenticated', False)    the tunnel with a secret does not read authenticated: ${ours}
    Should Not Contain    ${{ str($ours) }}    lab-secret    the secret is in the tunnel's state
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-accepted    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    authentication-failures    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-refused    0
    LAC Pings Through    ${lac2}    ppp0    ${core-ip}

The Offloaded Echo Is Answered And Its Failure Ends The Session
    [Documentation]    L2TP-TR-21, L2TP-TR-22 (rfc1661 5.8; TR-459
    ...    R-27; ADR 0032 point 7 as bng_l2tp carries it): once
    ...    Commit installed the session the member generates the LCP
    ...    Echo-Requests of the profile (every ${echo-interval} s) and
    ...    pppd answers them. pppd is then stopped where it stands
    ...    (SIGSTOP) on the userspace LAC, where pppd carries the
    ...    frames and xl2tpd the control channel: the tunnel stays up
    ...    and nothing answers the echoes. After ${echo-misses} misses
    ...    the member reports the timeout and the CP ends that session
    ...    with a CDN.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${echo} =    L2TP Session Echo In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Equal As Integers    ${echo}[interval]    ${echo-interval}
    Should Be Equal As Integers    ${echo}[misses]    ${echo-misses}
    ${consumed} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    echo_consumed
    Wait Until Keyword Succeeds    15s    1s
    ...    Echo Should Be Answered    ${sub}    ${{ $echo['sent'] + 2 }}
    Wait Until Keyword Succeeds    15s    1s
    ...    Node Error Count Exceeds    ${cp}    ${logical-up}    bng-l2tp-input4    echo_consumed    ${consumed}
    ${before} =    L2TP Counters    ${cp}
    ${events} =    L2TP Keepalive Events Sent    ${up1}
    Signal pppd    ${lac1}    plain    STOP
    Wait For L2TP Subscribers    ${cp}    0    20s
    Wait For L2TP Sessions In VPP    ${up1}    0
    ${events-after} =    L2TP Keepalive Events Sent    ${up1}
    Should Be True    ${events-after} > ${events}    the member reported no keepalive timeout (still ${events-after})
    L2TP Counter Delta Should Reach    ${cp}    ${before}    calls-cleared    1
    # The LAC's xl2tpd was alive throughout: it took our CDN and its
    # control channel never timed out.
    ${running} =    xl2tpd Is Running    ${lac1}
    Should Be True    ${running}    xl2tpd died with its pppd stopped
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    0
    [Teardown]    Docker Exec    ${lac1}    pkill -CONT -x pppd

Teardown From Each End Ends The Session And The Tunnel
    [Documentation]    L2TP-116, L2TP-169, L2TP-176, L2TP-177,
    ...    L2TP-SEC-2, L2TP-RAD-46 (rfc2661 5.7, 6.4, 6.12, 7.4.2 and
    ...    7.5; rfc1661 5.5): four endings, each of a fresh session.
    ...    The subscriber's own close (pppd's Terminate-Request) ends
    ...    the session through the routine with a CDN from us, and the
    ...    tunnel, empty with no idle-timeout, is closed at once with
    ...    our StopCCN. pppd killed is the LAC's CDN, to which there is
    ...    no answer. The LAC's disconnect is its StopCCN, which ends
    ...    the tunnel and the session with it. The operator's clear is
    ...    our StopCCN, which the LAC obeys by ending its pppd.
    # The subscriber's Terminate-Request.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${before} =    L2TP Counters    ${cp}
    Signal pppd    ${lac1}    plain    TERM
    Session And Tunnel Should End    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    rcvd [LCP TermAck    10s
    L2TP Counter Delta Should Reach    ${cp}    ${before}    calls-cleared    1
    L2TP Counter Delta Should Reach    ${cp}    ${before}    tunnels-cleared    1
    # The LAC's CDN.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${before} =    L2TP Counters    ${cp}
    Signal pppd    ${lac1}    plain    KILL
    Session And Tunnel Should End    ${lac1}    ${lac1-ip}    plain
    L2TP Counter Delta Should Reach    ${cp}    ${before}    tunnels-cleared    1
    # The LAC's StopCCN.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${before} =    L2TP Counters    ${cp}
    LAC Disconnects    ${lac1}    plain
    Session And Tunnel Should End    ${lac1}    ${lac1-ip}    plain
    L2TP Counter Delta Should Reach    ${cp}    ${before}    tunnels-cleared    1
    # The operator's clear: our StopCCN.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${before} =    L2TP Counters    ${cp}
    ${output} =    Clear L2TP Tunnel    ${cp}    ${ours}[id]
    Should Be Equal As Integers    ${output}[sessions-ended]    1
    Session And Tunnel Should End    ${lac1}    ${lac1-ip}    plain
    L2TP Counter Delta Should Reach    ${cp}    ${before}    tunnels-cleared    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    retransmissions-exhausted    0

An SCCRQ From Outside The Tunnel Group's Peers Is Dropped And Counted
    [Documentation]    L2TP-156, L2TP-TR-5, L2TP-TR-12, L2TP-TR-16 (ADR
    ...    0080 point 1; ADR 0087 point 8): a message with tunnel id
    ...    zero to the group's address from a source no tunnel group's
    ...    peers hold is dropped on the member and never answered. It
    ...    is counted there and nothing of it reaches the CP: no
    ...    tunnel, no refusal, no drop of the component's.
    ${refused} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    peer_refused
    ${circuits} =    L2TP Circuits Counter Total In VPP    ${up1}    peer-refused
    ${before} =    L2TP Counters    ${cp}
    ${drops} =    L2TP Drops    ${cp}
    ${sent} =    Send SCCRQs    ${outside-ip}    4601    count=3    rate=5    wait=3
    Should Be Equal As Integers    ${sent}[sent]    3
    Should Be Empty    ${sent}[received]    an SCCRQ from outside the peers was answered: ${sent}
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Reaches    bng-l2tp-input4    peer_refused    ${{ $refused + 3 }}
    ${circuits-after} =    L2TP Circuits Counter Total In VPP    ${up1}    peer-refused
    Should Be True    ${circuits-after} >= ${circuits} + 3    the circuits' peer-refused moved from ${circuits} to ${circuits-after}, want 3 more
    No Live L2TP Tunnels From    ${cp}    ${outside-ip}
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-accepted    0
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-refused    0
    ${drops-after} =    L2TP Drops    ${cp}
    Should Be Equal    ${drops-after}    ${drops}    a message from outside the peers reached the component

A Packet With Another Version Is Dropped And Counted
    [Documentation]    L2TP-11, L2TP-188 (rfc2661 3.1: "Packets
    ...    received with an unknown Ver field MUST be discarded"): an
    ...    SCCRQ that is well formed but for the Ver field of its
    ...    header, 1 (reserved for L2F) and 3, from a source that is a
    ...    tunnel group's peer, so the version is the only thing wrong
    ...    with it. The member drops each, counts it, answers nothing
    ...    and the CP never sees it.
    Wait For No Live L2TP Tunnels From    ${cp}    ${flood-ip}
    ${bad} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    bad_version
    ${before} =    L2TP Counters    ${cp}
    ${drops} =    L2TP Drops    ${cp}
    FOR    ${ver}    IN    1    3
        ${sent} =    Send SCCRQs    ${flood-ip}    4602    count=3    rate=5    wait=2    ver=${ver}    to=${flood-local}
        Should Be Equal As Integers    ${sent}[sent]    3
        Should Be Empty    ${sent}[received]    a packet with Ver ${ver} was answered: ${sent}
    END
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Reaches    bng-l2tp-input4    bad_version    ${{ $bad + 6 }}
    No Live L2TP Tunnels From    ${cp}    ${flood-ip}
    L2TP Counter Delta Should Be    ${cp}    ${before}    tunnels-accepted    0
    ${drops-after} =    L2TP Drops    ${cp}
    Should Be Equal    ${drops-after}    ${drops}    a packet with another version reached the component

A Control Flood From One Peer Spends Its Own Bucket
    [Documentation]    L2TP-TR-18 (ADR 0080 point 3): tg-flood's
    ...    circuit redirects 5 tunnel id zero messages a second with a
    ...    burst of 5. Its one peer sends the same SCCRQ 1000 times in
    ...    five seconds: the circuit redirects what its bucket holds
    ...    and drops the rest, counted against itself. Meanwhile lac1,
    ...    a peer of tg-lac, opens a tunnel and a session through its
    ...    own circuit's bucket, which drops nothing, and the member's
    ...    punt queue sheds nothing: the flood cost its sender's tunnel
    ...    group and no one else.
    Quiet The LACs
    Wait For No Live L2TP Tunnels From    ${cp}    ${flood-ip}
    ${flood} =    L2TP Circuit Counters In VPP    ${up1}    ${flood-ip}/32
    ${lac} =    L2TP Circuit Counters In VPP    ${up1}    ${lac1-ip}/32
    ${limited} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    control_limited
    ${before} =    L2TP Counters    ${cp}
    Docker Exec Should Succeed    ${core}    rm -f /tmp/l2tp-flood.json
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${core} sh -c "python3 ${SEND} --src ${flood-ip} --dst ${flood-local} --tunnel-id 4603 --count 1000 --rate 200 --wait 2 > /tmp/l2tp-flood.json"
    Should Be Equal As Integers    ${rc}    0    the flood did not start: ${out}
    # A LAC of the other tunnel group, while the flood runs.
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    ${out} =    Wait Until Keyword Succeeds    20s    1s
    ...    Docker Exec Should Succeed    ${core}    test -s /tmp/l2tp-flood.json && cat /tmp/l2tp-flood.json
    ${report} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal As Integers    ${report}[sent]    1000
    # The flood's own circuit: at most the burst and five seconds of
    # the rate got through (with a second's slack), the rest dropped.
    ${flood-after} =    L2TP Circuit Counters In VPP    ${up1}    ${flood-ip}/32
    Should Be True    ${flood-after}[setup-rx] > ${flood}[setup-rx]    tg-flood's circuit redirected nothing: ${flood-after}
    Should Be True    ${flood-after}[setup-rx] - ${flood}[setup-rx] <= 40    tg-flood's circuit redirected ${flood-after}[setup-rx] from ${flood}[setup-rx], over its bucket
    Should Be True    ${flood-after}[setup-limited] - ${flood}[setup-limited] >= 900    tg-flood's circuit dropped ${flood-after}[setup-limited] from ${flood}[setup-limited], want 900 more
    Wait Until Keyword Succeeds    20s    1s
    ...    Node Error Count Reaches    bng-l2tp-input4    control_limited    ${{ $limited + 900 }}
    # The other tunnel group and the node.
    ${lac-after} =    L2TP Circuit Counters In VPP    ${up1}    ${lac1-ip}/32
    Should Be True    ${lac-after}[setup-rx] > ${lac}[setup-rx]    lac1's SCCRQ did not go through tg-lac's circuit: ${lac-after}
    Should Be Equal As Integers    ${lac-after}[setup-limited]    ${lac}[setup-limited]    the flood spent tg-lac's bucket
    UP Punt Queue Should Not Have Shed    ${cp}    ${logical-up}
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-accepted    1
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    # The tunnel the flood's first SCCRQ opened is never completed and
    # goes with our SCCRP's retransmissions (the profile's
    # max-retransmissions-not-established 2).
    Wait For No Live L2TP Tunnels From    ${cp}    ${flood-ip}    45s

A Router Solicitation Inside The Session Is Answered Within Half A Second With Every Option
    [Documentation]    L2TP-V6-2, L2TP-V6-3, L2TP-V6-5 (rfc4861 6.2.6,
    ...    6.2.3 and 10; ADR 0087 point 24): a solicitation from the
    ...    subscriber's link-local, sent ${ra-quiet} s after the
    ...    session's last advertisement (past MIN_DELAY_BETWEEN_RAS,
    ...    and that long before the next unsolicited one is due), is
    ...    answered by the member inside MAX_RA_DELAY_TIME: one
    ...    advertisement to all-nodes from the LNS's link-local with
    ...    hop limit 255, carrying everything the unsolicited one
    ...    carries (the flags, the lifetime, the RDNSS, the session's
    ...    prefix with A set and L clear) and no link-layer option
    ...    (L2TP-V6-7 on the wire). Nothing else arrives for five
    ...    seconds: the unsolicited timer was reset by the answer, or
    ...    its advertisement would have come ${ra-interval} s after the
    ...    one before. The member counts one solicitation handed to its
    ...    RA sender and none dropped. On both data paths: the frame
    ...    reaches the decap without 0xFF 0x03 from lac1 and with it
    ...    from lac2.
    FOR    ${lac}    ${ip}    ${section}    IN
    ...    ${lac1}    ${lac1-ip}    plain
    ...    ${lac2}    ${lac2-ip}    kernel
        ${ours}    ${sub} =    Ensure IPv6 Session    ${lac}    ${ip}    ${section}
        ${before} =    RS Counters
        ${report} =    LAC Sends Router Solicitations    ${lac}    --after-ra ${ra-quiet} --listen 5
        Should Be Equal As Integers    ${report}[sent]    1
        Should Start With    ${report}[src]    fe80:    the solicitation's source: ${report}
        Should Be True    ${report}[quiet_for] >= ${ra-floor}    the solicitation left ${report}[quiet_for] s after an advertisement, inside the floor
        ${ras} =    Set Variable    ${report}[ras]
        Length Should Be    ${ras}    1    advertisements in the five seconds after the solicitation in ${lac}, want the answer alone: ${ras}
        ${answer} =    Set Variable    ${ras}[0]
        Should Be True    ${answer}[after] <= ${ra-delay} + ${ra-margin}    the answer in ${lac} came ${answer}[after] s after the solicitation
        Advertisement Should Be The Link's    ${answer}    ${lac}    ${section}
        ${unsolicited} =    Set Variable    ${report}[before]
        ${same} =    Evaluate    {k: v for k, v in $answer.items() if k != 'after'} == {k: v for k, v in $unsolicited.items() if k != 'after'}
        Should Be True    ${same}    the answer ${answer} does not carry what the unsolicited advertisement does: ${unsolicited}
        Wait Until Keyword Succeeds    15s    1s
        ...    RS Counter Should Have Moved    ${before}    ${rs-handed}    1    1
        RS Counter Should Have Moved    ${before}    ${rs-limited}    0    0
        RS Counter Should Have Moved    ${before}    ${rs-invalid}    0    0
        RS Counter Should Have Moved    ${before}    ${rs-no-ra}    0    0
        # The solicitation is the member's alone: it is not the
        # session's traffic and nothing of it reaches the CP.
        UP Punt Queue Should Not Have Shed    ${cp}    ${logical-up}
        Only Session Is    ${lac}    ${ip}    ${section}
    END

A Solicitation From The Unspecified Address Is Answered
    [Documentation]    L2TP-V6-6 (rfc4861 6.1.1 and 6.2.6): a
    ...    solicitation whose source is the unspecified address, with
    ...    no link-layer option, is valid; it cannot be answered by
    ...    unicast and names no neighbour, and the member answers it as
    ...    any other, to all-nodes inside the session and inside the
    ...    delay. Read on both data paths, as the decap's unspecified
    ...    source branch is its own.
    FOR    ${lac}    ${ip}    ${section}    IN
    ...    ${lac1}    ${lac1-ip}    plain
    ...    ${lac2}    ${lac2-ip}    kernel
        ${ours}    ${sub} =    Ensure IPv6 Session    ${lac}    ${ip}    ${section}
        ${before} =    RS Counters
        ${errors} =    L2TP Input Errors
        ${report} =    LAC Sends Router Solicitations    ${lac}    --after-ra ${ra-quiet} --unspecified --listen 2
        Should Be Equal As Integers    ${report}[sent]    1
        Should Be Equal    ${report}[src]    ::
        Should Be True    ${report}[quiet_for] >= ${ra-floor}    the solicitation left ${report}[quiet_for] s after an advertisement, inside the floor
        ${ras} =    Set Variable    ${report}[ras]
        Length Should Be    ${ras}    1    advertisements after the solicitation from :: in ${lac}: ${ras}
        Should Be True    ${ras}[0][after] <= ${ra-delay} + ${ra-margin}    the answer in ${lac} came ${ras}[0][after] s after the solicitation
        Advertisement Should Be The Link's    ${ras}[0]    ${lac}    ${section}
        Wait Until Keyword Succeeds    15s    1s
        ...    RS Counter Should Have Moved    ${before}    ${rs-handed}    1    1
        RS Counter Should Have Moved    ${before}    ${rs-invalid}    0    0
        # A source that is no address of the session is not a spoofed
        # one here: the solicitation never reaches the source check.
        ${errors-after} =    L2TP Input Errors
        Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped the solicitation from the unspecified address
    END

A Flood Of Solicitations Gets One Advertisement In Three Seconds And The Rest Are Counted
    [Documentation]    L2TP-V6-4 (rfc4861 6.2.6 and 10; ADR 0087 point
    ...    25): ${flood-count} solicitations at ${flood-rate} a second
    ...    from one session. The first is answered inside the delay;
    ...    after it no advertisement goes to all-nodes of the session
    ...    for MIN_DELAY_BETWEEN_RAS, so the three seconds of the flood
    ...    hold one advertisement and every two that follow are at
    ...    least that far apart. The member takes one solicitation a
    ...    second from the session and counts the rest as over its
    ...    intake limit. The session forwards throughout and nothing
    ...    of the flood reaches the CP.
    ${ours}    ${sub} =    Ensure IPv6 Session    ${lac1}    ${lac1-ip}    plain
    ${before} =    RS Counters
    ${report} =    LAC Sends Router Solicitations    ${lac1}    --after-ra ${ra-quiet} --count ${flood-count} --rate ${flood-rate} --listen 7
    Should Be Equal As Integers    ${report}[sent]    ${flood-count}
    ${ras} =    Set Variable    ${report}[ras]
    Should Not Be Empty    ${ras}    the flood was never answered: ${report}
    Should Be True    ${ras}[0][after] <= ${ra-delay} + ${ra-margin}    the first answer came ${ras}[0][after] s after the first solicitation
    ${inside} =    Evaluate    [r['after'] for r in $ras if r['after'] < $ras[0]['after'] + ${ra-floor} - ${ra-margin}]
    Length Should Be    ${inside}    1    advertisements inside ${ra-floor} s of the first, want it alone: ${inside}
    ${gaps} =    Evaluate    [round(b['after'] - a['after'], 3) for a, b in zip($ras, $ras[1:])]
    ${held} =    Evaluate    all(g >= ${ra-floor} - ${ra-margin} for g in $gaps)
    Should Be True    ${held}    two advertisements of one session less than ${ra-floor} s apart: ${gaps}
    FOR    ${ra}    IN    @{ras}
        Advertisement Should Be The Link's    ${ra}    ${lac1}    plain
    END
    # The flood ran for ${flood-count} / ${flood-rate} seconds: one
    # solicitation taken in each second it touched, the rest limited.
    ${seconds} =    Evaluate    ${flood-count} // ${flood-rate}
    Wait Until Keyword Succeeds    15s    1s
    ...    RS Counter Should Have Moved    ${before}    ${rs-limited}    ${{ ${flood-count} - ${seconds} - 2 }}    ${{ ${flood-count} - 1 }}
    RS Counter Should Have Moved    ${before}    ${rs-handed}    1    ${{ ${seconds} + 2 }}
    RS Counter Should Have Moved    ${before}    ${rs-invalid}    0    0
    UP Punt Queue Should Not Have Shed    ${cp}    ${logical-up}
    Only Session Is    ${lac1}    ${lac1-ip}    plain
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}

One Session's Flood Does Not Delay Another Session's Answer
    [Documentation]    L2TP-V6-4 (ADR 0087 point 25: every limit on a
    ...    solicited advertisement is one subscriber's): two sessions
    ...    on the member, lac1's on the pty path and lac2's on the
    ...    kernel's. lac2's floods for thirteen seconds; inside that
    ...    time lac1's sends one solicitation, which is answered inside
    ...    the delay as if the member were idle. The intake limit and
    ...    the three second floor that hold the flood are its own
    ...    session's: lac2's advertisements stay three seconds apart
    ...    and the solicitations over its limit are counted, while
    ...    lac1's is handed on in a second lac2 had already spent.
    L2TP Kernel Modules Should Be Loaded
    Ensure Both Sessions
    ${before} =    RS Counters
    Start LAC Solicitations    ${lac2}    /tmp/rs-flood.json    --count 1300 --rate 100 --listen 14
    ${report} =    LAC Sends Router Solicitations    ${lac1}    --after-ra ${ra-quiet} --listen 2
    ${flood} =    LAC Solicitations Report    ${lac2}    /tmp/rs-flood.json
    Should Be Equal As Integers    ${flood}[sent]    1300
    Should Be True    ${flood}[sent_at] < ${report}[sent_at] < ${flood}[ended_at]    lac1's solicitation (${report}[sent_at]) was not sent while lac2 flooded (${flood}[sent_at] to ${flood}[ended_at])
    # The quiet session's answer.
    ${ras} =    Set Variable    ${report}[ras]
    Should Not Be Empty    ${ras}    lac1's solicitation was not answered while lac2 flooded
    Should Be True    ${ras}[0][after] <= ${ra-delay} + ${ra-margin}    lac1's answer came ${ras}[0][after] s after its solicitation
    Advertisement Should Be The Link's    ${ras}[0]    ${lac1}    pap
    # The flooding session's own floor and limit.
    ${theirs} =    Set Variable    ${flood}[ras]
    Should Not Be Empty    ${theirs}    the flooding session was never answered: ${flood}
    ${gaps} =    Evaluate    [round(b['after'] - a['after'], 3) for a, b in zip($theirs, $theirs[1:])]
    ${held} =    Evaluate    all(g >= ${ra-floor} - ${ra-margin} for g in $gaps)
    Should Be True    ${held}    two advertisements of the flooding session less than ${ra-floor} s apart: ${gaps}
    Wait Until Keyword Succeeds    15s    1s
    ...    RS Counter Should Have Moved    ${before}    ${rs-limited}    ${{ 1300 - 15 }}    1299
    RS Counter Should Have Moved    ${before}    ${rs-handed}    2    16
    UP Punt Queue Should Not Have Shed    ${cp}    ${logical-up}
    Both Sessions Are Up
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    LAC Pings Through    ${lac2}    ppp0    ${core-ip}

The Link's RA Sets M And O For A Session With An Address Pool
    [Documentation]    L2TP-V6-9 (rfc4861 6.2.3 and 6.2.1; ADR 0087
    ...    point 23): the session's subscriber profile has an ipv6-pool,
    ...    an IA_NA source, so its link's advertisements say Managed
    ...    and Other, as a PPPoE link's do: the one the member sends by
    ...    itself and the one it answers a solicitation with. M does
    ...    not turn the prefix's A flag off: the LAC's kernel still
    ...    holds the SLAAC address it made of that prefix.
    ${ours}    ${sub} =    Ensure IPv6 Session    ${lac1}    ${lac1-ip}    plain
    ${state} =    Subscriber State    ${cp}    ${sub}[id]
    Should Be Equal    ${state}[circuit]    tg-lac
    ${report} =    LAC Sends Router Solicitations    ${lac1}    --after-ra ${ra-quiet} --listen 2
    ${unsolicited} =    Set Variable    ${report}[before]
    Should Be True    ${unsolicited}[managed]    M clear in the unsolicited advertisement of a session with an IA_NA source: ${unsolicited}
    Should Be True    ${unsolicited}[other]    O clear in the unsolicited advertisement: ${unsolicited}
    Should Not Be Empty    ${report}[ras]    the solicitation was not answered
    ${answer} =    Set Variable    ${report}[ras][0]
    Should Be True    ${answer}[managed]    M clear in the solicited advertisement of a session with an IA_NA source: ${answer}
    Should Be True    ${answer}[other]    O clear in the solicited advertisement: ${answer}
    Should Be True    ${answer}[prefixes][0][autonomous]    the prefix lost its A flag: ${answer}
    pppd Should Hold A Global Address In    ${lac1}    ppp0    ${slaac}

dhcp6c Is Given An Address And A Delegated Prefix Inside The Session
    [Documentation]    L2TP-V6-10, L2TP-V6-13 (rfc8415 13.1 and 18.3.10;
    ...    ADR 0087 point 22): dhcp6c on the pppd interface solicits
    ...    from the subscriber's link-local, the member punts the
    ...    datagram as a frame of the session and the LNS serves it on
    ...    the session's binding: an Advertise and a Reply into the
    ...    session, to the source they came from, with an address of
    ...    the profile's ipv6-pool for the IA_NA and a /56 of its
    ...    pd-pool for the IA_PD. The session's state holds both arms
    ...    with the client's DUID and the two IAIDs of dhcp6c.conf, the
    ...    member's session holds them beside the SLAAC prefix, and
    ...    the IA_NA address forwards. The SLAAC address stays the
    ...    kernel's. On both data paths.
    FOR    ${lac}    ${ip}    ${section}    IN
    ...    ${lac1}    ${lac1-ip}    plain
    ...    ${lac2}    ${lac2-ip}    kernel
        ${ours}    ${sub} =    Ensure IPv6 Session    ${lac}    ${ip}    ${section}
        ${before} =    L2TP Counters    ${cp}
        ${drops} =    L2TP Drops    ${cp}
        ${errors} =    L2TP Input Errors
        Start dhcp6c    ${lac}
        ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac}    ${na-pool}
        Should Match Regexp    ${prefix}    ${pd-pattern}    dhcp6c in ${lac} was delegated ${prefix}
        ${lease} =    Wait Until Keyword Succeeds    15s    1s
        ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
        Should Be Equal As Strings    ${lease}[ia-na][pool]    homes6
        Should Be Equal As Strings    ${lease}[ia-pd][pool]    homes-pd
        # Solicit, Advertise, Request, Reply: dhcp6c.conf asks for no
        # rapid commit.
        L2TP Counter Delta Should Reach    ${cp}    ${before}    ${dhcp6-advertises}    1
        L2TP Counter Delta Should Reach    ${cp}    ${before}    ${dhcp6-replies}    1
        L2TP Counter Delta Should Be    ${cp}    ${before}    ${dhcp6-declines}    0
        ${drops-after} =    L2TP Drops    ${cp}
        Should Be Equal    ${drops-after}    ${drops}    the component dropped on a clean DHCPv6 exchange
        # The address is the session's: its source passes the member's
        # check and the answer comes back through the tunnel.
        Wait Until Keyword Succeeds    15s    2s
        ...    Docker Exec Should Succeed    ${lac}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
        ${errors-after} =    L2TP Input Errors
        Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped frames of a session with a DHCPv6 binding
        pppd Should Hold A Global Address In    ${lac}    ppp0    ${slaac}
        Only Session Is    ${lac}    ${ip}    ${section}
    END

The Delegated Prefix Forwards Both Ways
    [Documentation]    ADR 0087 point 22, design/l2tp.md "DHCPv6" (the
    ...    delegated prefix's next hop is the peer's IPv6CP link-local;
    ...    bng_l2tp checks a source against the session's addressing):
    ...    dhcp6c holds the prefix with no interface to address from
    ...    it, so the case puts one address of it on the LAC's
    ...    loopback. A ping sourced from it reaches the host behind the
    ...    core and is answered through the tunnel, and a ping the host
    ...    starts to it is answered by the LAC: the member admits the
    ...    whole prefix as the session's source upstream and routes it
    ...    to the session downstream.
    ${ours}    ${sub}    ${address}    ${prefix} =    Ensure DHCPv6 Session    ${lac1}    ${lac1-ip}    plain
    ${host} =    Evaluate    str(ipaddress.ip_network($prefix)[1])    modules=ipaddress
    Docker Exec Should Succeed    ${lac1}    ip -6 addr replace ${host}/128 dev lo
    ${errors} =    L2TP Input Errors
    ${packets} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Contain    ${fib}    ${prefix}    no route for the delegated prefix on the member
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${host} ${core-ip6}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${core}    ping -6 -c 3 -i 0.3 -W 2 ${host}
    ${packets-after} =    L2TP Session Packets In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${packets-after}[rx6] >= ${packets}[rx6] + 6 and ${packets-after}[tx6] >= ${packets}[tx6] + 6    the session carried less IPv6 than the two exchanges sent: ${packets} then ${packets-after}
    ${errors-after} =    L2TP Input Errors
    Should Be Equal    ${errors-after}    ${errors}    bng-l2tp-input4 dropped a source inside the delegated prefix
    # lo holds no other global address, so the flush removes the one
    # this case added and needs no name a failed case never set.
    [Teardown]    Docker Exec    ${lac1}    ip -6 addr flush dev lo scope global

A Session With No SLAAC Source Is Addressed By DHCPv6 Alone
    [Documentation]    L2TP-V6-9, ADR 0087 point 23 (a session with no
    ...    SLAAC prefix source is no longer refused its IPv6 half):
    ...    tg-lac is put on the subscriber profile homes-dhcp6, which
    ...    has an ipv6-pool and a pd-pool and no slaac-pool. IPv6CP
    ...    opens all the same and nothing is counted as a refusal; the
    ...    link's advertisement carries no Prefix Information option
    ...    and says M and O, so the LAC's kernel takes its default
    ...    route from it and makes no address; dhcp6c is then given
    ...    the address and the prefix, the member's session holds them
    ...    with no SLAAC prefix, and the address forwards. The profile
    ...    is put back whatever the outcome.
    Quiet The LACs
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/profile-dhcp6-only.json
    Wait For New Audit Clean    ${cp}    ${audits}
    ${drops} =    L2TP Drops    ${cp}
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    Wait Until Keyword Succeeds    20s    1s
    ...    LAC Should Have Heard An Advertisement    ${lac1}
    ${drops-after} =    L2TP Drops    ${cp}
    Should Be Equal    ${drops-after}    ${drops}    the IPv6 half of a session with no SLAAC source was refused or dropped
    # The advertisement: no prefix, M and O.
    ${report} =    LAC Sends Router Solicitations    ${lac1}    --after-ra ${ra-quiet} --listen 2
    Should Not Be Empty    ${report}[ras]    the solicitation was not answered
    FOR    ${ra}    IN    ${report}[before]    ${report}[ras][0]
        Advertisement Should Be The Link's    ${ra}    ${lac1}    plain    prefix=${EMPTY}
    END
    ${global} =    pppd IPv6 Addresses    ${lac1}    ppp0    global
    Should Be Empty    ${global}    the LAC made an address with no prefix advertised: ${global}
    ${ipv6} =    L2TP Session IPv6 In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Empty    ${ipv6}[slaac]    the member's session holds a SLAAC prefix: ${ipv6}
    # DHCPv6 alone.
    ${before} =    L2TP Counters    ${cp}
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    ${na-pool}
    Should Match Regexp    ${prefix}    ${pd-pattern}    dhcp6c was delegated ${prefix}
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}    with_slaac=${False}
    L2TP Counter Delta Should Reach    ${cp}    ${before}    ${dhcp6-replies}    1
    ${global} =    pppd IPv6 Addresses    ${lac1}    ppp0    global
    Should Be Equal    ${global}    ${{ [$address] }}    the LAC's global addresses with no SLAAC source
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
    [Teardown]    Put The Dual Profile Back

The Link's Router Answers An Echo And A Neighbor Solicitation For Its Link-Local
    [Documentation]    ADR 0087's amendment of 2026-12-30 (osvbng #1044;
    ...    rfc4443 4.2, rfc4861 7.2.4, 4.6.1): a CPE tests its default
    ...    router by pinging the address its Router Advertisements come
    ...    from, and a host probes it with a Neighbor Solicitation. A
    ...    session has no interface, so that address is no address of
    ...    the member's: bng_srg answers for it as the link's router, in
    ...    the session the request came out of. The echo is answered
    ...    from the peer's link-local and from its SLAAC address; the
    ...    advertisement has R, S and O set and no link-layer option
    ...    (24 octets); a solicitation for another link-local draws
    ...    nothing. Unanswered, each of these was looked up on the
    ...    core port and solicited for there.
    Quiet The LACs
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    Wait Until Keyword Succeeds    45s    1s    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    Wait Until Keyword Succeeds    20s    1s    pppd Should Hold A Global Address In    ${lac1}    ppp0    2001:db8:
    ${router} =    The Link's Router    ${lac1}    ppp0
    ${global} =    pppd IPv6 Addresses    ${lac1}    ppp0    global
    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 ${router}%ppp0
    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${global}[0] ${router}%ppp0
    FOR    ${how}    IN    ${EMPTY}    --multicast
        ${text} =    Docker Exec Should Succeed    ${lac1}    python3 /lib/ns-send.py --iface ppp0 --target ${router} ${how}
        ${out} =    Evaluate    json.loads($text)    modules=json
        Should Not Be Equal    ${out}[na]    ${None}    the link's router did not answer a solicitation for ${router} sent to ${out}[sent_to]
        Should Be Equal    ${out}[na][src]    ${router}
        Should Be True    ${out}[na][router] and ${out}[na][solicited] and ${out}[na][override]    the advertisement's flags: ${out}[na]
        Should Be Equal As Integers    ${out}[na][length]    24    a link-layer option on a PPP link: ${out}[na]
    END
    ${text} =    Docker Exec Should Succeed    ${lac1}    python3 /lib/ns-send.py --iface ppp0 --target fe80::dead --timeout 1
    ${out} =    Evaluate    json.loads($text)    modules=json
    Should Be Equal    ${out}[na]    ${None}    a solicitation for an address that is not the router's was answered: ${out}

A Release Withdraws The Delegated Prefix
    [Documentation]    design/l2tp.md "DHCPv6" (a Release answers and
    ...    reinstalls; rfc8415 18.3.7): dhcp6c, stopped, releases what
    ...    it holds. The LNS answers, counts the Release, and the
    ...    session is installed again without the two arms: its state
    ...    holds no IA, the member's session holds neither the address
    ...    nor the prefix and the prefix's route is gone, while the
    ...    session itself stands with its IPv4 address and its SLAAC
    ...    prefix and forwards both.
    ${ours}    ${sub}    ${address}    ${prefix} =    Ensure DHCPv6 Session    ${lac1}    ${lac1-ip}    plain
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Contain    ${fib}    ${prefix}    no route for the delegated prefix on the member before the Release
    ${before} =    L2TP Counters    ${cp}
    ${releases} =    dhcp6c Messages Sent    ${lac1}    release
    Stop dhcp6c    ${lac1}
    ${log} =    dhcp6c Log    ${lac1}
    ${sent} =    Get Regexp Matches    ${log}    (?i)\\bsend release to
    Should Be True    len($sent) > ${releases}    dhcp6c sent no Release when it was stopped: ${log}
    Wait Until Keyword Succeeds    15s    1s
    ...    L2TP Counter Delta Should Reach    ${cp}    ${before}    ${dhcp6-releases}    1
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold No Binding    ${sub}
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Not Contain    ${fib}    ${prefix}    the delegated prefix's route outlived its Release
    # The session is the one it was, without the arms.
    ${ours-after}    ${sub-after} =    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Should Be Equal    ${sub-after}[id]    ${sub}[id]    the Release ended the session
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-cleared    0
    pppd Should Hold A Global Address In    ${lac1}    ppp0    ${slaac}
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ppp0 ${core-ip6}

A Session Addressed By DHCPv6 Alone Outlives Its Release And Is Bound Again
    [Documentation]    vbng #601, PP-117, ADR 0040's amendment of
    ...    2026-12-06 (rfc1661 3.7: an NCP's addresses are not the
    ...    link): tg-lac is put on the subscriber profile
    ...    homes-dhcp6-alone, which has an ipv6-pool and a pd-pool, no
    ...    slaac-pool and no ipv4-pool, so the session's only bound
    ...    arms are the two dhcp6c is given. dhcp6c is stopped and
    ...    releases both. The LNS answers and the session stands with
    ...    no address at all: the same pppd, the same subscriber, no
    ...    call cleared (before, the Release of the last arm ended the
    ...    session with a CDN). dhcp6c is started again and is bound
    ...    again on that session, which forwards. The profile is put
    ...    back whatever the outcome.
    Quiet The LACs
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/profile-dhcp6-alone.json
    Wait For New Audit Clean    ${cp}    ${audits}
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    Wait Until Keyword Succeeds    20s    1s
    ...    LAC Should Have Heard An Advertisement    ${lac1}
    ${pid} =    pppd PID    ${lac1}    plain
    ${ours} =    L2TP Tunnel To    ${cp}    ${lac1-ip}
    ${sub} =    L2TP Subscriber Of Tunnel    ${cp}    ${ours}[id]
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    ${na-pool}
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}    with_slaac=${False}
    ${local-ip} =    Docker Exec Should Succeed    ${lac1}    ip -4 -o addr show dev ppp0
    Should Be Empty    ${local-ip}    the session holds an IPv4 address, so DHCPv6's arms are not its last: ${local-ip}
    # The Release of the session's last arms.
    ${before} =    L2TP Counters    ${cp}
    Stop dhcp6c    ${lac1}
    Wait Until Keyword Succeeds    15s    1s
    ...    L2TP Counter Delta Should Reach    ${cp}    ${before}    ${dhcp6-releases}    1
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Holds No Address    ${sub}
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Not Contain    ${fib}    ${prefix}    the delegated prefix's route outlived its Release
    # The link is the one it was, over three echo intervals.
    Sleep    ${${echo-interval} * 3}s
    ${pid-after} =    pppd PID    ${lac1}    plain
    Should Be Equal    ${pid-after}    ${pid}    pppd was restarted after the Release
    ${sub-after} =    L2TP Subscriber Of Tunnel    ${cp}    ${ours}[id]
    Should Be Equal    ${sub-after}[id]    ${sub}[id]    the Release of its last arms ended the session
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-cleared    0
    # The client solicits again and is bound on the same session.
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    ${na-pool}
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}    with_slaac=${False}
    ${pid-after} =    pppd PID    ${lac1}    plain
    Should Be Equal    ${pid-after}    ${pid}    pppd was restarted before the second binding
    L2TP Counter Delta Should Be    ${cp}    ${before}    calls-cleared    0
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
    [Teardown]    Put The Dual Profile Back

A Later Release Reads The Call's AVPs Without A New Call
    [Documentation]    ADR 0128 point 5: the CP restarts as a build that
    ...    reads the AVPs of the ICRQ and the ICCN the session's call was
    ...    accepted on (rfc2661 6.6, 6.8), which the LAC never sends
    ...    again, the ICCN's required Framing Type among them; then the
    ...    release under test comes back. The call and pppd never notice.
    ${ours}    ${sub} =    Ensure Session    ${lac1}    ${lac1-ip}    plain
    ${pid} =    pppd PID    ${lac1}    plain
    ${before} =    Restart CP As A Later Release That Reads The Kept Requests    ${cp}
    The Probe Read From Every Session    ${cp}    ${before}    1    l2tp_avps    ${SPACE}19
    Restart CP As The Release Under Test    ${cp}
    ${ours-after}    ${sub-after} =    Wait Until Keyword Succeeds    30s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Should Be Equal    ${sub-after}[id]    ${sub}[id]    the session's id changed across the restarts
    ${after} =    pppd PID    ${lac1}    plain
    Should Be Equal    ${after}    ${pid}    pppd restarted across the restarts
    [Teardown]    Run Keyword If Test Failed    Restart CP As The Release Under Test    ${cp}

The Binding Survives A CP Restart And A Renew Is Answered
    [Documentation]    L2TP-V6-11, L2TP-V6-12 (rfc8415 11 and 4.2,
    ...    rfc6939 5 and 6; design/l2tp.md "After a CP restart"): the
    ...    binding is the client's DUID and its IAIDs inside the
    ...    session, with no link-layer address to rebuild it from. The
    ...    CP is restarted under an established session whose dhcp6c
    ...    is bound. The rebuilt session reads the same address, the
    ...    same prefix and the same DUID and IAIDs, taken from the
    ...    journal; dhcp6c's next Renew (the profile's renewal-time,
    ...    ${renewal-time} s, or the retransmission of one it sent
    ...    while the CP was away) is answered from that binding, which
    ...    moves its expiry on, and dhcp6c never goes back to a Solicit
    ...    or on to a Rebind. pppd does not notice.
    [Tags]    slow
    ${ours}    ${sub}    ${address}    ${prefix} =    Ensure DHCPv6 Session    ${lac1}    ${lac1-ip}    plain
    ${pid} =    pppd PID    ${lac1}    plain
    ${restores} =    Count Log Lines    ${cp}    "msg":"sessions restored","count":1
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    ${solicits} =    dhcp6c Messages Sent    ${lac1}    solicit
    ${rebinds} =    dhcp6c Messages Sent    ${lac1}    rebind
    ${lease} =    L2TP Subscriber IPv6 Lease    ${cp}    ${sub}[id]
    Restart CP    ${cp}
    Wait For New Log Line    ${cp}    "msg":"sessions restored","count":1    ${restores}    60s
    Wait For New Audit Clean    ${cp}    ${audits}    60s
    # The rebuilt session, before any Renew reached the new process: a
    # Renew that slipped in ahead of this read moves the expiry and the
    # case waits for the one after it.
    ${counters} =    L2TP Counters    ${cp}
    ${renews} =    dhcp6c Messages Sent    ${lac1}    renew
    ${ours-after}    ${sub-after} =    Wait Until Keyword Succeeds    30s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Should Be Equal    ${sub-after}[id]    ${sub}[id]    the session's id changed across the restart
    ${rebuilt} =    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
    Should Be Equal    ${rebuilt}[ia-na][duid]    ${lease}[ia-na][duid]    the DUID of the rebuilt binding
    ${expiry} =    Set Variable    ${rebuilt}[ia-na][expires-at]
    # The Renew: sent by dhcp6c after the restart, answered from the
    # binding.
    Wait Until Keyword Succeeds    ${{ 2 * ${renewal-time} + 10 }}s    1s
    ...    dhcp6c Should Have Sent More Than    ${lac1}    renew    ${renews}
    Wait Until Keyword Succeeds    ${{ 2 * ${renewal-time} + 10 }}s    1s
    ...    Lease Should Have Been Renewed    ${sub}    ${expiry}
    L2TP Counter Delta Should Reach    ${cp}    ${counters}    ${dhcp6-replies}    1
    ${renewed} =    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
    Should Be Equal    ${renewed}[ia-na][duid]    ${lease}[ia-na][duid]    the DUID after the Renew
    ${now} =    dhcp6c Messages Sent    ${lac1}    solicit
    Should Be Equal As Integers    ${now}    ${solicits}    dhcp6c went back to a Solicit across the restart
    ${now} =    dhcp6c Messages Sent    ${lac1}    rebind
    Should Be Equal As Integers    ${now}    ${rebinds}    dhcp6c went on to a Rebind: its Renew was not answered
    ${running} =    dhcp6c Is Running    ${lac1}
    Should Be True    ${running}    dhcp6c died across the restart
    ${address-after} =    dhcp6c Address    ${lac1}    ${na-pool}
    Should Be Equal    ${address-after}    ${address}    dhcp6c's address changed across the restart
    ${pid-after} =    pppd PID    ${lac1}    plain
    Should Be Equal    ${pid-after}    ${pid}    pppd re-established across the restart
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
    LAC Pings Through    ${lac1}    ppp0    ${core-ip}

DHCPv6 Inside A Session Is Relayed To Kea And Its Reply Binds The Session
    [Documentation]    ADR 0106, research/ppp-dhcpv6-relay.md PPR-1,
    ...    PPR-2, PPR-4, PPR-5 (rfc9915 19.1.1, 19.2; TR-187 R-41):
    ...    tg-lac is put on the l2tp profile lns-relay, whose ipv6 mode
    ...    is RELAY toward kea-dhcp6 on the core. A new session's
    ...    dhcp6c is given an address and a prefix from Kea's pools,
    ...    never the control plane's; the session holds both on the CP
    ...    and on the member beside its SLAAC prefix, which is still
    ...    the link's own, and the address forwards. Nothing was
    ...    answered from the control plane's records. Kea's lease
    ...    records our level: hop 0, the tunnel group's gateway as the
    ...    link-address, the circuit as the Interface-Id, our
    ...    Subscriber-ID, the peer's link-local as the peer-address,
    ...    and no Client Link-Layer Address, since a session inside a
    ...    tunnel has no link-layer address. The l2tp profile is put
    ...    back whatever the outcome.
    Quiet The LACs
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/profile-relay.json
    Wait For New Audit Clean    ${cp}    ${audits}
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    ${before} =    L2TP Counters    ${cp}
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    ${kea-na-pool}
    Should Match Regexp    ${prefix}    ${kea-pd-pattern}    dhcp6c was delegated ${prefix}, not a prefix of Kea's
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
    L2TP Counter Delta Should Reach    ${cp}    ${before}    dhcpv6-relay-forwards    2
    L2TP Counter Delta Should Reach    ${cp}    ${before}    dhcpv6-relayed-replies    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    ${dhcp6-replies}    0
    ${rc}    ${lease} =    Run And Return Rc And Output
    ...    docker exec ${kea} cat /var/lib/kea/kea-leases6.csv 2>/dev/null | grep -i '^${address},' | tail -1
    Should Not Be Empty    ${lease}    kea-dhcp6 holds no lease for ${address}
    ${upper} =    Convert To Upper Case    ${lease}
    Should Contain    ${lease}    "link": "2001:db8:1::1"    Kea's lease lacks the gateway as link-address: ${lease}
    Should Contain    ${lease}    "hop": 0    Kea's lease lacks hop 0: ${lease}
    Should Contain    ${lease}    "peer": "fe80:    Kea's lease lacks the peer's link-local as peer-address: ${lease}
    ${interface-id} =    Evaluate    "0012%04X" % len("tg-lac") + "tg-lac".encode().hex().upper()
    ${subscriber-id} =    Evaluate    "0026%04X" % len("tg-lac") + "tg-lac".encode().hex().upper()
    Should Contain    ${upper}    ${interface-id}    Kea's lease lacks the circuit as Interface-Id: ${lease}
    Should Contain    ${upper}    ${subscriber-id}    Kea's lease lacks our Subscriber-ID: ${lease}
    Should Not Contain    ${upper}    004F0008    a Client Link-Layer Address was made for a session that has none: ${lease}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
    [Teardown]    Put The Dual Profile Back

DHCPv6 Inside A Session Is Proxied To Kea And Its Renewal Is Answered From The Record
    [Documentation]    ADR 0106, research/ppp-dhcpv6-relay.md PPR-1,
    ...    PPR-8 (ADR 0040 point 10): tg-lac is put on the l2tp profile
    ...    lns-proxy, whose ipv6 mode is PROXY toward kea-dhcp6 with a
    ...    client lease of 60 s and T1 at 15 s against Kea's 180 s and
    ...    60 s. A new session's dhcp6c is bound from Kea's pools through
    ...    the proxy and the session holds both. Its client renews at our
    ...    T1, well before Kea's: that Renew is answered by the control
    ...    plane from the lease record, no RENEW reaches Kea, and the
    ...    address still forwards. The l2tp profile is put back whatever
    ...    the outcome.
    [Tags]    slow
    Quiet The LACs
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/profile-proxy.json
    Wait For New Audit Clean    ${cp}    ${audits}
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    plain
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac1}    ${lac1-ip}    plain
    Wait For pppd Log    ${lac1}    plain    remote LL address fe80::
    ${before} =    L2TP Counters    ${cp}
    Start dhcp6c    ${lac1}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac1}    ${kea-na-pool}
    Should Match Regexp    ${prefix}    ${kea-pd-pattern}    dhcp6c was delegated ${prefix}, not a prefix of Kea's
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
    L2TP Counter Delta Should Reach    ${cp}    ${before}    dhcpv6-relayed-replies    1
    L2TP Counter Delta Should Be    ${cp}    ${before}    ${dhcp6-replies}    0
    ${line} =    Last Log Line    ${cp}    "msg":"dhcpv6 over ppp relayed reply"    "mode":"PROXY"
    Should Contain    ${line}    "ipv6":"${address}"    no proxied Reply bound ${address}: ${line}
    ${kea-renews} =    Kea Renews
    # Our T1 is 15 s and Kea's 60 s: a Renew inside 30 s is ours.
    Wait Until Keyword Succeeds    30s    1s    dhcp6c Should Have Sent More Than    ${lac1}    renew    0
    Wait Until Keyword Succeeds    10s    1s
    ...    L2TP Counter Delta Should Reach    ${cp}    ${before}    dhcpv6-proxy-answered-locally    1
    ${after} =    Kea Renews
    Should Be Equal As Integers    ${after}    ${kea-renews}    a proxied renewal before Kea's T1 reached Kea
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac1}    ping -6 -c 3 -i 0.3 -W 2 -I ${address} ${core-ip6}
    [Teardown]    Put The Dual Profile Back

*** Keywords ***
Kea Renews
    [Documentation]    How many RENEW messages kea-dhcp6 has logged
    ...    receiving (its packets logger at debug 55). A case that reads
    ...    it has the only session on Kea's link.
    ${rc}    ${n} =    Run And Return Rc And Output
    ...    docker logs ${kea} 2>&1 | grep -c 'DHCP6_PACKET_RECEIVED.*RENEW'
    RETURN    ${n}

Deploy L2TP LNS Lab
    [Documentation]    The deploy plus one idempotent step: the host's
    ...    kernel modules for lac2's data path, loaded when they are
    ...    not (a host that cannot is the kernel case's to fail).
    Reset Coverage    ${cover-nodes}
    Load L2TP Kernel Modules
    Deploy Topology    ${lab-file}

Destroy L2TP LNS Lab
    # xl2tpd's and pppd's logs are the LACs' side of the story; keep
    # them with the container logs.
    Create Directory    ${TEST_LOG_DIR}
    FOR    ${lac}    IN    ${lac1}    ${lac2}
        Run Keyword And Ignore Error    Docker Exec    ${lac}    pkill -CONT -x pppd
        Run Keyword And Ignore Error    Run Process    sh    -c    docker exec ${lac} sh -c "tail -n +1 /var/log/xl2tpd.log /var/log/pppd-*.log /var/log/dhcp6c.log" > ${TEST_LOG_DIR}/${lac}-xl2tpd.log 2>&1
    END
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    46-l2tp-lns    ${cover-nodes}

Quiet The LACs
    [Documentation]    The state every case can start from, whatever
    ...    ran before it: no xl2tpd and no pppd in either LAC, no
    ...    established tunnel, no L2TP subscriber and no session on the
    ...    member. xl2tpd exits without telling us (Stop xl2tpd), so
    ...    a session it carried ends on the member's echo timeout
    ...    (${echo-interval} s times ${echo-misses}) and its tunnel,
    ...    then empty, is closed by us; a tunnel that is still
    ...    established after that (one that held no session) is
    ...    cleared as an operator would, since this keyword makes a
    ...    starting state and asserts nothing about the ending.
    FOR    ${lac}    IN    ${lac1}    ${lac2}
        Docker Exec    ${lac}    pkill -CONT -x pppd
        # A dhcp6c left on an interface that is about to go: killed, so
        # no Release of its own reaches a session a case did not make.
        Docker Exec    ${lac}    pkill -KILL -x dhcp6c
        Stop xl2tpd    ${lac}
    END
    ${closed} =    Run Keyword And Return Status
    ...    Wait For No Established L2TP Tunnels    ${cp}    timeout=15s
    IF    not ${closed}
        ${left} =    Established L2TP Tunnels    ${cp}
        Log    tunnels the LACs' StopCCN did not close, cleared: ${left}    WARN
        FOR    ${tunnel}    IN    @{left}
            Run Keyword And Ignore Error    Clear L2TP Tunnel    ${cp}    ${tunnel}[id]
        END
        Wait For No Established L2TP Tunnels    ${cp}
    END
    Wait For L2TP Subscribers    ${cp}    0
    Wait For L2TP Sessions In VPP    ${up1}    0

Only Session Is
    [Documentation]    The lab holds exactly one L2TP session and it is
    ...    the section's on that LAC: its pppd runs with an address of
    ...    the pool on the interface, the one established tunnel from
    ...    the LAC's address carries one session, no other subscriber
    ...    has an l2tp block, and the member holds the session with its
    ...    echo offload on, which Commit turns on (ADR 0087 point 1).
    ...    Returns the tunnel's state and the subscriber's l2tp block.
    [Arguments]    ${lac}    ${lac-ip}    ${section}    ${ifname}=ppp0
    pppd PID    ${lac}    ${section}
    ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac}    ${ifname}
    Should Start With    ${local-ip}    ${pool}.    ${ifname} in ${lac} holds ${local-ip}, not an address of the pool
    ${ours} =    L2TP Tunnel To    ${cp}    ${lac-ip}
    L2TP Tunnel Should Read    ${ours}    sessions    1
    L2TP Subscribers Should Be    ${cp}    1
    ${sub} =    L2TP Subscriber Of Tunnel    ${cp}    ${ours}[id]
    L2TP Session Echo In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    RETURN    ${ours}    ${sub}

Ensure Session
    [Documentation]    The state a case needs, made by the case: left
    ...    alone when the case before left exactly it, else built from
    ...    a quiet lab with a fresh xl2tpd, so a case runs alone on a
    ...    standing lab. Returns the tunnel's state and the
    ...    subscriber's l2tp block.
    [Arguments]    ${lac}    ${lac-ip}    ${section}    ${ifname}=ppp0
    ${ready} =    Run Keyword And Return Status    Only Session Is    ${lac}    ${lac-ip}    ${section}    ${ifname}
    IF    not ${ready}
        Quiet The LACs
        Start xl2tpd    ${lac}
        LAC Places A Call    ${lac}    ${section}
    END
    ${ours}    ${sub} =    Wait Until Keyword Succeeds    45s    1s
    ...    Only Session Is    ${lac}    ${lac-ip}    ${section}    ${ifname}
    RETURN    ${ours}    ${sub}

Session And Tunnel Should End
    [Documentation]    After an ending: no L2TP subscriber, no session
    ...    on the member, no established tunnel from the LAC, and the
    ...    section's pppd gone from the LAC.
    [Arguments]    ${lac}    ${lac-ip}    ${section}
    Wait For L2TP Subscribers    ${cp}    0    20s
    Wait For L2TP Sessions In VPP    ${up1}    0
    Wait For No Established L2TP Tunnels    ${cp}    ${lac-ip}    20s
    Wait For pppd Gone    ${lac}    ${section}    20s

The Link's Router
    [Documentation]    The link-local at the other end of a pppd
    ...    interface: the peer address IPv6CP gave the kernel, which is
    ...    the address the link's Router Advertisements come from.
    [Arguments]    ${lac}    ${ifname}
    ${rc}    ${out} =    Docker Exec    ${lac}    ip -6 -o addr show dev ${ifname} scope link
    ${peer} =    Get Regexp Matches    ${out}    peer ([0-9a-f:]+)    1
    Should Not Be Empty    ${peer}    ${ifname} in ${lac} has no IPv6 peer: ${out}
    RETURN    ${peer}[0]

LAC Pings Through
    [Documentation]    Three pings from the LAC node out of a pppd
    ...    interface (bound to it, so they leave through the session
    ...    whatever the node's routes say) to an address, answered.
    [Arguments]    ${lac}    ${ifname}    ${target}
    Wait Until Keyword Succeeds    15s    2s
    ...    Docker Exec Should Succeed    ${lac}    ping -c 3 -i 0.3 -W 2 -I ${ifname} ${target}

pppd Should Hold A Global Address In
    [Arguments]    ${lac}    ${ifname}    ${prefix}
    ${addresses} =    pppd IPv6 Addresses    ${lac}    ${ifname}    global
    ${inside} =    Evaluate    [a for a in $addresses if a.startswith('${prefix}')]
    Should Not Be Empty    ${inside}    ${ifname} in ${lac} holds no address of ${prefix} (it holds ${addresses})

Session Block Should Contain
    [Arguments]    ${sub}    ${text}
    ${block} =    L2TP Session Show Block    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Contain    ${block}    ${text}    the session on ${up1}: ${block}

Echo Should Be Answered
    [Documentation]    The member has sent the session at least that
    ...    many Echo-Requests and is not waiting on more than the one
    ...    in flight.
    [Arguments]    ${sub}    ${floor}
    ${echo} =    L2TP Session Echo In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be True    ${echo}[sent] >= ${floor}    ${echo}[sent] Echo-Requests sent, want ${floor}
    Should Be True    ${echo}[missed] <= 1 and not ${echo}[timed-out]    the echoes are not answered: ${echo}

Node Error Count Reaches
    [Arguments]    ${node}    ${reason}    ${floor}
    ${n} =    VPP Node Error Count    ${cp}    ${logical-up}    ${node}    ${reason}
    Should Be True    ${n} >= ${floor}    ${node} "${reason}" stands at ${n}, want ${floor}

L2TP Input Errors
    [Documentation]    The counts of the reasons bng-l2tp-input4 drops
    ...    a data message for when its header or its PPP frame does
    ...    not parse, its session is unknown or its source is not the
    ...    session's, by reason.
    ${counts} =    Create Dictionary
    FOR    ${reason}    IN    truncated    bad_version    bad_length    ppp_short    no_session    spoofed    ip4_no_address
        ${n} =    VPP Node Error Count    ${cp}    ${logical-up}    bng-l2tp-input4    ${reason}
        Set To Dictionary    ${counts}    ${reason}=${n}
    END
    RETURN    ${counts}

Send SCCRQs
    [Documentation]    tests/lib/l2tp-send.py on the core host: the same
    ...    SCCRQ (rfc2661 6.1's required AVPs, the Assigned Tunnel ID
    ...    given) from one of the host's addresses and port 1701 to
    ...    a group's local address (tg-lac's unless given), that many
    ...    times at that rate, with the header's Ver field as given.
    ...    Returns its report: sent, and the header of everything that
    ...    came back.
    [Arguments]    ${source}    ${tunnel-id}    ${count}=1    ${rate}=0    ${wait}=2    ${ver}=2    ${to}=${local}
    ${out} =    Docker Exec Should Succeed    ${core}    python3 ${SEND} --src ${source} --dst ${to} --tunnel-id ${tunnel-id} --ver ${ver} --count ${count} --rate ${rate} --wait ${wait}
    ${report} =    Evaluate    json.loads($out)    modules=json
    RETURN    ${report}

Start UP Capture
    [Documentation]    tcpdump of a filter in the member's namespace on
    ...    its core port, the receive side only, for the seconds
    ...    given, into ${TEST_LOG_DIR}/46-l2tp-lns-<name>.txt: one line
    ...    per packet that matched. The filters read the L2TP header
    ...    behind the eight octet UDP header (rfc2661 3.1): udp[8] is
    ...    its first octet, T 0x80 and L 0x40, and with neither set the
    ...    header is six octets and the PPP frame starts at udp[14].
    [Arguments]    ${name}    ${seconds}    ${filter}
    ${file} =    Set Variable    ${TEST_LOG_DIR}/46-l2tp-lns-${name}.txt
    Create Directory    ${TEST_LOG_DIR}
    Remove File    ${file}
    Remove File    ${file}.err
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${up1}
    ${handle} =    Start Process    sudo    nsenter    -t    ${pid}    -n    timeout    -s    INT    ${seconds}
    ...    tcpdump    -i    eth2    -l    -nn    -e    -Q    in    ${filter}
    ...    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}

UP Capture Lines
    [Documentation]    Waits a capture out and returns its lines, one
    ...    per packet.
    [Arguments]    ${handle}    ${name}
    Wait For Process    ${handle}    timeout=30s
    ${out} =    Get File    ${TEST_LOG_DIR}/46-l2tp-lns-${name}.txt
    ${lines} =    Evaluate    [l for l in $out.splitlines() if l.strip()]
    RETURN    ${lines}

Ensure IPv6 Session
    [Documentation]    Ensure Session, and the LAC's kernel has taken a
    ...    Router Advertisement on the interface: IPv6CP is open, the
    ...    member advertises on the session and the kernel has stopped
    ...    soliciting by itself, so a solicitation the member counts
    ...    from here on is one the case sent. For lac2 the host's
    ...    kernel modules are asked for first and the call must be on
    ...    the kernel data path. Returns the tunnel's state and the
    ...    subscriber's l2tp block.
    [Arguments]    ${lac}    ${lac-ip}    ${section}
    IF    '${lac}' == '${lac2}'    L2TP Kernel Modules Should Be Loaded
    ${ours}    ${sub} =    Ensure Session    ${lac}    ${lac-ip}    ${section}
    IF    '${lac}' == '${lac2}'
        ${command} =    pppd Command Line    ${lac}    ${section}
        Should Contain    ${command}    pppol2tp    xl2tpd in lac2 did not take the kernel data path (its pppd runs as: ${command})
    END
    Wait Until Keyword Succeeds    20s    1s
    ...    LAC Should Have Heard An Advertisement    ${lac}
    RETURN    ${ours}    ${sub}

Both Sessions Are Up
    [Documentation]    lac1's `pap` call and lac2's `kernel` call, two
    ...    subscribers (user3 and user1), each the one session of its
    ...    LAC's tunnel, installed on the member with its echo offload
    ...    and advertised to.
    L2TP Subscribers Should Be    ${cp}    2
    FOR    ${lac}    ${ip}    ${section}    IN
    ...    ${lac1}    ${lac1-ip}    pap
    ...    ${lac2}    ${lac2-ip}    kernel
        pppd PID    ${lac}    ${section}
        ${local-ip}    ${peer-ip} =    pppd IPv4 Addresses    ${lac}    ppp0
        Should Start With    ${local-ip}    ${pool}.    ppp0 in ${lac} holds ${local-ip}, not an address of the pool
        ${ours} =    L2TP Tunnel To    ${cp}    ${ip}
        L2TP Tunnel Should Read    ${ours}    sessions    1
        ${sub} =    L2TP Subscriber Of Tunnel    ${cp}    ${ours}[id]
        L2TP Session Echo In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
        LAC Should Have Heard An Advertisement    ${lac}
    END

Ensure Both Sessions
    [Documentation]    The one state of this suite with two sessions,
    ...    made from a quiet lab: a call from each LAC, so the two
    ...    sessions are on two tunnels and two data paths. Every other
    ...    case's Ensure Session quiets the lab again.
    Quiet The LACs
    Start xl2tpd    ${lac1}
    LAC Places A Call    ${lac1}    pap
    Start xl2tpd    ${lac2}
    LAC Places A Call    ${lac2}    kernel
    Wait Until Keyword Succeeds    60s    1s    Both Sessions Are Up
    ${command} =    pppd Command Line    ${lac2}    kernel
    Should Contain    ${command}    pppol2tp    xl2tpd in lac2 did not take the kernel data path (its pppd runs as: ${command})

RS Counters
    [Documentation]    The counts of the member's node for a Router
    ...    Solicitation out of an L2TP session, by reason: handed to
    ...    the RA sender, over the session's intake limit, invalid, and
    ...    on a session with no RA state. The names are the suite's
    ...    variables.
    ${counts} =    Create Dictionary
    FOR    ${reason}    IN    ${rs-handed}    ${rs-limited}    ${rs-invalid}    ${rs-no-ra}
        ${n} =    VPP Node Error Count    ${cp}    ${logical-up}    ${rs-node}    ${reason}
        Set To Dictionary    ${counts}    ${reason}=${n}
    END
    RETURN    ${counts}

RS Counter Should Have Moved
    [Documentation]    One of those counts has moved, since a snapshot
    ...    taken with RS Counters, by at least and at most so many.
    [Arguments]    ${before}    ${reason}    ${least}    ${most}
    ${n} =    VPP Node Error Count    ${cp}    ${logical-up}    ${rs-node}    ${reason}
    ${moved} =    Evaluate    ${n} - ${before}[${reason}]
    Should Be True    ${least} <= ${moved} <= ${most}    ${rs-node} "${reason}" moved by ${moved}, want ${least} to ${most}

LNS Link Local
    [Documentation]    The LNS's link-local on a call's link, as pppd
    ...    logged it when IPv6CP opened ("remote LL address"): the
    ...    source of everything the LNS and its member send into the
    ...    session unasked. pppd pads each group with zeros, so the
    ...    text is brought to the form the kernel prints.
    [Arguments]    ${lac}    ${section}
    ${log} =    pppd Log    ${lac}    ${section}
    ${lls} =    Get Regexp Matches    ${log}    remote LL address (fe80::[0-9a-f:]+)    1
    Should Not Be Empty    ${lls}    pppd of ${section} in ${lac} logged no remote link-local: ${log}
    ${ll} =    Evaluate    str(ipaddress.ip_address($lls[-1]))    modules=ipaddress
    RETURN    ${ll}

Advertisement Should Be The Link's
    [Documentation]    One advertisement of rs-send.py's report is the
    ...    one the member sends on an LNS session's link (rfc4861 4.2
    ...    and 6.1.2; ADR 0087 points 6 and 23): from the LNS's
    ...    link-local to all-nodes with hop limit 255, M and O set (the
    ...    suite's profiles both have an IA_NA source), the Router
    ...    Lifetime three intervals, the profile's RDNSS, no Source
    ...    Link-Layer Address option (a PPP link has no such address),
    ...    and one Prefix Information option for the session's /64
    ...    inside the given prefix with A set, L clear and the
    ...    profile's lifetimes, or none at all when the prefix given is
    ...    empty.
    [Arguments]    ${ra}    ${lac}    ${section}    ${prefix}=${slaac}
    ${ll} =    LNS Link Local    ${lac}    ${section}
    Should Be Equal    ${ra}[src]    ${ll}    the advertisement's source: ${ra}
    Should Be Equal    ${ra}[dst]    ff02::1    the advertisement's destination: ${ra}
    Should Be Equal As Integers    ${ra}[hop_limit]    255    the advertisement's hop limit: ${ra}
    Should Be True    ${ra}[managed] and ${ra}[other]    M and O are not both set: ${ra}
    Should Be Equal As Integers    ${ra}[router_lifetime]    ${ra-lifetime}    the Router Lifetime: ${ra}
    Dictionary Should Contain Key    ${ra}    rdnss    no RDNSS option: ${ra}
    Should Be Equal    ${ra}[rdnss][0]    ${dns6}    the RDNSS: ${ra}
    Should Not Be True    ${ra}[source_link_layer]    a link-layer option on a PPP link: ${ra}
    ${prefixes} =    Set Variable    ${ra}[prefixes]
    IF    '${prefix}' == ''
        Should Be Empty    ${prefixes}    a Prefix Information option with no SLAAC source: ${ra}
        RETURN
    END
    Length Should Be    ${prefixes}    1    Prefix Information options: ${prefixes}
    Should Start With    ${prefixes}[0][prefix]    ${prefix}    the prefix: ${prefixes}
    Should Be Equal As Integers    ${prefixes}[0][prefix_len]    64
    Should Be True    ${prefixes}[0][autonomous]    A clear: ${prefixes}
    Should Not Be True    ${prefixes}[0][on_link]    L set on a PPP link: ${prefixes}
    Should Be Equal As Integers    ${prefixes}[0][valid]    ${valid}
    Should Be Equal As Integers    ${prefixes}[0][preferred]    ${preferred}

Session Should Hold The Binding
    [Documentation]    The session holds what dhcp6c was given, on the
    ...    CP and on the member. Its ipv6-lease has both arms BOUND,
    ...    the IA_NA with the address and IAID 1, the IA_PD with the
    ...    prefix and IAID 2 (dhcp6c.conf's), both under one DUID. The
    ...    member's session holds the address and the prefix, beside
    ...    its SLAAC prefix or, for a session with no SLAAC source,
    ...    with none. Returns the ipv6-lease block.
    [Arguments]    ${sub}    ${address}    ${prefix}    ${with_slaac}=${True}
    ${lease} =    L2TP Subscriber IPv6 Lease    ${cp}    ${sub}[id]
    Should Be True    'ia-na' in $lease and 'ia-pd' in $lease    subscriber ${sub}[id] does not hold both arms: ${lease}
    Should Be Equal    ${lease}[ia-na][address]    ${address}    the IA_NA address: ${lease}
    Should Be Equal    ${lease}[ia-pd][address]    ${prefix}    the delegated prefix: ${lease}
    Should Be Equal    ${lease}[ia-na][status]    BOUND    ${lease}
    Should Be Equal    ${lease}[ia-pd][status]    BOUND    ${lease}
    Should Be Equal As Integers    ${lease}[ia-na][iaid]    1    the IAID of the IA_NA: ${lease}
    Should Be Equal As Integers    ${lease}[ia-pd][iaid]    2    the IAID of the IA_PD: ${lease}
    Should Not Be Empty    ${lease}[ia-na][duid]    no DUID on the binding: ${lease}
    Should Be Equal    ${lease}[ia-pd][duid]    ${lease}[ia-na][duid]    the two arms under two DUIDs: ${lease}
    ${ipv6} =    L2TP Session IPv6 In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Equal    ${ipv6}[address]    ${address}    the member's session: ${ipv6}
    Should Be Equal    ${ipv6}[pd]    ${prefix}    the member's session: ${ipv6}
    IF    ${with_slaac}
        Should Start With    ${ipv6}[slaac]    ${slaac}    the member's session: ${ipv6}
    ELSE
        Should Be Empty    ${ipv6}[slaac]    the member's session holds a SLAAC prefix: ${ipv6}
    END
    RETURN    ${lease}

Session Should Hold No Binding
    [Documentation]    After a Release: the session's ipv6-lease has no
    ...    arm, and the member's session holds neither the address nor
    ...    the prefix but still its SLAAC prefix.
    [Arguments]    ${sub}
    ${lease} =    L2TP Subscriber IPv6 Lease    ${cp}    ${sub}[id]
    Should Be True    'ia-na' not in $lease and 'ia-pd' not in $lease    subscriber ${sub}[id] still holds an arm: ${lease}
    ${ipv6} =    L2TP Session IPv6 In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Empty    ${ipv6}[address]    the member's session still holds the address: ${ipv6}
    Should Be Empty    ${ipv6}[pd]    the member's session still holds the prefix: ${ipv6}
    Should Start With    ${ipv6}[slaac]    ${slaac}    the member's session lost its SLAAC prefix: ${ipv6}

Session Holds No Address
    [Documentation]    A session that stands with nothing bound: its
    ...    ipv6-lease has no arm and the member's session holds no
    ...    address, no delegated prefix and no SLAAC prefix.
    [Arguments]    ${sub}
    ${lease} =    L2TP Subscriber IPv6 Lease    ${cp}    ${sub}[id]
    Should Be True    'ia-na' not in $lease and 'ia-pd' not in $lease    subscriber ${sub}[id] still holds an arm: ${lease}
    ${ipv6} =    L2TP Session IPv6 In VPP    ${up1}    ${sub}[local-session-id]    ${sub}[peer-session-id]
    Should Be Empty    ${ipv6}[address]    the member's session still holds the address: ${ipv6}
    Should Be Empty    ${ipv6}[pd]    the member's session still holds the prefix: ${ipv6}
    Should Be Empty    ${ipv6}[slaac]    the member's session holds a SLAAC prefix: ${ipv6}

dhcp6c Should Be Bound To
    [Documentation]    dhcp6c runs in the LAC and what it holds is what
    ...    the session holds.
    [Arguments]    ${lac}    ${sub}
    ${running} =    dhcp6c Is Running    ${lac}
    Should Be True    ${running}    dhcp6c is not running in ${lac}
    ${address} =    dhcp6c Address    ${lac}    ${na-pool}
    ${prefix} =    dhcp6c Delegated Prefix    ${lac}
    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}

Ensure DHCPv6 Session
    [Documentation]    The state the DHCPv6 cases after the first need,
    ...    made by the case: Ensure IPv6 Session, and dhcp6c bound on
    ...    it, left alone when the case before left exactly that and
    ...    started otherwise. Returns the tunnel's state, the
    ...    subscriber's l2tp block, the IA_NA address and the delegated
    ...    prefix.
    [Arguments]    ${lac}    ${lac-ip}    ${section}
    ${ours}    ${sub} =    Ensure IPv6 Session    ${lac}    ${lac-ip}    ${section}
    ${bound} =    Run Keyword And Return Status    dhcp6c Should Be Bound To    ${lac}    ${sub}
    IF    not ${bound}    Start dhcp6c    ${lac}
    ${address}    ${prefix} =    Wait For dhcp6c Bound    ${lac}    ${na-pool}
    Wait Until Keyword Succeeds    15s    1s
    ...    Session Should Hold The Binding    ${sub}    ${address}    ${prefix}
    RETURN    ${ours}    ${sub}    ${address}    ${prefix}

Lease Should Have Been Renewed
    [Documentation]    The IA_NA of the session's lease expires later
    ...    than the instant given: a Reply to a Renew moved it on.
    [Arguments]    ${sub}    ${expiry}
    ${lease} =    L2TP Subscriber IPv6 Lease    ${cp}    ${sub}[id]
    Should Be True    int($lease['ia-na']['expires-at']) > int($expiry)    the IA_NA still expires at ${expiry}: ${lease}

Put The Dual Profile Back
    [Documentation]    tg-lac back on the subscriber profile `homes`,
    ...    from a quiet lab, so no session made under homes-dhcp6
    ...    outlives the case that asked for it.
    Quiet The LACs
    ${audits} =    Count Log Lines    ${cp}    "msg":"audit clean"
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/profile-homes.json
    Wait For New Audit Clean    ${cp}    ${audits}
