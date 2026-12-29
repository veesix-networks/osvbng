# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
The ICMP, hairpin, fragment and portless behaviour of CGNAT (ADR 0062
issue 2, vbng #456; design/cgnat.md's second section, "The lab"; v0
suite 54's intent plus hairpinning, EIF and ADF, never its text): one
UP, two pppd subscribers behind it on 1:1 PPPoE circuits and a Linux
host on the core side with two addresses, all real stacks (lib/udp-
tool.py for the datagrams a test needs to shape). The pool cgn-1 is a
/29 less one address, blocks of 256, one block per subscriber,
endpoint-independent filtering until a commit switches it to
address-dependent. The second subscriber's MRU is 1300 and the UP's
core interface MTU 1400 (sub1's MRU is 1492), so each direction has a
hop smaller than what the other side sends.

The cases follow design/cgnat.md's list: both subscribers online and
translated with the Echo identifier mapped into the block; traceroute
with the UP as the first hop (the TTL 1 probe passed untranslated,
rfc5508 7.2) and the host as the second (its Port Unreachable about
the translated probe reverted, rfc5508 4.2.1); a TTL-limited ping; a
subscriber-originated Port Unreachable quoting the outside identity on
the core side (rfc5508 4.2.2); Fragmentation Needed from the UP's core
rewrite reaching the subscriber through out2in's error path;
Fragmentation Needed from the encap reaching the host with the inner
destination restored to the outside endpoint (rfc5508 7.1.1, the origin
record) and the same datagram fragmented when DF is clear; a
hairpinned UDP flow carrying the sender's outside address and port
(rfc4787 REQ-9); an inbound packet to an open mapping admitted under
EIF from an address the subscriber never talked to and refused under
ADF; a GRE packet refused with ICMP Protocol Unreachable and the
counters; a datagram above every MTU fragmented by the sender and
echoed back in fragments (rfc4787 REQ-14); the pool's and the
subscriber's counters in the CP's state.

*** Settings ***
Library             OperatingSystem
Library             String
Library             Process
Library             Collections
Resource            ../common.robot
Resource            ../osvbng.robot

Suite Setup         Deploy ICMP Lab
Suite Teardown      Destroy ICMP Lab

*** Variables ***
${lab-name}         osvbng-cgnat-icmp
${lab-file}         ${CURDIR}/40-cgnat-icmp.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${sub1}             clab-${lab-name}-sub1
${sub2}             clab-${lab-name}-sub2
${internet}         clab-${lab-name}-internet
${bridge}           osvbng-acc-icmp
${cover-nodes}      cp up1
${gateway}          10.1.1.1
${host}             10.100.0.2
${host-other}       10.100.0.3
${outside}          100.64.0.0/29
${core-mtu}         1400
${sub2-mru}         1300
${UDP_TOOL}         /lib/udp-tool.py

*** Test Cases ***
# --- Bootstrap ---

The UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration With A Nat Pool Commits Over gNMI
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json

The Circuits Converge
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait Until Keyword Succeeds    30s    2s    Pool Should Be In VPP    ${up1}    1    ${outside}    256

Both Subscribers Come Online Translated
    [Documentation]    TR-459.2 4.1.2 (the PPPoE call flow with the
    ...    block at IPCP), rfc5508 3.1 REQ-1: both pppd sessions get an
    ...    address and a mapping each on the UP; a ping from each to the
    ...    host comes back, and the capture on the core side shows the
    ...    Echo Request from the subscriber's outside address with an
    ...    identifier inside its block (the identifier is the ICMP
    ...    "port" of the mapping, CGN-59), never the private address.
    Wait Until Keyword Succeeds    90s    3s    pppd Has An Address    ${sub1}
    Wait Until Keyword Succeeds    90s    3s    pppd Has An Address    ${sub2}
    Wait For PPPoE Sessions In VPP    ${up1}    2
    Wait For CGNAT Mappings In VPP    ${up1}    2
    ${ip1} =    pppd Address    ${sub1}
    ${ip2} =    pppd Address    ${sub2}
    Set Suite Variable    ${SUB1_IP}    ${ip1}
    Set Suite Variable    ${SUB2_IP}    ${ip2}
    ${b1} =    CGNAT Mapping Blocks    ${up1}    ${ip1}
    ${b2} =    CGNAT Mapping Blocks    ${up1}    ${ip2}
    Length Should Be    ${b1}    1    ${b1}
    Length Should Be    ${b2}    1    ${b2}
    Set Suite Variable    ${SUB1_BLOCK}    ${b1}[0]
    Set Suite Variable    ${SUB2_BLOCK}    ${b2}[0]
    Log    sub1 ${ip1} translates to ${b1}, sub2 ${ip2} to ${b2}    console=yes
    ${capture}    ${file} =    Start Host Capture    echo    icmp[icmptype] = icmp-echo
    Subscriber Can Ping    ${sub1}    ${host}
    Subscriber Can Ping    ${sub2}    ${host}
    ${frames} =    Stop Host Capture    ${capture}    ${file}
    Should Not Contain    ${frames}    ${ip1} >    sub1's echo arrived untranslated: ${frames}
    Should Not Contain    ${frames}    ${ip2} >    sub2's echo arrived untranslated: ${frames}
    ${ids} =    Get Regexp Matches    ${frames}    IP ${SUB1_BLOCK}[0] > ${host}: ICMP echo request, id (\\d+)    1
    Should Not Be Empty    ${ids}    no echo from sub1's outside address ${SUB1_BLOCK}[0]: ${frames}
    Port Should Be In A Block    ${b1}    ${SUB1_BLOCK}[0]    ${ids}[0]
    ${sessions} =    CGNAT Sessions For    ${up1}    ${ip1}
    ${icmp} =    Evaluate    [s for s in $sessions if s['proto'] == 'icmp']
    Should Not Be Empty    ${icmp}    no icmp session for sub1: ${sessions}

# --- The errors the UP and the host generate ---

Traceroute Sees The UP As The First Hop And The Host As The Second
    [Documentation]    CGN-58, CGN-61, CGN-66 (rfc5508 7.2, 4.2.1
    ...    REQ-4; design/cgnat.md reading 3): the TTL 1 probe is passed
    ...    untranslated and expires at the core rewrite, whose Time
    ...    Exceeded quotes the probe as sent and reaches the subscriber
    ...    in the inside table, so hop 1 is the gateway and no session
    ...    exists for that probe; the TTL 2 probe is translated and the
    ...    host's Port Unreachable about it comes back through out2in's
    ...    error path reverted, so hop 2 is the host (v0 defect 6 had
    ...    no first hop).
    ${before} =    CGNAT Sessions For    ${up1}    ${SUB1_IP}
    ${out} =    Docker Exec Should Succeed    ${sub1}    traceroute -n -q 1 -w 3 -m 3 -p 33434 ${host}
    Log    ${out}    console=yes
    Should Match Regexp    ${out}    (?m)^\\s*1\\s+${gateway}\\s    hop 1 is not the UP: ${out}
    Should Match Regexp    ${out}    (?m)^\\s*2\\s+${host}\\s    hop 2 is not the host: ${out}
    ${sessions} =    CGNAT Sessions For    ${up1}    ${SUB1_IP}
    ${ttl1} =    Evaluate    [s for s in $sessions if s['remote-port'] == 33434]
    Should Be Empty    ${ttl1}    the TTL 1 probe made a translation session: ${ttl1}
    ${ttl2} =    Evaluate    [s for s in $sessions if s['remote-port'] == 33435]
    Should Not Be Empty    ${ttl2}    the TTL 2 probe made no session: ${sessions}

A TTL-Limited Ping Reports Time Exceeded From The UP
    [Documentation]    rfc5508 7.2 with an Echo Request as the probe:
    ...    the subscriber sees the UP's Time Exceeded for a TTL of 1.
    ${rc}    ${out} =    Docker Exec    ${sub1}    ping -c 1 -t 1 -W 3 ${host}
    Log    ${out}
    Should Contain    ${out}    Time to live exceeded    ${out}
    Should Contain    ${out}    From ${gateway}    the Time Exceeded came from elsewhere: ${out}

A Subscriber-Originated Port Unreachable Quotes The Outside Identity
    [Documentation]    CGN-62, CGN-63 (rfc5508 4.2.2 REQ-5, 4.3 REQ-6):
    ...    the subscriber opens a flow from port 40000 and the host
    ...    sends a datagram back to the mapping's outside port, which
    ...    nothing listens on; the subscriber's Port Unreachable arrives
    ...    on the core side from the outside address and quotes the
    ...    outside endpoint (the inner destination reverted), and the
    ...    flow's session is neither refreshed nor deleted by it.
    Send UDP    ${sub1}    ${host}    9    sport=40000
    ${outside}    ${port} =    Wait For Session Port    ${up1}    ${SUB1_IP}    udp    40000
    Set Suite Variable    ${SUB1_OUTSIDE}    ${outside}
    Set Suite Variable    ${SUB1_PORT_40000}    ${port}
    ${idle} =    Session Idle    ${up1}    ${SUB1_IP}    udp    40000
    ${translated} =    CGNAT Pool Field    ${up1}    1    icmp-errors-translated
    ${capture}    ${file} =    Start Host Capture    unreachable    icmp[icmptype] = icmp-unreach
    Send UDP    ${internet}    ${outside}    ${port}    sport=9
    ${frames} =    Stop Host Capture    ${capture}    ${file}
    Should Contain    ${frames}    IP ${outside} > ${host}: ICMP ${outside} udp port ${port} unreachable    the error did not quote the outside identity: ${frames}
    Should Not Contain    ${frames}    ${SUB1_IP}    the private address leaked in the error: ${frames}
    CGNAT Pool Field Exceeds    ${up1}    1    icmp-errors-translated    ${translated}
    ${idle2} =    Session Idle    ${up1}    ${SUB1_IP}    udp    40000
    Should Be True    ${idle2} >= ${idle}    the error refreshed the session (idle ${idle} then ${idle2})

Fragmentation Needed Reaches The Subscriber Through The NAT
    [Documentation]    CGN-52, CGN-58, CGN-61 (rfc4787 REQ-13, rfc5382
    ...    REQ-9, rfc5508 7.1.2): a DF ping larger than the core link's
    ...    MTU is translated and refused by the UP's core rewrite, whose
    ...    Fragmentation Needed is addressed to the outside address and
    ...    comes back through out2in's error path to the subscriber with
    ...    the next hop MTU.
    ${rc}    ${out} =    Docker Exec    ${sub1}    ping -c 1 -M do -s 1400 -W 3 ${host}
    Log    ${out}
    Should Contain    ${out}    Frag needed and DF set (mtu = ${core-mtu})    ${out}
    Should Contain    ${out}    From ${gateway}    the Fragmentation Needed came from elsewhere: ${out}

Fragmentation Needed Reaches The Host Quoting The Outside Identity
    [Documentation]    CGN-52 (rfc5508 7.1.1; design/cgnat.md reading 5,
    ...    the origin record): the host sends a 1350 byte DF datagram to
    ...    sub2's open mapping; it fits the core link and not sub2's
    ...    1300 MRU, so the PPPoE encap answers Fragmentation Needed with
    ...    the inner destination restored to the outside endpoint the
    ...    host sent to, which is what the host's stack can match (the
    ...    first build would have quoted the private address). The same
    ...    datagram with DF clear is fragmented by the encap and arrives
    ...    whole at sub2 (rfc1812 4.2.2.7, bng_pppoe 1.9).
    Send UDP    ${sub2}    ${host}    9    sport=40001
    ${outside}    ${port} =    Wait For Session Port    ${up1}    ${SUB2_IP}    udp    40001
    ${capture}    ${file} =    Start Host Capture    toobig    icmp[icmptype] = icmp-unreach
    Send UDP    ${internet}    ${outside}    ${port}    sport=9    size=1350    df=${True}
    ${frames} =    Stop Host Capture    ${capture}    ${file}
    Should Contain    ${frames}    ICMP ${outside} unreachable - need to frag (mtu ${sub2-mru})    the error does not quote the outside endpoint with the MRU: ${frames}
    Should Not Contain    ${frames}    ${SUB2_IP}    the private address leaked in the error: ${frames}
    ${listener} =    Start UDP Listener    ${sub2}    40001
    Send UDP    ${internet}    ${outside}    ${port}    sport=9    size=1350
    ${got} =    Listener Result    ${listener}
    Should Be Equal    ${got}[from]    ${host}    sub2 received nothing from the host: ${got}
    Should Be Equal As Integers    ${got}[len]    1350    the fragmented datagram arrived short: ${got}

# --- Hairpinning and the filtering ---

A Hairpinned UDP Flow Carries The Sender's Outside Address And Port
    [Documentation]    CGN-48 (rfc4787 REQ-9 a, rfc5382 REQ-8; ADR 0062
    ...    point 4): sub2 opens port 50000 to the host and listens on
    ...    it; sub1 sends to sub2's outside endpoint; the datagram is
    ...    translated on sub1's owner, handed to sub2's and translated
    ...    again, and sub2 sees it from sub1's outside address and a port
    ...    of sub1's block, never from sub1's private address.
    Send UDP    ${sub2}    ${host}    9    sport=50000
    ${outside2}    ${port2} =    Wait For Session Port    ${up1}    ${SUB2_IP}    udp    50000
    ${hairpinned} =    CGNAT Pool Field    ${up1}    1    hairpinned
    ${listener} =    Start UDP Listener    ${sub2}    50000
    Send UDP    ${sub1}    ${outside2}    ${port2}    sport=50001
    ${got} =    Listener Result    ${listener}
    Should Be Equal    ${got}[from]    ${SUB1_BLOCK}[0]    sub2 saw the hairpinned datagram from ${got}[from], not sub1's outside address ${SUB1_BLOCK}[0]
    ${blocks} =    Create List    ${SUB1_BLOCK}
    Port Should Be In A Block    ${blocks}    ${got}[from]    ${got}[port]
    CGNAT Pool Field Exceeds    ${up1}    1    hairpinned    ${hairpinned}

An Inbound Packet To An Open Mapping Is Admitted Under EIF
    [Documentation]    CGN-34, CGN-47 (rfc4787 REQ-8, rfc7857 6):
    ...    sub1's mapping of port 40000 is open; a datagram from the
    ...    host's second address, which sub1 never talked to, is
    ...    admitted under endpoint-independent filtering and reaches
    ...    the listener.
    ${listener} =    Start UDP Listener    ${sub1}    40000
    Send UDP    ${internet}    ${SUB1_OUTSIDE}    ${SUB1_PORT_40000}    sport=7777    bind=${host-other}
    ${got} =    Listener Result    ${listener}
    Should Be Equal    ${got}[from]    ${host-other}    the open mapping did not admit the stranger under EIF: ${got}

The Same Packet Is Refused Under ADF
    [Documentation]    CGN-34, CGN-47 (rfc4787 REQ-8 b, rfc7857 6): the
    ...    pool's filtering committed as address-dependent applies in
    ...    place; the stranger's datagram from a fresh source port is
    ...    dropped and counted as filtered (the session the EIF case
    ...    opened from port 7777 stands and would admit that 5-tuple:
    ...    filtering governs what opens a session, not what holds one,
    ...    and sub1 never sent to the stranger's address so the EIF
    ...    session put nothing on the address list) while the host
    ...    sub1 talked to is still admitted.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/filtering-adf.json
    Wait Until Keyword Succeeds    30s    1s    CGNAT Pool Field Should Be    ${up1}    1    filtering    address-dependent
    ${filtered} =    CGNAT Pool Field    ${up1}    1    filtered-drops
    ${listener} =    Start UDP Listener    ${sub1}    40000    timeout=4
    Send UDP    ${internet}    ${SUB1_OUTSIDE}    ${SUB1_PORT_40000}    sport=7778    bind=${host-other}
    ${got} =    Listener Result    ${listener}
    Should Be Equal    ${got}[from]    ${None}    the stranger was admitted under ADF: ${got}
    CGNAT Pool Field Exceeds    ${up1}    1    filtered-drops    ${filtered}
    ${listener} =    Start UDP Listener    ${sub1}    40000
    Send UDP    ${internet}    ${SUB1_OUTSIDE}    ${SUB1_PORT_40000}    sport=9
    ${got} =    Listener Result    ${listener}
    Should Be Equal    ${got}[from]    ${host}    the host sub1 talked to was refused under ADF: ${got}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/filtering-eif.json
    Wait Until Keyword Succeeds    30s    1s    CGNAT Pool Field Should Be    ${up1}    1    filtering    endpoint-independent

# --- The refusal and the fragments ---

A GRE Packet Is Refused With ICMP Protocol Unreachable
    [Documentation]    ADR 0062 point 4 (rfc6888 REQ-1's transport list):
    ...    GRE from sub1 is dropped, counted on the pool and on the
    ...    mapping, and answered with Destination Unreachable, Protocol
    ...    Unreachable (3, 2) from the gateway at the mapping's bound of
    ...    one a second.
    ${portless} =    CGNAT Pool Field    ${up1}    1    portless-drops
    ${m} =    CGNAT Mapping For    ${up1}    ${SUB1_IP}
    ${mine} =    Set Variable    ${m}[portless-drops]
    ${capture}    ${file} =    Start Subscriber Capture    ${sub1}    gre    icmp
    Docker Exec Should Succeed    ${sub1}    python3 ${UDP_TOOL} gre --dst ${host} --count 4
    Sleep    1s    tcpdump hands on what it saw within its buffer's second, and the capture is read after it
    ${frames} =    Stop Subscriber Capture    ${capture}    ${file}
    Should Contain    ${frames}    ICMP ${host} protocol 47 unreachable    no Protocol Unreachable reached sub1: ${frames}
    Should Contain    ${frames}    IP ${gateway} > ${SUB1_IP}    the refusal came from elsewhere: ${frames}
    CGNAT Pool Field Exceeds    ${up1}    1    portless-drops    ${portless}
    ${m} =    CGNAT Mapping For    ${up1}    ${SUB1_IP}
    Should Be True    ${m}[portless-drops] >= ${mine} + 4    the mapping counted ${m}[portless-drops] portless drops, had ${mine}

A Fragmented Datagram Reaches The Host And Comes Back
    [Documentation]    CGN-53, CGN-68 (rfc4787 REQ-14, rfc6864 5.3.1): a
    ...    2000 byte datagram from sub1 is fragmented by its stack at
    ...    the 1492 MRU, both fragments translated through the shallow
    ...    reassembly (the second by the first's ports), the host echoes
    ...    it back in fragments of the core's 1400, both delivered to
    ...    sub1 whole; the pool counts the fragments both ways.
    ${fragments} =    CGNAT Pool Field    ${up1}    1    fragments
    ${echo} =    Start Process    docker    exec    ${internet}    python3    ${UDP_TOOL}    echo    --port    9999    --seconds    20
    Sleep    1s    the echo server binds its port, which the tool does not say
    ${text} =    Docker Exec Should Succeed    ${sub1}    python3 ${UDP_TOOL} send --dst ${host} --dport 9999 --sport 40002 --size 2000 --wait-reply 8
    ${out} =    Evaluate    json.loads($text)    modules=json
    Should Be Equal    ${out}[reply_from]    ${host}    the echo never came back: ${out}
    Should Be Equal As Integers    ${out}[reply_len]    2000    the echo came back short: ${out}
    Terminate Process    ${echo}
    CGNAT Pool Field Exceeds    ${up1}    1    fragments    ${fragments}
    ${f} =    CGNAT Pool Field    ${up1}    1    fragments
    Should Be True    ${f} >= ${fragments} + 4    only ${f} fragments were translated, had ${fragments}

The Pool's And The Subscriber's Counters Reach The CP's State
    [Documentation]    CGN-89 to CGN-91 (rfc7659 3.3; ADR 0062 point 10):
    ...    the pool's state under the member carries the ICMP errors
    ...    translated, the hairpinned packets and the fragments, and
    ...    sub1's nat block its portless drops, from the status and stats
    ...    reports.
    Wait Until Keyword Succeeds    90s    5s    Pool Member State Should Count    cgn-1    up-lab-1
    ${sessions} =    Session Table    ${cp}
    ${sub1} =    Evaluate    next(s for s in $sessions if s['ip'] == '${SUB1_IP}')
    Wait Until Keyword Succeeds    90s    5s    NAT Block Should Count Portless    ${sub1}[id]

*** Keywords ***
Deploy ICMP Lab
    Reset Coverage    ${cover-nodes}
    Create Host Bridge    ${bridge}
    Deploy Topology    ${lab-file}

Destroy ICMP Lab
    FOR    ${c}    IN    ${sub1}    ${sub2}
        Run Keyword And Ignore Error    Run Process    sh    -c    docker exec ${c} cat /var/log/pppd.log > ${TEST_LOG_DIR}/${c}-pppd.log
    END
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Delete Host Bridge    ${bridge}
    Harvest Coverage    40-cgnat-icmp    ${cover-nodes}

Pool Should Be In VPP
    [Arguments]    ${up}    ${pool_id}    ${prefix}    ${block_size}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[block-size]    ${block_size}    pool ${pool_id} on ${up}: ${p}

pppd Has An Address
    [Arguments]    ${container}
    ${out} =    Docker Exec Should Succeed    ${container}    ip -4 addr show dev ppp0
    Should Contain    ${out}    inet    no IPv4 on ppp0 yet

pppd Address
    [Documentation]    The session's IPv4 address as pppd configured it
    ...    on ppp0.
    [Arguments]    ${container}
    ${out} =    Docker Exec Should Succeed    ${container}    ip -4 -o addr show dev ppp0
    ${m} =    Get Regexp Matches    ${out}    inet (\\d+\\.\\d+\\.\\d+\\.\\d+)    1
    Should Not Be Empty    ${m}    no address on ppp0: ${out}
    RETURN    ${m}[0]

Subscriber Can Ping
    [Arguments]    ${container}    ${target}
    Wait Until Keyword Succeeds    30s    2s
    ...    Docker Exec Should Succeed    ${container}    ping -c 3 -W 2 -I ppp0 ${target}

Send UDP
    [Documentation]    One datagram (or ${count}) from the container's
    ...    stack: the source port, the size, DF, and the source address
    ...    to bind (the host's second address for the filtering cases).
    [Arguments]    ${container}    ${dst}    ${dport}    ${sport}=0    ${size}=32    ${df}=${False}    ${count}=1    ${bind}=${EMPTY}
    ${flag} =    Set Variable If    ${df}    --df    ${EMPTY}
    ${src} =    Set Variable If    '${bind}' == ''    ${EMPTY}    --bind ${bind}
    ${text} =    Docker Exec Should Succeed    ${container}
    ...    python3 ${UDP_TOOL} send --dst ${dst} --dport ${dport} --sport ${sport} --size ${size} --count ${count} ${flag} ${src}
    Log    ${text}
    RETURN    ${text}

Start UDP Listener
    [Documentation]    A listener on the container's port in the
    ...    background, reporting the first datagram's source or none
    ...    within the timeout.
    [Arguments]    ${container}    ${port}    ${timeout}=10
    ${handle} =    Start Process    docker    exec    ${container}    python3    ${UDP_TOOL}    listen    --port    ${port}    --timeout    ${timeout}
    Sleep    0.5s    the listener binds its port, which the tool does not say
    RETURN    ${handle}

Listener Result
    [Arguments]    ${handle}
    ${result} =    Wait For Process    ${handle}    timeout=20s
    Should Be Equal As Integers    ${result.rc}    0    the listener failed: ${result.stdout} ${result.stderr}
    Log    ${result.stdout}
    ${got} =    Evaluate    json.loads($result.stdout)    modules=json
    RETURN    ${got}

Wait For Session Port
    [Documentation]    The outside endpoint the member gave the inside
    ...    (proto, port) flow, once its session exists.
    [Arguments]    ${up}    ${inside}    ${proto}    ${port}
    Wait Until Keyword Succeeds    10s    1s    Session Port Should Exist    ${up}    ${inside}    ${proto}    ${port}
    ${ports} =    CGNAT Session Ports For    ${up}    ${inside}
    ${pair} =    Evaluate    $ports[('${proto}', ${port})]
    RETURN    ${pair}[0]    ${pair}[1]

Session Port Should Exist
    [Arguments]    ${up}    ${inside}    ${proto}    ${port}
    ${ports} =    CGNAT Session Ports For    ${up}    ${inside}
    Should Be True    ('${proto}', ${port}) in $ports    ${inside} has no ${proto} ${port} session on ${up}: ${ports}

Session Idle
    [Documentation]    The idle seconds of the inside (proto, port)
    ...    flow's session: what an ICMP error about it must not reset.
    [Arguments]    ${up}    ${inside}    ${proto}    ${port}
    ${sessions} =    CGNAT Sessions For    ${up}    ${inside}
    ${mine} =    Evaluate    [s for s in $sessions if s['proto'] == '${proto}' and s['inside-port'] == ${port}]
    Length Should Be    ${mine}    1    ${inside} ${proto} ${port} on ${up}: ${sessions}
    RETURN    ${mine}[0][idle]

Start Host Capture
    [Documentation]    tcpdump on the core-side host's link, in the
    ...    container (its image carries it), for the frames of the
    ...    filter; returns the process and its file.
    [Arguments]    ${name}    ${filter}
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${file} =    Set Variable    ${out-dir}/${lab-name}-${name}.pcap.txt
    Remove File    ${file}
    ${handle} =    Start Process    docker    exec    ${internet}    tcpdump    -i    eth1    -l    -nn    -c    50    ${filter}    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}    ${file}

Stop Host Capture
    [Arguments]    ${handle}    ${file}
    Sleep    1s    tcpdump hands on what it saw within its buffer's second, and the capture is read after it
    Run And Return Rc And Output    docker exec ${internet} pkill -INT tcpdump
    Wait For Process    ${handle}    timeout=10s
    ${out} =    Get File    ${file}
    Log    ${out}
    RETURN    ${out}

Start Subscriber Capture
    [Documentation]    tcpdump on the subscriber's ppp0, in the
    ...    container, for the filter; returns the process and its file.
    [Arguments]    ${container}    ${name}    ${filter}
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${file} =    Set Variable    ${out-dir}/${lab-name}-${name}.pcap.txt
    Remove File    ${file}
    ${handle} =    Start Process    docker    exec    ${container}    tcpdump    -i    ppp0    -l    -nn    -c    50    ${filter}    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}    ${file}

Stop Subscriber Capture
    [Arguments]    ${handle}    ${file}
    Run And Return Rc And Output    docker exec ${sub1} pkill -INT tcpdump
    Run And Return Rc And Output    docker exec ${sub2} pkill -INT tcpdump
    Wait For Process    ${handle}    timeout=10s
    ${out} =    Get File    ${file}
    Log    ${out}
    RETURN    ${out}

Pool Member State Should Count
    [Arguments]    ${name}    ${logical_up}
    ${s} =    NAT Pool Member State    ${cp}    ${name}    ${logical_up}
    Should Be True    int($s.get('icmp-errors-translated', 0)) > 0 and int($s.get('hairpinned', 0)) > 0 and int($s.get('fragments', 0)) > 0    ${logical_up} reports ${name} as ${s}

NAT Block Should Count Portless
    [Arguments]    ${id}
    ${nat} =    Subscriber NAT Block    ${cp}    ${id}
    Should Be True    int(${nat}[portless-drops]) > 0    ${nat}
