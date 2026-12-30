# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
v0's 04-pppoe-local on the CUPS pair with the bng_pppoe plugin (osvbng
#155, ADR 0032 points 7 and 8, ADR 0034): a LOCAL policy whose username
is the PPP peer id admits user1 by CHAP and then by PAP, the address and
DNS come from the pool, traffic forwards both ways through the plugin's
decap and encap, the UP answers the client's echoes and generates its
own with no echo punted to the CP, and the client's Terminate-Request
ends the session with the entity gone from the plugin. A wrong password
is refused at the Authenticate stage and nothing is installed.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Resource            ../common.robot
Resource            ../osvbng.robot
Resource            ../bngblaster.robot
Resource            ../ndclient.robot
Library             Collections

Suite Setup         Deploy PPPoE Lab
Suite Teardown      Destroy PPPoE Lab

*** Variables ***
${lab-name}         osvbng-pppoe-local
${lab-file}         ${CURDIR}/07-pppoe-local.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${virtual-mac}      02:00:5e:00:01:01
${gateway6-ll}      fe80::5eff:fe00:101
${client-mac}       02:00:00:00:00:01
# The circuit's tags as the client frames them (config-chap.json's
# 1:1 100/7 over the CP's qinq circuit).
${client-vlan}      100.7
${ra-interval}      6

*** Test Cases ***
UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

The UP Advertises The Echo Offload It Found
    [Documentation]    PP-82, PP-84: the agent's lcp_echo_offload bit is
    ...    the driver's report of bng_pppoe (ADR 0032 point 5). Whether
    ...    the SCi associated before or after VPP came up depends on
    ...    the box; either way the CP admits the PADI below, which is
    ...    the bit arriving (a Hello sent too early is replaced,
    ...    TestLcpEchoOffloadBitFollowsTheDriver).
    Wait For Log Line    ${up1}    "msg":"bng_pppoe capabilities"    60s    "lcp_echo_offload":true
    Wait For Log Line    ${cp}    "msg":"association"    60s    "dataplane":"vpp","lcp_echo_offload":true

Configuration Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

Attachment Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1

A CHAP Subscriber Comes Online By Its Peer Id
    [Documentation]    PADI to IPCP Opened: the policy's $peer-id$ names
    ...    user1, the local provider checks the CHAP Response against
    ...    the user's password (rfc1994 4.1), the address is the pool's
    ...    and the PppoeSession entity reaches the plugin.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    1
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Match Regexp    ${sessions}    10\\.1\\.1\\.\\d+ vrf 0 mtu 1492    the session's address and MRU
    Should Contain    ${sessions}    echo every 5s, 3 misses allowed

The Dual-Stack Subscriber Holds A SLAAC Prefix And A Delegated Prefix
    [Documentation]    PP-92, PP-97, PP-99, PP-105, PP-106 (rfc5072 4.1 and
    ...    5, rfc4862 5.5.3, rfc9915 18.3 in-band): IPv6CP opens with the
    ...    group's identifier and the peer's, the SLAAC /64 from the
    ...    slaac-pool rides the entity, the client forms its address
    ...    from the RA's prefix (ipv6-prefix in session-info), the
    ...    in-band Solicit with Rapid Commit binds a /56 from the
    ...    pd-pool, and the plugin holds both prefixes for the session.
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    ${prefix} =    Session Info Field    ${subscribers}    1    ipv6-prefix
    Should Match Regexp    ${prefix}    ^2001:db8:3:[0-9a-f:]*/64$    the client's SLAAC prefix is ${prefix}
    ${pd} =    Session Info Field    ${subscribers}    1    ipv6-delegated-prefix
    Should Match Regexp    ${pd}    ^2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56$    the delegated prefix is ${pd}
    ${state} =    Session Info Field    ${subscribers}    1    ip6cp-state
    Should Be Equal    ${state}    Opened
    Log Line Present    ${cp}    "msg":"dhcpv6 over ppp reply"    "type":"reply"
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3

The Link's RA Carries The Prefix With A Set And No Link-Layer Option
    [Documentation]    ADR 0041 amendment points 1 to 3 (PP-98, PP-100 to
    ...    PP-103): the RA is framed inside the session from the group's
    ...    link-local, hop limit 255, M clear (no IA_NA source) and O set,
    ...    Router Lifetime 3 x the interval, RDNSS and DNSSL, one Prefix
    ...    Information option for the session's /64 with A set and L
    ...    clear and the profile's lifetimes, and no Source Link-Layer
    ...    Address option (rfc4861 4.6.1: PPP has no link-layer address);
    ...    two of them at most the interval apart.
    ${sid} =    PPPoE Session Id In VPP    ${up1}
    ${ras} =    Client Listens For RAs Over PPPoE    ${subscribers}    eth1    ${client-mac}    ${sid}    ${${ra-interval} * 3}    ${client-vlan}
    ${n} =    Get Length    ${ras}
    Should Be True    ${n} >= 2    ${n} RAs in ${${ra-interval} * 3}s: ${ras}
    ${ra} =    Get From List    ${ras}    -1
    Should Be Equal    ${ra}[src]    ${gateway6-ll}    RA source ${ra}[src]
    Should Be Equal    ${ra}[dst]    ff02::1
    Should Be Equal    ${ra}[src_mac]    ${virtual-mac}
    Should Be Equal As Integers    ${ra}[hop_limit]    255
    Should Not Be True    ${ra}[managed]    M set with no IA_NA source
    Should Be True    ${ra}[other]
    Should Be Equal As Integers    ${ra}[router_lifetime]    ${${ra-interval} * 3}
    Should Be Equal    ${ra}[rdnss][0]    2001:db8::53
    Should Be Equal    ${ra}[dnssl][0]    lab.example
    Dictionary Should Not Contain Key    ${ra}    source_link_layer    a link-layer option on a PPP link
    ${prefixes} =    Set Variable    ${ra}[prefixes]
    ${count} =    Get Length    ${prefixes}
    Should Be Equal As Integers    ${count}    1    prefix options: ${prefixes}
    Should Match Regexp    ${prefixes}[0][prefix]    ^2001:db8:3:[0-9a-f:]*$
    Should Be Equal As Integers    ${prefixes}[0][prefix_len]    64
    Should Be True    ${prefixes}[0][autonomous]
    Should Not Be True    ${prefixes}[0][on_link]
    Should Be Equal As Integers    ${prefixes}[0][valid]    120
    Should Be Equal As Integers    ${prefixes}[0][preferred]    60
    ${gap} =    Evaluate    $ras[-1]['time'] - $ras[-2]['time']
    Should Be True    ${gap} <= ${ra-interval} + 1    RAs ${gap}s apart with interval ${ra-interval}

An NS For The Gateway's Link-Local Over The Link Is Answered Without A Link-Layer Option
    [Documentation]    PP-101, PP-104 (rfc4861 7.2.4; ADR 0041 amendment
    ...    point 3): the NS inside the session for the group's link-local
    ...    draws an NA from the active member, framed in the session,
    ...    R, S and O set, from the targeted address, with no Target
    ...    Link-Layer Address option.
    ${sid} =    PPPoE Session Id In VPP    ${up1}
    ${ll} =    Session Link Local In VPP    ${up1}
    ${na} =    Client Neighbor Solicitation Over PPPoE    ${subscribers}    eth1    ${client-mac}    ${sid}    ${virtual-mac}    ${gateway6-ll}    ${ll}    ${client-vlan}
    Should Not Be Equal    ${na}    ${None}    the NS over the link went unanswered
    Should Be Equal    ${na}[kind]    na
    Should Be Equal    ${na}[target]    ${gateway6-ll}
    Should Be Equal    ${na}[src]    ${gateway6-ll}
    Should Be Equal    ${na}[dst]    ${ll}
    Should Be True    ${na}[router] and ${na}[solicited] and ${na}[override]
    Should Be Equal As Integers    ${na}[hop_limit]    255
    Dictionary Should Not Contain Key    ${na}    target_link_layer    a link-layer option on a PPP link

An Echo From The Peer's Link-Local To Ours Is Answered Inside The Session
    [Documentation]    rfc4443 4.2 (osvbng #1043): a CPE whose WAN holds
    ...    a link-local alone, the usual PPPoE client with a delegated
    ...    prefix, tests its default router by pinging our link-local
    ...    from its own. The reply leaves inside the session, by the
    ...    route to the peer's link-local in the circuit's link-local
    ...    table. Unanswered, it met a glean that solicits a neighbour no
    ...    PPP link has.
    ${sid} =    PPPoE Session Id In VPP    ${up1}
    ${ll} =    Session Link Local In VPP    ${up1}
    ${reply} =    Client Echo Request Over PPPoE    ${subscribers}    eth1    ${client-mac}    ${sid}    ${virtual-mac}    ${gateway6-ll}    ${ll}    ${client-vlan}
    Should Not Be Equal    ${reply}    ${None}    our link-local did not answer an echo from ${ll} inside the session
    Should Be Equal    ${reply}[kind]    echo
    Should Be Equal    ${reply}[src]    ${gateway6-ll}
    Should Be Equal    ${reply}[dst]    ${ll}

The UP Answers The Echoes And The CP Sees None
    [Documentation]    PP-84, PP-86: the client's Echo-Requests are
    ...    answered in the dataplane and ours leave on the interval;
    ...    the CP's punt log carries no echo (TR-459 6.8.5).
    Wait Until Keyword Succeeds    30s    2s
    ...    PPPoE Echoes Flow In VPP    ${up1}
    Verify No Session Flaps    ${subscribers}
    ${punted} =    Count Log Lines    ${cp}    "msg":"pppoe punt not parseable"
    Should Be Equal As Integers    ${punted}    0

Traffic Forwards Both Ways Through The Plugin
    [Documentation]    IPv4, the SLAAC address and the delegated prefix,
    ...    each both ways (six flows): the /64 and the /56 are routes to
    ...    the session's DPO downstream and admitted whole as its sources
    ...    upstream (ADR 0042 amendment points 2 and 3).
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Not Match Regexp    ${sessions}    rx 0 packets    no upstream packets decapsulated
    Should Not Match Regexp    ${sessions}    tx 0 packets    no downstream packets encapsulated
    Should Not Match Regexp    ${sessions}    rx6 0 packets    no upstream IPv6 decapsulated
    Should Not Match Regexp    ${sessions}    tx6 0 packets    no downstream IPv6 encapsulated

The Client's Terminate-Request Ends The Session
    [Documentation]    rfc1661 5.5, rfc2516 5.5: blaster's clean stop
    ...    sends Terminate-Request then PADT; the session ends through
    ...    the one routine with User Request and the plugin's entry goes
    ...    with the SLAAC and delegated prefix routes.
    Stop BNG Blaster    ${subscribers}
    ${flapped} =    Verify Report    ${subscribers}    1    flows=6
    Should Be Equal As Integers    ${flapped}    0
    Wait For Log Line    ${cp}    "msg":"pppoe session ended"    30s    "cause":1,"reason":"","installed":true
    Wait For PPPoE Sessions Gone From VPP    ${up1}
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Not Match Regexp    ${fib}    2001:db8:3:[0-9a-f:]*/64    the SLAAC route outlived the session
    Should Not Match Regexp    ${fib}    2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56    the delegated prefix route outlived the session

IPv6CP Closing Alone Takes Both Prefixes And The Client Solicits Again On The Same Session
    [Documentation]    vbng #601, ADR 0040's amendment of 2026-12-06
    ...    (rfc1661 3.7, 4.4 tld): the client closes IPv6CP and nothing
    ...    else. The SLAAC prefix and the delegated prefix its in-band
    ...    DHCPv6 bound leave the session on the user plane together,
    ...    with their routes (before, the delegated prefix stayed
    ...    installed with no next hop until its lease ran out), the
    ...    PPPoE session and its IPv4 stay, and when the client opens
    ...    IPv6CP again it is given a prefix and solicits and is bound
    ...    again on the same session.
    Start BNG Blaster In Background    ${subscribers}
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    ${sid} =    PPPoE Session Id In VPP    ${up1}
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    ip6cp-close session-id 1
    Should Be Equal As Integers    ${rc}    0    ip6cp-close failed: ${out}
    Wait Until Keyword Succeeds    20s    1s
    ...    PPPoE Session Holds No IPv6    ${up1}
    ${fib} =    Execute VPP Command    ${up1}    show ip6 fib
    Should Not Match Regexp    ${fib}    2001:db8:3:[0-9a-f:]*/64    the SLAAC route outlived IPv6CP
    Should Not Match Regexp    ${fib}    2001:db8:3[0-9a-f]{2}:[0-9a-f:]*/56    the delegated prefix route outlived IPv6CP
    ${sid-closed} =    PPPoE Session Id In VPP    ${up1}
    Should Be Equal    ${sid-closed}    ${sid}    the session did not outlive its IPv6CP
    Session Info Field Should Match    ${subscribers}    1    ipcp-state    Opened
    Session Info Field Should Match    ${subscribers}    1    session-state    Established
    # Our IPv6CP is Stopping for one Restart time after the peer's
    # Terminate-Request (rfc1661 4.2) and takes a Configure-Request
    # once it has stopped.
    Sleep    4s    one Restart time, as the comment above has it
    ${rc}    ${out} =    BNG Blaster CLI Command    ${subscribers}    ip6cp-open session-id 1
    Should Be Equal As Integers    ${rc}    0    ip6cp-open failed: ${out}
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait Until Keyword Succeeds    30s    1s
    ...    Session Info Field Should Match    ${subscribers}    1    dhcpv6-state    Bound
    ${sid-opened} =    PPPoE Session Id In VPP    ${up1}
    Should Be Equal    ${sid-opened}    ${sid}    IPv6CP opened again on another session
    Session Info Field Should Match    ${subscribers}    1    flapped    0
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

An IPv6 Source Outside The Session's Prefixes Is Dropped And Counted
    [Documentation]    ADR 0042 amendment point 3 (TR-459 6.8.1.5): a
    ...    client that sources its IPv6 flow from outside the SLAAC /64
    ...    and the delegated prefix (a raw upstream stream with blaster's
    ...    access-ipv6-source-address override) is dropped by name in
    ...    bng_pppoe and the stream never verifies.
    ${spoofed0} =    VPP Node Error Count    ${cp}    up-lab-1    bng-pppoe-input    ip6_spoofed
    Start BNG Blaster In Background    ${subscribers}    /config/config-spoof.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Session Holding IPv6    ${up1}    2001:db8:3    2001:db8:3
    Wait Until Keyword Succeeds    30s    2s
    ...    Node Error Count Exceeds    ${cp}    up-lab-1    bng-pppoe-input    ip6_spoofed    ${spoofed0}
    # The counters run on across the change that gave the link its
    # IPv6 (bng_pppoe 1.4, ADR 0047), so the client's link-local
    # Router Solicitation from before stays counted; what matters is
    # that the stream adds nothing while it runs.
    ${rx6} =    PPPoE Session RX6 Packets    ${up1}
    Sleep    3s    three seconds in which the spoofed stream must add nothing
    ${rx6-after} =    PPPoE Session RX6 Packets    ${up1}
    Should Be Equal As Integers    ${rx6-after}    ${rx6}    the spoofed stream was decapsulated (${rx6} then ${rx6-after})
    ${stats} =    BNG Blaster Stream Stats    ${subscribers}
    Should Be Equal As Integers    ${stats}[total-flows]    1    streams: ${stats}
    Should Be Equal As Integers    ${stats}[verified-flows]    0    the spoofed stream verified: ${stats}
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

An IPv4-Only Client Rejects IPv6CP And Comes Up IPv4-Only
    [Documentation]    PP-41, PP-89 (rfc1661 5.7, rfc7084 WLL-3): a client
    ...    with ip6cp off Protocol-Rejects our IPv6CP; that NCP alone
    ...    finishes, the session installs with IPv4 and no RA, and the
    ...    plugin holds no IPv6 for it.
    Start BNG Blaster In Background    ${subscribers}    /config/config-ipv4-only.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Traffic Flowing    ${subscribers}    1
    ${sessions} =    Execute VPP Command    ${up1}    show bng_pppoe sessions
    Should Not Match Regexp    ${sessions}    2001:db8:3:[0-9a-f:]*/64    an IPv4-only client was given a SLAAC prefix
    Wait For Log Line    ${cp}    "msg":"pppoe session installed"    10s    "first":true
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A PAP Subscriber Comes Online By Its Peer Id
    [Documentation]    rfc1334 2.2: the same user by PAP, the password
    ...    compared whole.
    ${installed} =    Count Log Lines    ${cp}    "msg":"pppoe session installed"
    Start BNG Blaster In Background    ${subscribers}    /config/config-pap.json
    Wait For Sessions Established    ${subscribers}    1
    Wait For New Log Line    ${cp}    "msg":"pppoe session installed"    ${installed}    30s
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Wait For Traffic Flowing    ${subscribers}    1    flows=6
    Stop BNG Blaster    ${subscribers}
    Wait For PPPoE Sessions Gone From VPP    ${up1}

A Wrong Password Is Refused Before Anything Is Installed
    [Documentation]    rfc1994 4.2: an unequal Response draws a Failure
    ...    and the link is terminated; the Authenticate stage refuses,
    ...    no address is bound and the plugin holds nothing.
    ${refusals} =    Count Log Lines    ${cp}    "msg":"pppoe admission refused"
    Start BNG Blaster In Background    ${subscribers}    /config/config-wrong-password.json
    Wait For New Log Line    ${cp}    "msg":"pppoe admission refused"    ${refusals}    30s
    Sessions Established Should Be    ${subscribers}    0
    No PPPoE Sessions In VPP    ${up1}
    Stop BNG Blaster    ${subscribers}
    ${established} =    Report Field    ${subscribers}    $r.get("sessions-established", 0)
    Should Be Equal As Integers    ${established}    0

A Reply Injected Toward A Down Port Is Counted As A Drop And VPP Lives
    [Documentation]    vbng #64: bng_punt's egress node gave an injected
    ...    frame an RX interface of ~0, and VPP's error-drop counts a
    ...    drop against RX with no check of the index, so the first
    ...    reply the port's output node dropped (the port down under a
    ...    handshake) ended VPP with a SIGSEGV in interface_drop_fn.
    ...    The frame now carries the interface it leaves through: the
    ...    drop is counted, the same VPP keeps running and the
    ...    subscriber comes online once the port is back.
    ${pid} =    VPP PID    ${up1}
    Start BNG Blaster In Background    ${subscribers}
    Wait Until Keyword Succeeds    120s    1s
    ...    A Reply Is Injected Toward The Down Port
    ${now} =    VPP PID    ${up1}
    Should Be Equal    ${now}    ${pid}    VPP was relaunched under the injects
    Execute VPP Command    ${up1}    set interface state host-eth1 up
    Wait For Sessions Established    ${subscribers}    1
    Wait For PPPoE Sessions In VPP    ${up1}    1
    Stop BNG Blaster    ${subscribers}
    [Teardown]    Release The CP And The Access Port

*** Keywords ***
A Reply Is Injected Toward The Down Port
    [Documentation]    One round of a race made common: the CP is held
    ...    while the client's PADI is punted and forwarded to it, the
    ...    access port goes down, and the CP is released with the PADI
    ...    and the port's notice both waiting on different streams. A
    ...    round the PADO won shows as a frame the port's output node
    ...    dropped as "interface is down"; nothing else leaves through
    ...    the port while no session is up. A VPP that died in the
    ...    round fails the read of the counter.
    Run Process    docker    pause    ${cp}
    Execute VPP Command    ${up1}    set interface state host-eth1 up
    Sleep    4s    a PADI of the client's retry is punted and waits at the CP
    ${before} =    VPP Node Counter    ${up1}    host-eth1-output    interface is down
    Execute VPP Command    ${up1}    set interface state host-eth1 down
    Run Process    docker    unpause    ${cp}
    Sleep    2s    the CP answers what waited
    ${after} =    VPP Node Counter    ${up1}    host-eth1-output    interface is down
    Should Be True    ${after} > ${before}    no reply reached the down port in this round

Release The CP And The Access Port
    Run Process    docker    unpause    ${cp}
    Run Keyword And Ignore Error    Execute VPP Command    ${up1}    set interface state host-eth1 up

Deploy PPPoE Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy PPPoE Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    07-pppoe-local    ${cover-nodes}
