# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Settings ***
Documentation       L2TP product observations (design/l2tp.md "The tree"):
...                 the l2tp component's state under
...                 /subscriber-management/l2tp (tunnels, the statistics
...                 counters, drops, dead peers) and the l2tp block of a
...                 subscriber, read over gNMI as an operator would. The
...                 oracle's side of the same tunnel is bngblaster.robot's
...                 (L2TP Tunnels On LNS, L2TP Sessions On LNS) when
...                 bngblaster is the LNS, and the xl2tpd and pppd
...                 keywords at the end of this file when xl2tpd is the
...                 LAC (research/l2tp.md "xl2tpd"): xl2tpd has no
...                 report, so its side is its control pipe, pppd's
...                 interface and the two logs. IPv6 inside an LNS
...                 session (vbng #593) is read the same two ways: the
...                 session's ipv6-lease and the member's session on our
...                 side, and on the LAC's a scripted Router
...                 Solicitation (lib/rs-send.py) and dhcp6c, the DHCPv6
...                 client beside pppd (ADR 0087 point 26).
Library             Collections
Library             OperatingSystem
Library             String
Resource            common.robot
Resource            gnmi.robot
Resource            osvbng.robot

*** Variables ***
${L2TP_ROOT}        /subscriber-management/l2tp
${L2TP_MODULES}     ${CURDIR}/lib/l2tp-modules.sh
# xl2tpd's control pipe (its default path) and where Start xl2tpd sends
# what it prints.
${XL2TPD_CONTROL}   /var/run/xl2tpd/l2tp-control
${XL2TPD_LOG}       /var/log/xl2tpd.log
# The solicitation sender as the topology binds it into a LAC, and
# dhcp6c's files there: the configuration the topology binds, the pid
# file and where Start dhcp6c sends what it prints.
${RS_SEND}          /lib/rs-send.py
${DHCP6C_CONF}      /etc/wide-dhcpv6/dhcp6c.conf
${DHCP6C_PID}       /var/run/dhcp6c.pid
${DHCP6C_LOG}       /var/log/dhcp6c.log

*** Keywords ***
L2TP Tunnels
    [Documentation]    Every tunnel's state container, lowest local
    ...    tunnel id first: the tree lists the list by its key as text,
    ...    and the key is a string. Empty when the component holds none
    ...    (an absent list reads NotFound).
    [Arguments]    ${cp}
    ${tunnels} =    State Container    ${cp}    ${L2TP_ROOT}/tunnels
    ${entries} =    Evaluate    next((v for k, v in $tunnels.items() if k == 'tunnel' or k.endswith(':tunnel')), [])
    ${states} =    Evaluate    sorted((e['state'] for e in $entries), key=lambda s: (int(s.get('local-tunnel-id', 0)), s.get('id', '')))
    RETURN    ${states}

Established L2TP Tunnels
    [Documentation]    The tunnels in ESTABLISHED (rfc2661 7.2.1), to one
    ...    peer address when given. A tunnel in its exchange or kept
    ...    after a StopCCN is not one.
    [Arguments]    ${cp}    ${peer}=${EMPTY}
    ${tunnels} =    L2TP Tunnels    ${cp}
    ${found} =    Evaluate    [t for t in $tunnels if t.get('state') == 'ESTABLISHED' and ('${peer}' == '' or t.get('peer-address') == '${peer}')]
    RETURN    ${found}

L2TP Tunnel To
    [Documentation]    The one established tunnel to the peer address;
    ...    fails on none and on a second (a second tunnel of one key is
    ...    opened only when the first is full, ADR 0076 point 4).
    [Arguments]    ${cp}    ${peer}
    ${found} =    Established L2TP Tunnels    ${cp}    ${peer}
    Length Should Be    ${found}    1    established tunnels to ${peer}: ${found}
    RETURN    ${found}[0]

Wait For L2TP Tunnel To
    [Arguments]    ${cp}    ${peer}    ${timeout}=30s
    ${tunnel} =    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Tunnel To    ${cp}    ${peer}
    RETURN    ${tunnel}

L2TP Tunnel Should Read
    [Documentation]    One leaf of a tunnel's state reads the value; an
    ...    absent leaf reads as empty.
    [Arguments]    ${tunnel}    ${leaf}    ${expected}
    ${value} =    Evaluate    $tunnel.get('${leaf}', '')
    Should Be Equal As Strings    ${value}    ${expected}    tunnel ${tunnel}[id] ${leaf} reads "${value}", want ${expected}

L2TP Tunnel Sessions Should Be
    [Documentation]    The established tunnel to the peer carries the
    ...    number of sessions.
    [Arguments]    ${cp}    ${peer}    ${expected}
    ${tunnel} =    L2TP Tunnel To    ${cp}    ${peer}
    L2TP Tunnel Should Read    ${tunnel}    sessions    ${expected}

Wait For L2TP Tunnel Sessions
    [Arguments]    ${cp}    ${peer}    ${expected}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Tunnel Sessions Should Be    ${cp}    ${peer}    ${expected}

L2TP Tunnel Counter
    [Documentation]    One counter of a tunnel's counters container, 0
    ...    when it never moved (a 64-bit integer arrives as a string).
    [Arguments]    ${tunnel}    ${name}
    ${n} =    Evaluate    int($tunnel.get('counters', {}).get('${name}', 0))
    RETURN    ${n}

L2TP Tunnel Counter To
    [Documentation]    The same counter read now, of the established
    ...    tunnel to the peer.
    [Arguments]    ${cp}    ${peer}    ${name}
    ${tunnel} =    L2TP Tunnel To    ${cp}    ${peer}
    ${n} =    L2TP Tunnel Counter    ${tunnel}    ${name}
    RETURN    ${n}

L2TP Tunnel Counter To Should Reach
    [Arguments]    ${cp}    ${peer}    ${name}    ${floor}
    ${n} =    L2TP Tunnel Counter To    ${cp}    ${peer}    ${name}
    Should Be True    ${n} >= ${floor}    ${name} of the tunnel to ${peer} stands at ${n}, want ${floor}

No Established L2TP Tunnels
    [Documentation]    No tunnel is established, to the peer when given.
    [Arguments]    ${cp}    ${peer}=${EMPTY}
    ${found} =    Established L2TP Tunnels    ${cp}    ${peer}
    Length Should Be    ${found}    0    tunnels still established: ${found}

Wait For No Established L2TP Tunnels
    [Arguments]    ${cp}    ${peer}=${EMPTY}    ${timeout}=45s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    No Established L2TP Tunnels    ${cp}    ${peer}

L2TP Counters
    [Documentation]    The component's statistics counters as integers
    ...    by name; a counter that never moved is absent, so a delta is
    ...    read with L2TP Counter Delta. A standing lab keeps every one
    ...    of them: a case asserts what it moved, never a total.
    [Arguments]    ${cp}
    ${raw} =    Counters Of    ${cp}    ${L2TP_ROOT}/statistics/state/counters
    ${counters} =    Evaluate    {k.split(':')[-1]: int(v) for k, v in $raw.items()}
    RETURN    ${counters}

L2TP Counter Delta
    [Documentation]    How far one counter moved since a snapshot taken
    ...    with L2TP Counters.
    [Arguments]    ${cp}    ${before}    ${name}
    ${now} =    L2TP Counters    ${cp}
    ${delta} =    Evaluate    $now.get('${name}', 0) - $before.get('${name}', 0)
    RETURN    ${delta}

L2TP Counter Delta Should Be
    [Arguments]    ${cp}    ${before}    ${name}    ${expected}
    ${delta} =    L2TP Counter Delta    ${cp}    ${before}    ${name}
    Should Be Equal As Integers    ${delta}    ${expected}    ${name} moved by ${delta}, want ${expected}

L2TP Counter Delta Should Reach
    [Arguments]    ${cp}    ${before}    ${name}    ${floor}
    ${delta} =    L2TP Counter Delta    ${cp}    ${before}    ${name}
    Should Be True    ${delta} >= ${floor}    ${name} moved by ${delta}, want at least ${floor}

L2TP Drops
    [Documentation]    The component's drops list as counts by reason;
    ...    a reason that never counted is absent.
    [Arguments]    ${cp}
    ${drops} =    State Container    ${cp}    ${L2TP_ROOT}/drops
    ${entries} =    Evaluate    next((v for k, v in $drops.items() if k == 'drop' or k.endswith(':drop')), [])
    ${counts} =    Evaluate    {e['reason']: int(e['state'].get('count', 0)) for e in $entries}
    RETURN    ${counts}

L2TP Dead Peers
    [Documentation]    The LNS addresses in their dead time (ADR 0076
    ...    points 6 and 8), each entry's state container, ordered by
    ...    instance and then address, an IPv4 address by its octets as
    ...    numbers and not as the tree's text (10.100.0.9 before
    ...    10.100.0.10), IPv4 before IPv6.
    [Arguments]    ${cp}
    ${dead} =    State Container    ${cp}    ${L2TP_ROOT}/dead-peers
    ${entries} =    Evaluate    next((v for k, v in $dead.items() if k == 'dead-peer' or k.endswith(':dead-peer')), [])
    # Builtins only inside the lambda: a module Evaluate imports is not
    # visible in a nested scope.
    ${states} =    Evaluate    sorted((e['state'] for e in $entries), key=lambda s: (s['network-instance'], ':' in s['address'], s['address'] if ':' in s['address'] else [int(p) for p in s['address'].split('.')]))
    RETURN    ${states}

L2TP Dead Peer
    [Documentation]    The dead peer entry of one address in an
    ...    instance; fails while the address is not in its dead time.
    [Arguments]    ${cp}    ${address}    ${instance}=default
    ${dead} =    L2TP Dead Peers    ${cp}
    ${found} =    Evaluate    [d for d in $dead if d['address'] == '${address}' and d['network-instance'] == '${instance}']
    Length Should Be    ${found}    1    ${address} in ${instance} is not in its dead time: ${dead}
    RETURN    ${found}[0]

L2TP Peer Should Not Be Dead
    [Arguments]    ${cp}    ${address}    ${instance}=default
    ${dead} =    L2TP Dead Peers    ${cp}
    ${found} =    Evaluate    [d for d in $dead if d['address'] == '${address}' and d['network-instance'] == '${instance}']
    Length Should Be    ${found}    0    ${address} in ${instance} is in its dead time: ${found}

Wait For L2TP Peer Not Dead
    [Arguments]    ${cp}    ${address}    ${timeout}=60s    ${instance}=default
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Peer Should Not Be Dead    ${cp}    ${address}    ${instance}

L2TP Subscribers
    [Documentation]    The l2tp block of every subscriber that has one
    ...    (a handed-off session at a LAC, a tunnelled one at an LNS),
    ...    with the subscriber's id beside it under "id", lowest local
    ...    session id first.
    [Arguments]    ${cp}
    ${state} =    State Container    ${cp}    /subscriber-management/subscribers
    ${entries} =    Evaluate    $state.get('subscriber', []) if isinstance($state, dict) else []
    ${blocks} =    Evaluate    [dict(next(v for k, v in e['state'].items() if k == 'l2tp' or k.endswith(':l2tp')), id=e['id']) for e in $entries if any(k == 'l2tp' or k.endswith(':l2tp') for k in e.get('state', {}))]
    ${sorted} =    Evaluate    sorted($blocks, key=lambda b: int(b.get('local-session-id', 0)))
    RETURN    ${sorted}

L2TP Subscribers Should Be
    [Arguments]    ${cp}    ${expected}
    ${blocks} =    L2TP Subscribers    ${cp}
    Length Should Be    ${blocks}    ${expected}    subscribers with an l2tp block: ${blocks}

Wait For L2TP Subscribers
    [Arguments]    ${cp}    ${expected}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    L2TP Subscribers Should Be    ${cp}    ${expected}

L2TP Subscriber By Calling Number
    [Documentation]    The l2tp block of the subscriber whose Calling
    ...    Number is the value, compared without case (a MAC under
    ...    calling-number-format "$mac-address$").
    [Arguments]    ${cp}    ${calling}
    ${blocks} =    L2TP Subscribers    ${cp}
    ${found} =    Evaluate    [b for b in $blocks if b.get('calling-number', '').lower() == '${calling}'.lower()]
    Length Should Be    ${found}    1    subscribers calling from ${calling}: ${blocks}
    RETURN    ${found}[0]

L2TP Subscriber Should Read
    [Arguments]    ${block}    ${leaf}    ${expected}
    ${value} =    Evaluate    $block.get('${leaf}', '')
    Should Be Equal As Strings    ${value}    ${expected}    subscriber ${block}[id] l2tp ${leaf} reads "${value}", want ${expected}

L2TP Subscribers Of Tunnel
    [Documentation]    The l2tp blocks of the subscribers on one tunnel,
    ...    by the tunnel's id in the tree, lowest local session id
    ...    first. The selector for a peer that sends no Calling Number
    ...    (xl2tpd's ICRQ carries none): a session is then known by its
    ...    tunnel and its session ids.
    [Arguments]    ${cp}    ${tunnel_id}
    ${blocks} =    L2TP Subscribers    ${cp}
    ${found} =    Evaluate    [b for b in $blocks if b.get('tunnel', '') == '${tunnel_id}']
    RETURN    ${found}

L2TP Subscriber Of Tunnel
    [Documentation]    The l2tp block of the one subscriber on the
    ...    tunnel; fails on none and on a second.
    [Arguments]    ${cp}    ${tunnel_id}
    ${found} =    L2TP Subscribers Of Tunnel    ${cp}    ${tunnel_id}
    Length Should Be    ${found}    1    subscribers on tunnel ${tunnel_id}: ${found}
    RETURN    ${found}[0]

Live L2TP Tunnels From
    [Documentation]    The tunnels with the peer address that are not
    ...    IDLE: in their exchange (WAIT_CTL_REPLY, WAIT_CTL_CONN) or
    ...    ESTABLISHED. A tunnel kept for its retention after a StopCCN
    ...    reads IDLE and is not one.
    [Arguments]    ${cp}    ${peer}
    ${tunnels} =    L2TP Tunnels    ${cp}
    ${found} =    Evaluate    [t for t in $tunnels if t.get('peer-address') == '${peer}' and t.get('state') != 'IDLE']
    RETURN    ${found}

No Live L2TP Tunnels From
    [Arguments]    ${cp}    ${peer}
    ${found} =    Live L2TP Tunnels From    ${cp}    ${peer}
    Length Should Be    ${found}    0    tunnels from ${peer} still live: ${found}

Wait For No Live L2TP Tunnels From
    [Arguments]    ${cp}    ${peer}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    No Live L2TP Tunnels From    ${cp}    ${peer}

Clear L2TP Tunnel
    [Documentation]    The operator's clear of one tunnel by its id in
    ...    the tree (the action /subscriber-management/l2tp/tunnels/
    ...    tunnel[id]/clear): the component sends a StopCCN and ends
    ...    every session of the tunnel. Returns the action's output,
    ...    whose sessions-ended is how many the tunnel held.
    [Arguments]    ${cp}    ${tunnel_id}
    ${output} =    Invoke Action    ${cp}    ${L2TP_ROOT}/tunnels/tunnel[id=${tunnel_id}]/clear
    RETURN    ${output}

Load L2TP Kernel Modules
    [Documentation]    Loads l2tp_core, l2tp_netlink and l2tp_ppp on the
    ...    lab host (lib/l2tp-modules.sh; containerlab nodes share the
    ...    host's kernel), which the kernel data path of xl2tpd needs.
    ...    Idempotent, and never a failure: a suite's setup calls it,
    ...    and a host that cannot load them still runs the cases on the
    ...    userspace path. Returns the script's rc and what it printed.
    ${rc}    ${out} =    Run And Return Rc And Output    bash ${L2TP_MODULES}
    Log    l2tp kernel modules: rc ${rc}: ${out}    console=yes
    RETURN    ${rc}    ${out}

L2TP Kernel Modules Should Be Loaded
    [Documentation]    Fails by name on a host without the modules of
    ...    the kernel data path (design/l2tp.md, "Open until the
    ...    implementation issues"): the case that needs them calls
    ...    this first.
    ${rc}    ${out} =    Load L2TP Kernel Modules
    Should Be Equal As Integers    ${rc}    0    this host cannot load l2tp_core, l2tp_netlink and l2tp_ppp, which xl2tpd's kernel data path needs: ${out}

xl2tpd Is Running
    [Arguments]    ${lac}
    ${rc}    ${out} =    Docker Exec    ${lac}    pidof xl2tpd
    RETURN    ${{ $rc == 0 }}

xl2tpd Should Be Gone
    [Arguments]    ${lac}
    ${running} =    xl2tpd Is Running    ${lac}
    Should Not Be True    ${running}    xl2tpd is still running in ${lac}

xl2tpd Control Pipe Should Exist
    [Arguments]    ${lac}
    Docker Exec Should Succeed    ${lac}    test -p ${XL2TPD_CONTROL}

Start xl2tpd
    [Documentation]    xl2tpd in a LAC node, in the foreground of a
    ...    detached exec with what it prints appended to
    ...    ${XL2TPD_LOG}; left alone when it already runs. It reads
    ...    /etc/xl2tpd/xl2tpd.conf and l2tp-secrets, which the topology
    ...    binds, and picks its data path here, at start (the kernel's
    ...    pppol2tp unless the configuration says `force userspace` or
    ...    the host has no l2tp_ppp). No section dials by itself: a
    ...    call is LAC Places A Call's.
    [Arguments]    ${lac}
    ${running} =    xl2tpd Is Running    ${lac}
    IF    ${running}    RETURN
    Docker Exec Should Succeed    ${lac}    mkdir -p /var/run/xl2tpd && rm -f /var/run/xl2tpd.pid ${XL2TPD_CONTROL}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${lac} sh -c "exec xl2tpd -D -c /etc/xl2tpd/xl2tpd.conf -s /etc/xl2tpd/l2tp-secrets -p /var/run/xl2tpd.pid -C ${XL2TPD_CONTROL} >> ${XL2TPD_LOG} 2>&1"
    Should Be Equal As Integers    ${rc}    0    xl2tpd did not start in ${lac}: ${out}
    Wait Until Keyword Succeeds    10s    0.5s    xl2tpd Control Pipe Should Exist    ${lac}

Stop xl2tpd
    [Documentation]    SIGTERM, then SIGKILL for any pppd it left (one
    ...    stopped by a case cannot act on a SIGTERM). xl2tpd 1.3.18
    ...    exits on the signal without a word to its peer: no StopCCN
    ...    and no CDN leaves it, so the far end learns of the loss by
    ...    its own means (an LNS's LCP echo, its Hello). A disconnect
    ...    the peer is told of is LAC Disconnects'. One that is not
    ...    running is not an error.
    [Arguments]    ${lac}
    Docker Exec    ${lac}    pkill -TERM -x xl2tpd
    Wait Until Keyword Succeeds    15s    0.5s    xl2tpd Should Be Gone    ${lac}
    Docker Exec    ${lac}    pkill -KILL -x pppd

xl2tpd Log
    [Arguments]    ${lac}
    ${rc}    ${out} =    Docker Exec    ${lac}    cat ${XL2TPD_LOG}
    RETURN    ${out}

Write To xl2tpd
    [Documentation]    One command line into xl2tpd's control pipe, the
    ...    form xl2tpd-control itself writes and v0's suite used ("c
    ...    <section>", "d <section>"). Bounded: a pipe nothing reads
    ...    would hold the writer for ever.
    [Arguments]    ${lac}    ${line}
    Docker Exec Should Succeed    ${lac}    timeout 5 sh -c "echo ${line} > ${XL2TPD_CONTROL}"

LAC Places A Call
    [Documentation]    Connects one `[lac <section>]` of the node's
    ...    xl2tpd.conf: xl2tpd opens the section's tunnel when it has
    ...    none and places one call on it, for which it starts a pppd
    ...    with the section's options file. A section holds one call
    ...    and a tunnel of its own, and xl2tpd 1.3.18 has no other way
    ...    to place one: "c <tunnel number>" ends it in a segmentation
    ...    fault as the call is established. The section's pppd log is
    ...    emptied first (its options file names the section as its
    ...    linkname and /var/log/pppd-<section>.log as its logfile), so
    ...    what a case reads there is this call's.
    [Arguments]    ${lac}    ${section}
    Docker Exec Should Succeed    ${lac}    : > /var/log/pppd-${section}.log
    Write To xl2tpd    ${lac}    c ${section}

LAC Disconnects
    [Documentation]    Disconnects a section: xl2tpd closes the
    ...    section's tunnel with a StopCCN, and its calls with it.
    [Arguments]    ${lac}    ${section}
    Write To xl2tpd    ${lac}    d ${section}

pppd PID
    [Documentation]    The pid of the pppd xl2tpd started for a call, by
    ...    the linkname of its options file (pppd writes
    ...    /var/run/ppp-<linkname>.pid, the pid on its first line);
    ...    fails when there is none or the process is gone.
    [Arguments]    ${lac}    ${link}
    ${pid} =    Docker Exec Should Succeed    ${lac}    head -n 1 /var/run/ppp-${link}.pid
    Docker Exec Should Succeed    ${lac}    kill -0 ${pid}
    RETURN    ${pid}

pppd Should Be Gone
    [Documentation]    No pppd runs for the linkname: its pid file is
    ...    gone or names a process that is.
    [Arguments]    ${lac}    ${link}
    ${alive} =    Run Keyword And Return Status    pppd PID    ${lac}    ${link}
    Should Not Be True    ${alive}    the pppd of ${link} still runs in ${lac}

Wait For pppd Gone
    [Arguments]    ${lac}    ${link}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    pppd Should Be Gone    ${lac}    ${link}

Signal pppd
    [Documentation]    One signal to a call's pppd: TERM is its own
    ...    close (a Terminate-Request to the LNS), KILL its death with
    ...    no word to the LNS (xl2tpd then clears the call), STOP and
    ...    CONT hold and release it while xl2tpd and the tunnel's
    ...    control channel carry on.
    [Arguments]    ${lac}    ${link}    ${signal}
    ${pid} =    pppd PID    ${lac}    ${link}
    Docker Exec Should Succeed    ${lac}    kill -${signal} ${pid}

pppd Command Line
    [Documentation]    The arguments xl2tpd started a call's pppd with:
    ...    on the kernel data path they carry "plugin pppol2tp.so
    ...    pppol2tp <fd>", on the userspace path a pty.
    [Arguments]    ${lac}    ${link}
    ${pid} =    pppd PID    ${lac}    ${link}
    ${out} =    Docker Exec Should Succeed    ${lac}    tr "\\0" " " < /proc/${pid}/cmdline
    RETURN    ${out}

pppd Log
    [Arguments]    ${lac}    ${link}
    ${rc}    ${out} =    Docker Exec    ${lac}    cat /var/log/pppd-${link}.log
    RETURN    ${out}

pppd Log Should Contain
    [Arguments]    ${lac}    ${link}    ${text}
    ${log} =    pppd Log    ${lac}    ${link}
    Should Contain    ${log}    ${text}    the pppd of ${link} in ${lac} never logged it: ${log}

Wait For pppd Log
    [Arguments]    ${lac}    ${link}    ${text}    ${timeout}=30s
    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    pppd Log Should Contain    ${lac}    ${link}    ${text}

pppd IPv4 Addresses
    [Documentation]    The local and the peer IPv4 address of a pppd
    ...    interface as iproute2 prints a point-to-point one ("inet
    ...    <local> peer <peer>/32"): what IPCP agreed. Fails while the
    ...    interface has none.
    [Arguments]    ${lac}    ${ifname}
    ${out} =    Docker Exec Should Succeed    ${lac}    ip -4 -o addr show dev ${ifname}
    ${m} =    Get Regexp Matches    ${out}    inet (\\S+) peer ([0-9.]+)    1    2
    Should Not Be Empty    ${m}    no IPv4 on ${ifname} in ${lac}: ${out}
    RETURN    ${m}[0][0]    ${m}[0][1]

pppd IPv6 Addresses
    [Documentation]    The IPv6 addresses of a pppd interface in one
    ...    scope, link (the IPv6CP interface identifier under fe80::)
    ...    or global (what the kernel made from a Router
    ...    Advertisement's prefix); empty when there is none.
    [Arguments]    ${lac}    ${ifname}    ${scope}
    ${rc}    ${out} =    Docker Exec    ${lac}    ip -6 -o addr show dev ${ifname} scope ${scope}
    ${addresses} =    Get Regexp Matches    ${out}    inet6 ([0-9a-f:]+)    1
    RETURN    ${addresses}

LAC Sends Router Solicitations
    [Documentation]    lib/rs-send.py in a LAC node, on a pppd
    ...    interface: Router Solicitations (rfc4861 4.1, hop limit 255,
    ...    from the interface's link-local unless the options say
    ...    --unspecified), one unless they say --count and --rate, sent
    ...    at once or, with --after-ra, that long after the last Router
    ...    Advertisement seen. Returns its report: sent, sent_at and
    ...    ended_at (the host's clock), quiet_for (the seconds since
    ...    that last advertisement), before (the advertisement waited
    ...    for) and ras, every advertisement until --listen seconds
    ...    after the first solicitation, each with after (its arrival,
    ...    seconds from that solicitation), src, dst, hop_limit,
    ...    managed, other, router_lifetime, prefixes, rdnss, mtu and
    ...    source_link_layer. Fails when the sender could not send.
    [Arguments]    ${lac}    ${options}=${EMPTY}    ${ifname}=ppp0
    ${out} =    Docker Exec Should Succeed    ${lac}    python3 ${RS_SEND} --iface ${ifname} ${options}
    Log    ${out}
    ${report} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${report}[error]    ${None}    the solicitation was not sent from ${ifname} in ${lac}: ${report}[error]
    RETURN    ${report}

Start LAC Solicitations
    [Documentation]    The same sender detached, its report written to
    ...    a file in the node when it ends: for a flood that runs while
    ...    a case does something else. LAC Solicitations Report waits
    ...    for it.
    [Arguments]    ${lac}    ${file}    ${options}=${EMPTY}    ${ifname}=ppp0
    Docker Exec Should Succeed    ${lac}    rm -f ${file}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${lac} sh -c "python3 ${RS_SEND} --iface ${ifname} ${options} > ${file}"
    Should Be Equal As Integers    ${rc}    0    the sender did not start in ${lac}: ${out}

LAC Solicitations Report
    [Arguments]    ${lac}    ${file}    ${timeout}=30s
    ${out} =    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Docker Exec Should Succeed    ${lac}    test -s ${file} && cat ${file}
    Log    ${out}
    ${report} =    Evaluate    json.loads($out)    modules=json
    Should Be Equal    ${report}[error]    ${None}    the solicitations were not sent in ${lac}: ${report}[error]
    RETURN    ${report}

LAC Should Have Heard An Advertisement
    [Documentation]    The node's kernel took a Router Advertisement on
    ...    the pppd interface: it holds a default route through it,
    ...    which nothing else in a LAC node makes. The kernel solicits
    ...    only until then (rfc4861 6.3.7), so after this every Router
    ...    Solicitation out of the interface is one a case sent.
    [Arguments]    ${lac}    ${ifname}=ppp0
    ${routes} =    Docker Exec Should Succeed    ${lac}    ip -6 route show default dev ${ifname}
    Should Contain    ${routes}    default    no IPv6 default route through ${ifname} in ${lac} yet

dhcp6c Is Running
    [Arguments]    ${lac}
    ${rc}    ${out} =    Docker Exec    ${lac}    pidof dhcp6c
    RETURN    ${{ $rc == 0 }}

dhcp6c Should Be Gone
    [Arguments]    ${lac}
    ${running} =    dhcp6c Is Running    ${lac}
    Should Not Be True    ${running}    dhcp6c is still running in ${lac}

Start dhcp6c
    [Documentation]    wide-dhcpv6's client on a pppd interface of a
    ...    LAC node, in the foreground of a detached exec with its
    ...    debug output (-D) in ${DHCP6C_LOG}, emptied first so what a
    ...    case reads there is this run's. One that still runs (on an
    ...    interface that may be gone) is killed first, with no Release.
    ...    It reads ${DHCP6C_CONF}: an IA_NA and an IA_PD on ppp0 with
    ...    no prefix-interface. It keeps its DUID in the node across
    ...    runs (/var/lib/dhcpv6/dhcp6c_duid), so a second run is the
    ...    same client. It speaks DHCPv6 only: the address of the IA_NA
    ...    goes onto the interface, the Router Solicitation, SLAAC and
    ...    the default route stay the kernel's.
    [Arguments]    ${lac}    ${ifname}=ppp0
    Kill dhcp6c    ${lac}
    Docker Exec Should Succeed    ${lac}    : > ${DHCP6C_LOG}
    ${rc}    ${out} =    Run And Return Rc And Output
    ...    docker exec -d ${lac} sh -c "exec dhcp6c -f -D -c ${DHCP6C_CONF} -p ${DHCP6C_PID} ${ifname} >> ${DHCP6C_LOG} 2>&1"
    Should Be Equal As Integers    ${rc}    0    dhcp6c did not start in ${lac}: ${out}

Stop dhcp6c
    [Documentation]    SIGTERM: dhcp6c sends a Release for what it
    ...    holds, waits for the Reply and exits. Returns once it is
    ...    gone.
    [Arguments]    ${lac}    ${timeout}=20s
    Docker Exec    ${lac}    pkill -TERM -x dhcp6c
    Wait Until Keyword Succeeds    ${timeout}    0.5s    dhcp6c Should Be Gone    ${lac}

Kill dhcp6c
    [Documentation]    SIGKILL: no Release leaves it, so the LNS still
    ...    holds the binding. One that is not running is not an error.
    [Arguments]    ${lac}
    Docker Exec    ${lac}    pkill -KILL -x dhcp6c
    Wait Until Keyword Succeeds    10s    0.5s    dhcp6c Should Be Gone    ${lac}

dhcp6c Log
    [Arguments]    ${lac}
    ${rc}    ${out} =    Docker Exec    ${lac}    cat ${DHCP6C_LOG}
    RETURN    ${out}

dhcp6c Messages Sent
    [Documentation]    How many messages of one type (solicit, request,
    ...    renew, rebind, release) this run of dhcp6c has sent, from
    ...    its debug log ("send <type> to <address>").
    [Arguments]    ${lac}    ${type}
    ${log} =    dhcp6c Log    ${lac}
    ${sent} =    Get Regexp Matches    ${log}    (?i)\\bsend ${type} to
    ${n} =    Get Length    ${sent}
    RETURN    ${n}

dhcp6c Should Have Sent More Than
    [Arguments]    ${lac}    ${type}    ${previous}
    ${n} =    dhcp6c Messages Sent    ${lac}    ${type}
    Should Be True    ${n} > ${previous}    dhcp6c in ${lac} has sent ${n} ${type} message(s), want more than ${previous}

dhcp6c Address
    [Documentation]    The address dhcp6c put on the interface from its
    ...    IA_NA: the global one inside the pool's prefix (given as the
    ...    text an address of it starts with). Fails while there is
    ...    none.
    [Arguments]    ${lac}    ${pool}    ${ifname}=ppp0
    ${addresses} =    pppd IPv6 Addresses    ${lac}    ${ifname}    global
    ${inside} =    Evaluate    [a for a in $addresses if a.startswith('${pool}')]
    Should Not Be Empty    ${inside}    ${ifname} in ${lac} holds no address of ${pool} (it holds ${addresses})
    RETURN    ${inside}[0]

dhcp6c Delegated Prefix
    [Documentation]    The prefix this run of dhcp6c was delegated, with
    ...    its length, from its debug log (the last "create a prefix
    ...    <prefix>/<length>"): with no prefix-interface it shows
    ...    nowhere else in the node. Fails while there is none.
    [Arguments]    ${lac}
    ${log} =    dhcp6c Log    ${lac}
    ${created} =    Get Regexp Matches    ${log}    create a prefix ([0-9a-f:]+/\\d+)    1
    Should Not Be Empty    ${created}    dhcp6c in ${lac} was delegated no prefix: ${log}
    RETURN    ${created}[-1]

Wait For dhcp6c Bound
    [Documentation]    Waits until dhcp6c holds both: the IA_NA address
    ...    on the interface and the delegated prefix. Returns them.
    [Arguments]    ${lac}    ${pool}    ${ifname}=ppp0    ${timeout}=30s
    ${address} =    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    dhcp6c Address    ${lac}    ${pool}    ${ifname}
    ${prefix} =    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    dhcp6c Delegated Prefix    ${lac}
    RETURN    ${address}    ${prefix}

L2TP Subscriber IPv6 Lease
    [Documentation]    The ipv6-lease block of a subscriber's state
    ...    (osvbng-ipam's augment): ia-na and ia-pd, each with address,
    ...    pool, iaid, duid, status and its instants. An empty
    ...    dictionary for a session with no DHCPv6 binding, whose SLAAC
    ...    prefix is not a lease.
    [Arguments]    ${cp}    ${id}
    ${state} =    Subscriber State    ${cp}    ${id}
    ${lease} =    Evaluate    next((v for k, v in $state.items() if k == 'ipv6-lease' or k.endswith(':ipv6-lease')), {})
    RETURN    ${lease}

L2TP Session IPv6 In VPP
    [Documentation]    The IPv6 addressing of one session as bng_l2tp
    ...    prints it ("ipv6 [slaac <prefix>/64] [pd <prefix>/<len>]
    ...    [<address>]"): slaac, pd and address, each empty when the
    ...    session has none, all three when the line is absent.
    [Arguments]    ${up}    ${local_id}    ${peer_id}
    ${block} =    L2TP Session Show Block    ${up}    ${local_id}    ${peer_id}
    ${m} =    Get Regexp Matches    ${block}    (?m)^\\s+ipv6(?: slaac (\\S+))?(?: pd (\\S+))?(?: ([0-9a-f:]+))?\\s*$    1    2    3
    IF    not $m    RETURN    ${{ {'slaac': '', 'pd': '', 'address': ''} }}
    ${ipv6} =    Evaluate    {'slaac': $m[0][0] or '', 'pd': $m[0][1] or '', 'address': $m[0][2] or ''}
    RETURN    ${ipv6}
