# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       The core router oracle (ADR 0038 point 13): an FRR
...                 container (quay.io/frrouting/frr at the release
...                 docker/Dockerfile.up pins, started by
...                 tests/lib/frr-core.sh) peering with the members over
...                 iBGP from their loopbacks with OSPF on the links, or
...                 eBGP over a link where a suite says so. Its BGP table
...                 and RIB are where the network's downstream goes, so
...                 they are what a switchover is judged by (TR-459
...                 R-135). Every observation is vtysh's JSON parsed here.
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            common.robot

*** Keywords ***
Vtysh On Core
    [Arguments]    ${core}    ${command}
    ${rc}    ${out} =    Run And Return Rc And Output    docker exec ${core} vtysh -c "${command}"
    Should Be Equal As Integers    ${rc}    0    vtysh on ${core}: ${out}
    RETURN    ${out}

Core JSON
    [Documentation]    One show as JSON; an empty answer (a prefix not
    ...    in the table) is an empty object.
    [Arguments]    ${core}    ${command}
    ${out} =    Vtysh On Core    ${core}    ${command} json
    ${v} =    Evaluate    json.loads($out) if $out.strip() else {}    modules=json
    RETURN    ${v}

Vrf Option
    [Documentation]    The "vrf NAME" words of a show, empty for the
    ...    default instance.
    [Arguments]    ${vrf}
    ${opt} =    Set Variable If    '${vrf}' == ''    ${EMPTY}    vrf ${vrf}${SPACE}
    RETURN    ${opt}

Family Show
    [Documentation]    The show command for a prefix's family: an IPv6
    ...    prefix (a colon in it) takes the IPv6 form.
    [Arguments]    ${prefix}    ${v4}    ${v6}
    ${show} =    Set Variable If    ':' in '${prefix}'    ${v6}    ${v4}
    RETURN    ${show}

BGP Peer State On Core
    [Documentation]    The FSM state of one IPv4 unicast peer from
    ...    "show bgp summary", "none" while the peer is not configured.
    [Arguments]    ${core}    ${peer}    ${vrf}=${EMPTY}
    ${opt} =    Vrf Option    ${vrf}
    ${s} =    Core JSON    ${core}    show bgp ${opt}summary
    ${state} =    Evaluate    $s.get("ipv4Unicast", {}).get("peers", {}).get($peer, {}).get("state", "none")
    RETURN    ${state}

Core BGP Peer Should Be Established
    [Arguments]    ${core}    ${peer}    ${vrf}=${EMPTY}
    ${state} =    BGP Peer State On Core    ${core}    ${peer}    ${vrf}
    Should Be Equal    ${state}    Established    the core's session with ${peer} is ${state}

Wait For Core BGP Peer Established
    [Arguments]    ${core}    ${peer}    ${vrf}=${EMPTY}    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Core BGP Peer Should Be Established    ${core}    ${peer}    ${vrf}

Core BGP Peer Graceful Restart
    [Documentation]    What the core holds of one peer's graceful restart
    ...    (rfc4724) in one family, FRR's key (ipv4Unicast,
    ...    ipv6Unicast), from "show bgp neighbors <peer>": the session
    ...    state; how many sessions have been established, so a read can
    ...    tell a new one from the last; the peer's mode as the core read
    ...    the current session's OPEN, "Restart" when it listed a family
    ...    (section 3); the Forwarding State bit it sent for the family
    ...    (section 3), which FRR clears with the session; and whether
    ...    its End-of-RIB for the family arrived in this session (section
    ...    2).
    [Arguments]    ${core}    ${peer}    ${family}=ipv4Unicast
    ${s} =    Core JSON    ${core}    show bgp neighbors ${peer}
    ${n} =    Evaluate    $s.get($peer, {})
    ${gr} =    Evaluate    $n.get("gracefulRestartInfo", {})
    ${info} =    Evaluate    {"state": $n.get("bgpState", "none"), "established": $n.get("connectionsEstablished", 0), "mode": $gr.get("remoteGrMode", ""), "fbit": bool($gr.get($family, {}).get("fBit")), "eor": bool($gr.get("endOfRibRecv", {}).get($family))}
    RETURN    ${info}

Core Peer Forwarding State Bit Should Be
    [Documentation]    The peer's current session lists the family in its
    ...    graceful restart capability with the Forwarding State bit as
    ...    given (rfc4724 section 3): a member's bgpd that watchfrr
    ...    restarted after the one before it died on its own sets it, one
    ...    its UP started does not (ADR 0038 point 11).
    [Arguments]    ${core}    ${peer}    ${expected}    ${family}=ipv4Unicast
    ${gr} =    Core BGP Peer Graceful Restart    ${core}    ${peer}    ${family}
    Should Be Equal    ${gr}[state]    Established    the core's session with ${peer} is not established: ${gr}
    Should Be Equal    ${gr}[mode]    Restart    ${peer} listed no family in its graceful restart capability: ${gr}
    Should Be Equal    ${gr}[fbit]    ${expected}    ${peer}'s Forwarding State bit for ${family}: ${gr}

OSPF Full Neighbors On Core
    [Documentation]    Neighbors in state Full on the core's OSPF
    ...    process (rfc2328 10.1), from "show ip ospf neighbor".
    [Arguments]    ${core}
    ${s} =    Core JSON    ${core}    show ip ospf neighbor
    ${n} =    Evaluate    sum(1 for entries in $s.get("neighbors", {}).values() for e in entries if str(e.get("nbrState", e.get("converged", ""))).startswith("Full"))
    RETURN    ${n}

OSPF Full Neighbors On Core Should Be
    [Arguments]    ${core}    ${expected}
    ${n} =    OSPF Full Neighbors On Core    ${core}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} OSPF neighbors are Full on the core, want ${expected}

Wait For OSPF Full Neighbors On Core
    [Arguments]    ${core}    ${expected}    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    OSPF Full Neighbors On Core Should Be    ${core}    ${expected}

Core OSPFv3 Neighbors
    [Documentation]    The core's OSPFv3 neighbors from "show ipv6 ospf6
    ...    neighbor" (a list of neighborId, state and interfaceName;
    ...    rfc5340 2.11: neighbors are known by Router ID).
    [Arguments]    ${core}
    ${s} =    Core JSON    ${core}    show ipv6 ospf6 neighbor
    ${neighbors} =    Evaluate    [{"id": n.get("neighborId", ""), "state": n.get("state", ""), "interface": n.get("interfaceName", "")} for n in $s.get("neighbors", [])]
    RETURN    ${neighbors}

OSPFv3 Full Neighbors On Core Should Be
    [Arguments]    ${core}    ${expected}
    ${neighbors} =    Core OSPFv3 Neighbors    ${core}
    ${n} =    Evaluate    sum(1 for n in $neighbors if n["state"] == "Full")
    Should Be Equal As Integers    ${n}    ${expected}    ${n} OSPFv3 neighbors are Full on the core, want ${expected}: ${neighbors}

Wait For OSPFv3 Full Neighbors On Core
    [Arguments]    ${core}    ${expected}    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    OSPFv3 Full Neighbors On Core Should Be    ${core}    ${expected}

Core OSPFv3 Full Neighbor Ids Should Contain
    [Documentation]    A router id among the core's Full OSPFv3
    ...    neighbors: what a member's router-id change is judged by
    ...    (OSPF6-13).
    [Arguments]    ${core}    ${router-id}
    ${neighbors} =    Core OSPFv3 Neighbors    ${core}
    ${ids} =    Evaluate    [n["id"] for n in $neighbors if n["state"] == "Full"]
    Should Contain    ${ids}    ${router-id}    the core's Full OSPFv3 neighbors are ${ids}

Core Link Local Address
    [Documentation]    The core's link-local address on an interface:
    ...    an OSPFv3 route's next hop on the far side of that link
    ...    (rfc5340 2.5, 4.8.2), which containerlab's random MACs make
    ...    unknowable before the lab is up.
    [Arguments]    ${core}    ${ifname}
    ${out} =    Docker Exec Should Succeed    ${core}    ip -6 -o addr show dev ${ifname} scope link
    ${address} =    Evaluate    re.search(r"inet6 (fe80[0-9a-f:]+)/", $out).group(1)    modules=re
    RETURN    ${address}

Core BGP Paths
    [Documentation]    The paths the core's BGP table holds for a
    ...    prefix, each reduced to what the suites judge: the peer it
    ...    came from, its local preference, whether it is the best
    ...    path, its next hop, AS path and communities. A path FRR marks
    ...    removed is not held: it stays in the table, still flagged
    ...    best, only until bgpd's next processing pass reaps it and
    ...    zebra withdraws the route (rfc4724 4.2's stale flush among
    ...    them), so a best-path read must never pass on one (nightly
    ...    47725124756 did, with the core's RIB already empty).
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    ${opt} =    Vrf Option    ${vrf}
    ${show} =    Family Show    ${prefix}    show ip bgp    show bgp ipv6 unicast
    ${t} =    Core JSON    ${core}    ${show} ${opt}${prefix}
    ${paths} =    Evaluate    [{"peer": p.get("peer", {}).get("peerId", ""), "locPrf": p.get("locPrf"), "best": bool(p.get("bestpath", {}).get("overall")), "nexthop": (p.get("nexthops") or [{}])[0].get("ip", ""), "aspath": p.get("aspath", {}).get("string", ""), "community": p.get("community", {}).get("string", ""), "largeCommunity": p.get("largeCommunity", {}).get("string", "")} for p in $t.get("paths", []) if not p.get("removed")]
    RETURN    ${paths}

Core Path Count Should Be
    [Arguments]    ${core}    ${prefix}    ${expected}    ${vrf}=${EMPTY}
    ${paths} =    Core BGP Paths    ${core}    ${prefix}    ${vrf}
    ${n} =    Get Length    ${paths}
    Should Be Equal As Integers    ${n}    ${expected}    the core holds ${n} paths for ${prefix}: ${paths}

Core Best Path
    [Documentation]    The best path for a prefix, or an empty dict when
    ...    the core holds none.
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    ${paths} =    Core BGP Paths    ${core}    ${prefix}    ${vrf}
    ${best} =    Evaluate    next((p for p in $paths if p["best"]), {})
    RETURN    ${best}

Core Best Path Should Be From
    [Arguments]    ${core}    ${prefix}    ${peer}    ${vrf}=${EMPTY}
    ${best} =    Core Best Path    ${core}    ${prefix}    ${vrf}
    Should Be Equal    ${best.get("peer", "")}    ${peer}    the core's best path for ${prefix} is ${best}

Core Path From
    [Documentation]    The path for a prefix learned from one peer; fails
    ...    when the core holds none from it.
    [Arguments]    ${core}    ${prefix}    ${peer}    ${vrf}=${EMPTY}
    ${paths} =    Core BGP Paths    ${core}    ${prefix}    ${vrf}
    # The peer as a literal: a generator's own scope cannot see a
    # Robot variable passed as $peer.
    ${path} =    Evaluate    next((p for p in $paths if p["peer"] == "${peer}"), None)
    Should Not Be Equal    ${path}    ${None}    the core holds no path for ${prefix} from ${peer}: ${paths}
    RETURN    ${path}

Core Should Hold No Path From
    [Documentation]    No path for the prefix came from the peer; the
    ...    core's own or another peer's paths do not count.
    [Arguments]    ${core}    ${prefix}    ${peer}    ${vrf}=${EMPTY}
    ${paths} =    Core BGP Paths    ${core}    ${prefix}    ${vrf}
    ${from} =    Evaluate    [p for p in $paths if p["peer"] == "${peer}"]
    Should Be Empty    ${from}    the core holds a path for ${prefix} from ${peer}: ${from}

Core Path From Should Have Local Preference
    [Arguments]    ${core}    ${prefix}    ${peer}    ${expected}    ${vrf}=${EMPTY}
    ${path} =    Core Path From    ${core}    ${prefix}    ${peer}
    Should Be Equal As Integers    ${path}[locPrf]    ${expected}    ${peer}'s path for ${prefix} carries local preference ${path}[locPrf]

Core Prefix Should Be Absent
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    Core Path Count Should Be    ${core}    ${prefix}    0    ${vrf}

Core Path From Should Be Newer Than
    [Documentation]    The core holds a path for a prefix from a peer
    ...    received at or after an epoch (bgpd's lastUpdate): the peer
    ...    withdrew and announced it again since then, since an
    ...    announcement identical to the one held is never sent.
    ...    Containers share the host's clock, so the epoch is the
    ...    suite's own Get Time.
    [Arguments]    ${core}    ${prefix}    ${peer}    ${epoch}    ${vrf}=${EMPTY}
    ${opt} =    Vrf Option    ${vrf}
    ${show} =    Family Show    ${prefix}    show ip bgp    show bgp ipv6 unicast
    ${t} =    Core JSON    ${core}    ${show} ${opt}${prefix}
    ${at} =    Evaluate    next((p.get("lastUpdate", {}).get("epoch", 0) for p in $t.get("paths", []) if p.get("peer", {}).get("peerId") == "${peer}"), 0)
    Should Be True    ${at} >= ${epoch}    the core's path for ${prefix} from ${peer} was received at ${at}, before ${epoch}

Core Prefix Is Present
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    ${paths} =    Core BGP Paths    ${core}    ${prefix}    ${vrf}
    ${n} =    Get Length    ${paths}
    RETURN    ${n} > 0

Core Route
    [Documentation]    The selected RIB entry for a prefix as the core's
    ...    zebra holds it (protocol, installed, the next hop the kernel
    ...    forwards by), or an empty dict when the RIB has none. An iBGP
    ...    route's first next hop is the recursive one (the member's
    ...    loopback); the forwarding next hop is the entry zebra marks
    ...    as in the FIB.
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    ${opt} =    Vrf Option    ${vrf}
    ${show} =    Family Show    ${prefix}    show ip route    show ipv6 route
    ${t} =    Core JSON    ${core}    ${show} ${opt}${prefix}
    ${route} =    Evaluate    next(({"protocol": r.get("protocol"), "installed": bool(r.get("installed")), "nexthop": (next((n for n in r.get("nexthops", []) if n.get("fib")), None) or next((n for n in r.get("nexthops", []) if not n.get("recursive")), {})).get("ip", ""), "interface": (next((n for n in r.get("nexthops", []) if n.get("fib")), None) or {}).get("interfaceName", "")} for r in $t.get($prefix, []) if r.get("selected")), {})
    RETURN    ${route}

The Core Is Told What Fits The Session
    [Documentation]    A packet of the core's own MTU, 1500 octets, toward
    ...    each address the first session of the plugin has: IPv4 with DF
    ...    set and IPv6 are answered with the size the session takes
    ...    (rfc1191 4, rfc8201 4), and the core's kernel holds that size
    ...    for the destination afterwards. ${plugin} is bng_pppoe or
    ...    bng_l2tp; IPv6 is asked where the session has a prefix.
    [Arguments]    ${core}    ${up}    ${plugin}
    ${out} =    Execute VPP Command    ${up}    show ${plugin} sessions
    ${v4} =    Get Regexp Matches    ${out}    (\\d+\\.\\d+\\.\\d+\\.\\d+) vrf \\d+ mtu (\\d+)    1    2
    Should Not Be Empty    ${v4}    no session with an address on ${up}: ${out}
    ${mtu} =    Set Variable    ${v4}[0][1]
    Should Be True    ${mtu} < 1500    the session takes 1500 octets, so nothing is too large: ${out}
    The Core Learns The Size    ${core}    -4    ${v4}[0][0]    1472    ${mtu}
    ${v6} =    Get Regexp Matches    ${out}    slaac ([0-9a-f:]+)/64    1
    Should Not Be Empty    ${v6}    the session has no IPv6 prefix: ${out}
    The Core Learns The Size    ${core}    -6    ${v6}[0]9    1452    ${mtu}

The Core Learns The Size
    [Arguments]    ${core}    ${family}    ${address}    ${payload}    ${mtu}
    Docker Exec Should Succeed    ${core}    ip ${family} route flush cache
    # nothing need answer: the size is what is asked for
    Docker Exec    ${core}    ping ${family} -c 3 -i 0.3 -W 1 -s ${payload} ${address}
    ${route} =    Docker Exec Should Succeed    ${core}    ip ${family} route get ${address}
    Should Contain    ${route}    mtu ${mtu}    the core was not told that ${address} takes ${mtu} octets: ${route}

Core Route Should Be Via
    [Documentation]    The core's forwarding for a prefix leaves by the
    ...    given next hop with the given protocol and is in the kernel.
    [Arguments]    ${core}    ${prefix}    ${nexthop}    ${protocol}=bgp    ${vrf}=${EMPTY}
    ${route} =    Core Route    ${core}    ${prefix}    ${vrf}
    Should Be Equal    ${route.get("nexthop", "")}    ${nexthop}    the core routes ${prefix} as ${route}
    Should Be Equal    ${route.get("protocol", "")}    ${protocol}    the core routes ${prefix} as ${route}
    Should Be True    ${route.get("installed", False)}    the core's route for ${prefix} is not installed: ${route}

Core Route Should Be Absent
    [Arguments]    ${core}    ${prefix}    ${vrf}=${EMPTY}
    ${route} =    Core Route    ${core}    ${prefix}    ${vrf}
    Should Be Empty    ${route}    the core routes ${prefix} (${route}) in ${vrf}

Core VPN Peer State
    [Documentation]    The FSM state of one VPN peer in a family from
    ...    "show bgp ipv4|ipv6 vpn summary" (ADR 0057 point 1; rfc4659
    ...    3.4 for the ipv6 family), "none" while the peer is not
    ...    configured.
    [Arguments]    ${core}    ${peer}    ${family}=ipv4
    ${s} =    Core JSON    ${core}    show bgp ${family} vpn summary
    ${state} =    Evaluate    $s.get("peers", {}).get($peer, {}).get("state", "none")
    RETURN    ${state}

Core VPN Peer Should Be Established
    [Arguments]    ${core}    ${peer}    ${family}=ipv4
    ${state} =    Core VPN Peer State    ${core}    ${peer}    ${family}
    Should Be Equal    ${state}    Established    the core's ${family} vpn session with ${peer} is ${state}

Wait For Core VPN Peer Established
    [Arguments]    ${core}    ${peer}    ${timeout}=90s    ${family}=ipv4
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Core VPN Peer Should Be Established    ${core}    ${peer}    ${family}

Core LDP Operational Neighbors
    [Documentation]    LDP sessions in state OPERATIONAL on a core
    ...    router (rfc5036 2.5.4), from "show mpls ldp neighbor".
    [Arguments]    ${core}
    ${s} =    Core JSON    ${core}    show mpls ldp neighbor
    ${n} =    Evaluate    sum(1 for e in $s.get("neighbors", []) if e.get("state") == "OPERATIONAL")
    RETURN    ${n}

Core LDP Operational Neighbors Should Be
    [Arguments]    ${core}    ${expected}
    ${n} =    Core LDP Operational Neighbors    ${core}
    Should Be Equal As Integers    ${n}    ${expected}    ${n} LDP neighbors are operational on the core, want ${expected}

Wait For Core LDP Operational Neighbors
    [Arguments]    ${core}    ${expected}    ${timeout}=90s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Core LDP Operational Neighbors Should Be    ${core}    ${expected}

Core VPN Paths
    [Documentation]    The paths the PE's VPN-IPv4 or VPN-IPv6 table
    ...    (the family is the prefix's) holds for a prefix under one
    ...    route distinguisher (rfc4364 4.1; rfc4659 2), each reduced to
    ...    the peer it came from, its local preference, whether it is
    ...    the best path, the label the member assigned (4.3.4; rfc4659
    ...    3.2) and its next hop (rfc4659 3.2.1.2: the IPv4-mapped
    ...    address on an IPv4 session). The VRF's own table shows an
    ...    imported route as local, so the VPN table is where the member
    ...    is read. A path FRR marks removed is skipped, as Core BGP
    ...    Paths does. FRR answers a prefix it does not hold with the
    ...    longest match that covers it (a pool for a session's /32), so
    ...    an entry for another prefix is no path at all.
    [Arguments]    ${core}    ${rd}    ${prefix}
    ${family} =    Set Variable If    ':' in '${prefix}'    ipv6    ipv4
    ${t} =    Core JSON    ${core}    show bgp ${family} vpn rd ${rd} ${prefix}
    ${entry} =    Evaluate    $t.get("${rd}", {})
    ${exact} =    Evaluate    bool($entry.get("prefix")) and ipaddress.ip_network($entry["prefix"]) == ipaddress.ip_network($prefix)    modules=ipaddress
    IF    not ${exact}    RETURN    @{EMPTY}
    ${paths} =    Evaluate    [{"peer": p.get("peer", {}).get("peerId", ""), "locPrf": p.get("locPrf"), "best": bool(p.get("bestpath", {}).get("overall")), "label": p.get("remoteLabel"), "nexthop": (p.get("nexthops") or [{}])[0].get("ip", "")} for p in $entry.get("paths", []) if not p.get("removed")]
    RETURN    ${paths}

Core VPN Path Count Should Be
    [Arguments]    ${core}    ${rd}    ${prefix}    ${expected}
    ${paths} =    Core VPN Paths    ${core}    ${rd}    ${prefix}
    ${n} =    Get Length    ${paths}
    Should Be Equal As Integers    ${n}    ${expected}    the PE holds ${n} VPN paths for ${rd}:${prefix}: ${paths}

Core VPN Best Path Should Be From
    [Documentation]    The best VPN path came from the peer with the
    ...    local preference given and carries a label; returns the path.
    [Arguments]    ${core}    ${rd}    ${prefix}    ${peer}    ${locprf}
    ${paths} =    Core VPN Paths    ${core}    ${rd}    ${prefix}
    ${best} =    Evaluate    next((p for p in $paths if p["best"]), {})
    Should Be Equal    ${best.get("peer", "")}    ${peer}    the PE's best VPN path for ${rd}:${prefix} is ${best}
    Should Be Equal As Integers    ${best}[locPrf]    ${locprf}    the PE's best VPN path carries local preference ${best}[locPrf]
    Should Not Be Equal    ${best}[label]    ${None}    the PE's best VPN path carries no label: ${best}
    RETURN    ${best}

Core Ping Should Answer
    [Documentation]    The core pings an address by its own routes and
    ...    gets an answer.
    [Arguments]    ${core}    ${address}
    ${ping} =    Set Variable If    ':' in '${address}'    ping -6    ping
    Docker Exec Should Succeed    ${core}    ${ping} -c 2 -W 2 ${address}

Core Ping Through Should Answer
    [Documentation]    The core pings an address through one next hop,
    ...    whatever its routes say: a rule and a route in a table of
    ...    the probe's own, both gone when it returns. This is how a
    ...    case reaches the member the routing does not point at (a
    ...    backup member that owns the same address as the active one).
    [Arguments]    ${core}    ${address}    ${via}
    ${ip} =    Set Variable If    ':' in '${address}'    ip -6    ip
    ${ping} =    Set Variable If    ':' in '${address}'    ping -6    ping
    ${probe} =    Catenate    SEPARATOR=;${SPACE}
    ...    ${ip} rule del to ${address} lookup 556 2>/dev/null
    ...    ${ip} rule add to ${address} lookup 556 pref 100
    ...    ${ip} route replace ${address} via ${via} table 556
    ...    ${ping} -c 2 -W 2 ${address}
    ...    rc=$?
    ...    ${ip} rule del to ${address} lookup 556
    ...    ${ip} route flush table 556
    ...    exit $rc
    Docker Exec Should Succeed    ${core}    ${probe}
