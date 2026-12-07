# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

*** Comments ***
CGNAT across network instances and the destination bypass (ADR 0062
issue 3, vbng #457; design/cgnat.md, the third section; rfc6598
section 4, rfc6888 REQ-6; v0 suite 53's intent, never its text): one
UP with an uplink per instance to an FRR core that keeps the same
three instances VRF-lite, bngblaster behind the core in every instance
and three IPoE subscribers on the access port. customer-a and
customer-b each hold 10.1.2.0/24 as their subscriber prefix, so the two
translated subscribers come online with the same inside address under
one pool, cgn-vrf (PBA, one outside address 100.64.0.1 in the default
instance, blocks of 4096 over a range of fifteen, the alarm at 10
percent); the third subscriber's profile has no nat container. The
pool's no-translate destinations are the customers' server networks
behind the core, 10.100.11.0/24 whole and 10.100.12.0/24 on ports
20000 to 20999. Each customer instance imports the default instance's
export (ADR 0058), which is how a translated packet leaves by core0 and
its reply enters the default instance where the DPO is.

Every translated subscriber runs two NAT streams to the default-side
network and one plain stream to its own instance's network; the plain
subscriber runs one plain stream. The cases follow design/cgnat.md:
the pool over two instances commits with its list keyed by instance
and prefix, the UP holds both inside tables and the destination set,
the two subscribers with one address hold mappings keyed by their
instance with disjoint blocks and translate both ways, the bypass
destination is reached untranslated and captured on the core's
instance link with the bypassed counter rising, the plain subscriber
forwards with its own address, the alarm raises at 13 percent of the
blocks and clears, one instance's release leaves the other's mapping
(v0 defect 10's release under table 0 cannot recur), and every mapping
is released under its own key at the end.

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

Suite Setup         Deploy VRF Lab
Suite Teardown      Destroy VRF Lab

*** Variables ***
${lab-name}         osvbng-cgnat-vrf
${lab-file}         ${CURDIR}/39-cgnat-vrf-bypass.clab.yml
${cp}               clab-${lab-name}-cp
${up1}              clab-${lab-name}-up1
${core}             clab-${lab-name}-core
${subscribers}      clab-${lab-name}-subscribers
${cover-nodes}      cp up1
${sessions}         3
${outside}          100.64.0.1/32
${outside-address}  100.64.0.1
${block}            4096
${blocks-total}     15
${capacity}         100000
${server-a}         10.100.11.2
${server-b}         10.100.12.2
${pps}              100

*** Test Cases ***
# --- Bootstrap ---

The UP Attaches To Its Dataplane
    Wait For UP Attached    ${up1}

Configuration With A Pool Over Two Instances Commits Over gNMI
    [Documentation]    CGN-74, CGN-33 (rfc6598 4; rfc6888 REQ-6; ADR 0062
    ...    point 9): the pool lists one inside prefix twice, once per
    ...    instance (the list is keyed by instance and prefix), with the
    ...    customers' server networks as its no-translate destinations,
    ...    and the rest of the tree commits with it in one Set.
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/config.json
    ${state} =    NAT Pool State    ${cp}    cgn-vrf
    Should Be Equal As Integers    ${state}[blocks-total]    ${blocks-total}    ${state}
    Should Be Equal    ${state}[utilisation-alarm-raised]    ${False}    ${state}
    FOR    ${instance}    IN    customer-a    customer-b
        ${leaf} =    State Leaf    ${cp}    /nat/pools/pool[name=cgn-vrf]/inside-prefixes/inside-prefix[network-instance=${instance}][prefix=10.1.2.0/24]/state/prefix
        Should Be Equal    ${leaf}    10.1.2.0/24    the inside prefix in ${instance}: ${leaf}
    END

The Pool Reaches The UP With Both Inside Tables And The Destination Set
    [Documentation]    CGN-1, CGN-33, CGN-74 (ADR 0062 points 9 and 13):
    ...    the UP's pool carries the two customer tables as its inside
    ...    tables, the default table as its outside, the destination set
    ...    as the tree names it; the instances' BGP sessions with the
    ...    core are up and the leaked default route is in each customer
    ...    table (ADR 0058), the outside prefix in the core's default
    ...    RIB by BGP.
    Wait For Audit Clean    ${cp}    up-lab-1
    Wait For Core BGP Peer Established    ${core}    10.100.0.1
    Wait For Core BGP Peer Established    ${core}    10.100.1.1    customer-a
    Wait For Core BGP Peer Established    ${core}    10.100.2.1    customer-b
    Wait Until Keyword Succeeds    30s    2s    Pool Should Be In VPP    ${up1}    1    ${outside}    ${block}    ${capacity}
    ${p} =    CGNAT Pool In VPP    ${up1}    1
    Length Should Be    ${p}[inside-tables]    2    the pool's inside tables: ${p}
    ${pools} =    Execute VPP Command    ${up1}    show cgnat pools
    Should Contain    ${pools}    no-translate destinations: 10.100.11.0/24 10.100.12.0/24:20000-20999    ${pools}
    Wait Until Keyword Succeeds    30s    1s    Core Route Should Be Via    ${core}    ${outside}    10.100.0.1
    FOR    ${instance}    IN    customer-a    customer-b
        Wait Until Keyword Succeeds    60s    2s    UP FIB Should Contain    ${up1}    0.0.0.0/0    ${instance}
    END

# --- Two instances, one address ---

One Subscriber Comes Online In Each Instance With The Same Address
    [Documentation]    CGN-74, CGN-8, CGN-19 (rfc6598 4, v0 defect 10):
    ...    three sessions come online, two of them with the same inside
    ...    address 10.1.2.10 in customer-a and customer-b; each of the
    ...    two holds a mapping keyed by its own instance's table on the
    ...    UP, with disjoint blocks of the one outside address; the
    ...    subscribers tree shows each block; the plain subscriber holds
    ...    no mapping.
    Start BNG Blaster In Background    ${subscribers}
    Wait For Sessions Established    ${subscribers}    ${sessions}
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2    vrf=customer-a
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.2    vrf=customer-b
    Wait For Sessions In VPP    ${up1}    1    prefix=10.1.3    vrf=customer-a
    Wait For CGNAT Mappings In VPP    ${up1}    2
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}
    ${table} =    Session Table    ${cp}
    Length Should Be    ${table}    ${sessions}
    ${by_user} =    Evaluate    {s['user']: s for s in $table}
    Set Suite Variable    ${BY_USER}    ${by_user}
    # bngblaster spreads the three sessions round robin over the three
    # access entries: DEV-1 is customer-a's translated subscriber, DEV-2
    # customer-b's, DEV-3 the plain one in customer-a.
    Should Be Equal    ${by_user}[DEV-1][ip]    10.1.2.10    ${by_user}
    Should Be Equal    ${by_user}[DEV-2][ip]    10.1.2.10    ${by_user}
    ${mappings} =    CGNAT Mappings For    ${up1}    10.1.2.10
    Length Should Be    ${mappings}    2    one address in two instances holds ${mappings}
    ${tables} =    Evaluate    sorted(m['table'] for m in $mappings)
    Should Be True    ${tables}[0] != ${tables}[1] and 0 not in ${tables}    the mappings are not keyed by their instance: ${mappings}
    ${a} =    Subscriber NAT Blocks    ${cp}    ${by_user}[DEV-1][id]
    ${b} =    Subscriber NAT Blocks    ${cp}    ${by_user}[DEV-2][id]
    Length Should Be    ${a}    1    ${a}
    Length Should Be    ${b}    1    ${b}
    Should Be Equal    ${a}[0][0]    ${outside-address}    ${a}
    Should Be Equal    ${b}[0][0]    ${outside-address}    ${b}
    Should Not Be Equal    ${a}[0][1]    ${b}[0][1]    the two instances' subscribers share a block: ${a} ${b}
    ${held} =    Evaluate    sorted((m['blocks'][0]['port-start'], m['blocks'][0]['port-end']) for m in $mappings)
    Should Be Equal    ${held}    ${{ sorted([($a[0][1], $a[0][2]), ($b[0][1], $b[0][2])]) }}    the UP holds ${held}, the tree says ${a} ${b}
    Subscriber Should Have No NAT Block    ${cp}    ${by_user}[DEV-3][id]
    ${state} =    NAT Pool State    ${cp}    cgn-vrf
    Should Be Equal As Integers    ${state}[subscribers]    2    ${state}
    Should Be Equal As Integers    ${state}[blocks-allocated]    2    ${state}

Traffic Flows Both Ways In Both Instances
    [Documentation]    CGN-25, CGN-74 (ADR 0062 point 9: the translated
    ...    packet continues in the inside instance's FIB, the reply
    ...    enters the outside instance's DPO): the NAT streams of both
    ...    translated subscribers verify both ways against the default
    ...    instance's network, each resolved source inside its own block;
    ...    the two sessions' translation sessions are on their own
    ...    mapping, in their own table.
    Wait For Stream Flows Verified    ${subscribers}    14
    Remember Stream Flows
    FOR    ${dev}    IN    DEV-1    DEV-2
        ${s} =    Set Variable    ${BY_USER}[${dev}]
        ${blocks} =    Subscriber NAT Blocks    ${cp}    ${s}[id]
        FOR    ${name}    IN    nat-udp    nat-tcp
            ${ip}    ${port} =    Stream Flow Resolved Source    ${subscribers}    ${FLOWS}[${dev}][${name}]
            Should Be Equal    ${ip}    ${outside-address}    ${dev}'s ${name} flow arrived from ${ip}
            Port Should Be In A Block    ${blocks}    ${ip}    ${port}
        END
    END
    ${mappings} =    CGNAT Mappings For    ${up1}    10.1.2.10
    FOR    ${m}    IN    @{mappings}
        Should Be True    ${m}[sessions] >= 2    ${m}
        Should Be True    ${m}[in2out] > 0 and ${m}[out2in] > 0    ${m}
    END

# --- The bypass ---

A Destination In The No-Translate Set Is Reached Untranslated
    [Documentation]    CGN-33 (rfc6888 REQ-6; ADR 0062 point 9): each
    ...    translated subscriber's plain stream to its instance's server
    ...    network verifies both ways; the capture on the core's instance
    ...    link shows the subscriber's own address as the source; the
    ...    pool's bypassed counter rises on the UP and in the pool's
    ...    state; no translation session of either subscriber names the
    ...    server (a bypassed flow makes no session); customer-b's entry
    ...    carries a port range, matched by the stream's port.
    ${bypassed} =    CGNAT Pool Field    ${up1}    1    bypassed
    ${capture}    ${file} =    Start Core Capture    eth5    bypass-a    udp and dst host ${server-a} and dst port 20003
    ${capture-b}    ${file-b} =    Start Core Capture    eth6    bypass-b    udp and dst host ${server-b} and dst port 20500
    Stream Flows Move    ${subscribers}    ${{ [$FLOWS['DEV-1']['bypass'], $FLOWS['DEV-2']['bypass']] }}
    ${frames} =    Stop Core Capture    ${capture}    ${file}    eth5
    Should Contain    ${frames}    ${BY_USER}[DEV-1][ip].20003 > ${server-a}.20003    the stream to ${server-a} did not arrive from the subscriber's own address: ${frames}
    Should Not Contain    ${frames}    ${outside-address}    the bypassed flow was translated: ${frames}
    ${frames} =    Stop Core Capture    ${capture-b}    ${file-b}    eth6
    Should Contain    ${frames}    ${BY_USER}[DEV-2][ip].20003 > ${server-b}.20500    the stream to ${server-b} did not arrive from the subscriber's own address: ${frames}
    CGNAT Pool Field Exceeds    ${up1}    1    bypassed    ${bypassed}
    ${sessions} =    CGNAT Sessions For    ${up1}    10.1.2.10
    ${to_servers} =    Evaluate    [s for s in $sessions if s['remote'] in ('${server-a}', '${server-b}')]
    Should Be Empty    ${to_servers}    a bypassed flow made a translation session: ${to_servers}
    Wait Until Keyword Succeeds    90s    5s    Pool Member Should Count Bypassed    cgn-vrf    up-lab-1

A Subscriber Without A Nat Container Forwards With Its Own Address
    [Documentation]    ADR 0062 point 9 (v0 defect 11: a subscriber
    ...    exempt from NAT was blackholed): the plain subscriber in
    ...    customer-a has no block and no mapping, its stream to the
    ...    instance's server verifies both ways from its own address,
    ...    and the circuit's sub-interface does not run cgnat-in2out.
    ${s} =    Set Variable    ${BY_USER}[DEV-3]
    Subscriber Should Have No NAT Block    ${cp}    ${s}[id]
    No CGNAT Mapping For    ${up1}    ${s}[ip]
    ${capture}    ${file} =    Start Core Capture    eth5    plain    udp and dst host ${server-a} and dst port 20004
    Stream Flows Move    ${subscribers}    ${{ [$FLOWS['DEV-3']['plain']] }}
    ${frames} =    Stop Core Capture    ${capture}    ${file}    eth5
    Should Contain    ${frames}    ${s}[ip].20004 > ${server-a}.20004    the plain subscriber's flow did not arrive from its own address: ${frames}
    ${features} =    Execute VPP Command    ${up1}    show interface features host-eth1.400
    Should Not Contain    ${features}    cgnat-in2out    the plain circuit runs the translation feature: ${features}

# --- The alarm ---

The Utilisation Alarm Raised At The Threshold

    [Documentation]    CGN-71 (rfc7422 2.2; Brandon 2026-11-23): two of
    ...    fifteen blocks are 13 percent against the threshold of 10:
    ...    the CP logged the alarm once and the pool's state carries it;
    ...    raising the threshold to 50 clears it with one line.
    ${lines} =    Count Log Lines    ${cp}    "msg":"nat pool utilisation above threshold"
    Should Be Equal As Integers    ${lines}    1    the alarm was logged ${lines} times
    ${line} =    Last Log Line    ${cp}    "msg":"nat pool utilisation above threshold"
    Should Contain    ${line}    "pool":"cgn-vrf"    ${line}
    Should Contain    ${line}    "usage-percent":13    ${line}
    Should Contain    ${line}    "threshold-percent":10    ${line}
    ${state} =    NAT Pool State    ${cp}    cgn-vrf
    Should Be Equal    ${state}[utilisation-alarm-raised]    ${True}    ${state}
    Should Be Equal As Integers    ${state}[usage-percent]    13    ${state}
    Configure CP Should Succeed    ${cp}    ${CURDIR}/config/cp/alarm-50.json
    Wait Until Keyword Succeeds    20s    1s    Alarm Should Be Clear
    ${lines} =    Count Log Lines    ${cp}    "msg":"nat pool utilisation back below threshold"
    Should Be Equal As Integers    ${lines}    1    the clear was logged ${lines} times

# --- Release under the right key ---

Releasing One Instance's Session Leaves The Other's Mapping
    [Tags]    slow
    [Documentation]    CGN-74 (v0 defect 10: the release looked the block
    ...    up under table 0): the operator clears customer-a's session;
    ...    its mapping leaves the UP under its own table and its block
    ...    returns to the pool, while customer-b's mapping for the same
    ...    inside address stays with its streams flowing; the session
    ...    comes back by DHCP at its renew (a 120 s lease, so T1 at 60 s) with
    ...    a fresh mapping.
    ${a} =    Set Variable    ${BY_USER}[DEV-1]
    ${b} =    Set Variable    ${BY_USER}[DEV-2]
    ${out} =    Invoke Action    ${cp}    /subscriber-management/subscribers/subscriber[id=${a}[id]]/clear    {"message": "tests/39"}
    Wait Until Keyword Succeeds    20s    1s    Mappings For Should Be    10.1.2.10    1
    ${left} =    CGNAT Mappings For    ${up1}    10.1.2.10
    ${blocks_b} =    Subscriber NAT Blocks    ${cp}    ${b}[id]
    Should Be Equal    ${{ [($left[0]['blocks'][0]['outside'], $left[0]['blocks'][0]['port-start'], $left[0]['blocks'][0]['port-end'])] }}    ${blocks_b}    the mapping left is not customer-b's: ${left} ${blocks_b}
    Stream Flows Move    ${subscribers}    ${{ [$FLOWS['DEV-2']['nat-udp'], $FLOWS['DEV-2']['nat-tcp']] }}
    # The session returns by DHCP and is allocated again.
    Wait Until Keyword Succeeds    120s    2s    Mappings For Should Be    10.1.2.10    2
    Wait For Subscribers Over gNMI    ${cp}    ${sessions}

Every Mapping Is Released Under Its Own Key
    [Documentation]    CGN-74, CGN-12 (TR-459.2 4.1.3 step 5): the blaster
    ...    stopped releases every lease; no mapping is left on the UP, the
    ...    pool's allocation is zero and both releases were logged with
    ...    their instance.
    Stop BNG Blaster    ${subscribers}
    Wait Until Keyword Succeeds    60s    2s    CGNAT Mappings In VPP Should Be    ${up1}    0
    Wait Until Keyword Succeeds    30s    2s    NAT Pool Should Have Allocated    cgn-vrf    0
    ${released} =    Count Log Lines    ${cp}    "msg":"nat block released"
    Should Be True    ${released} >= 2    ${released} release lines
    FOR    ${instance}    IN    customer-a    customer-b
        ${line} =    Last Log Line    ${cp}    "msg":"nat block released"    "network-instance":"${instance}"
        Should Not Be Empty    ${line}    no release line names ${instance}
    END

*** Keywords ***
Deploy VRF Lab
    Reset Coverage    ${cover-nodes}
    Deploy Topology    ${lab-file}

Destroy VRF Lab
    Run Keyword And Ignore Error    Stop BNG Blaster    ${subscribers}
    Destroy Topology    ${lab-file}    ${cp}    ${up1}
    Harvest Coverage    39-cgnat-vrf-bypass    ${cover-nodes}

Pool Should Be In VPP
    [Arguments]    ${up}    ${pool_id}    ${prefix}    ${block_size}    ${max_sessions}
    ${p} =    CGNAT Pool In VPP    ${up}    ${pool_id}
    Should Contain    ${p}[prefixes]    ${prefix}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[block-size]    ${block_size}    pool ${pool_id} on ${up}: ${p}
    Should Be Equal As Integers    ${p}[capacity]    ${max_sessions}    pool ${pool_id} on ${up}: ${p}

Remember Stream Flows
    [Documentation]    Every session's flow ids by stream name (the
    ...    upstream direction, which carries the resolved source) under
    ...    its username (the suite variable FLOWS).
    ${by_dev} =    Create Dictionary
    FOR    ${n}    IN RANGE    1    ${sessions} + 1
        ${ids} =    Session Stream Flows    ${subscribers}    ${n}
        ${up} =    Evaluate    {k.split('/')[0]: v for k, v in $ids.items() if k.endswith('/upstream')}
        Set To Dictionary    ${by_dev}    DEV-${n}    ${up}
    END
    Set Suite Variable    ${FLOWS}    ${by_dev}

NAT Pool Should Have Allocated
    [Arguments]    ${name}    ${expected}
    ${state} =    NAT Pool State    ${cp}    ${name}
    Should Be Equal As Integers    ${state}[blocks-allocated]    ${expected}    ${name} has ${state}[blocks-allocated] blocks allocated, want ${expected}

Mappings For Should Be
    [Arguments]    ${inside}    ${n}
    ${mappings} =    CGNAT Mappings For    ${up1}    ${inside}
    Length Should Be    ${mappings}    ${n}    ${inside} holds ${mappings}

Alarm Should Be Clear
    ${state} =    NAT Pool State    ${cp}    cgn-vrf
    Should Be Equal    ${state}[utilisation-alarm-raised]    ${False}    ${state}

Pool Member Should Count Bypassed
    [Arguments]    ${name}    ${logical_up}
    ${s} =    NAT Pool Member State    ${cp}    ${name}    ${logical_up}
    Should Be True    int($s.get('bypassed', 0)) > 0    ${logical_up} reports ${name} as ${s}

Start Core Capture
    [Documentation]    tcpdump in the core container's namespace on one
    ...    of its links (the host's tcpdump through nsenter, the FRR
    ...    image carries none) for the frames of the filter; returns the
    ...    process and its file.
    [Arguments]    ${link}    ${name}    ${filter}
    ${rc}    ${pid} =    Run And Return Rc And Output    docker inspect -f '{{.State.Pid}}' ${core}
    Should Be Equal As Integers    ${rc}    0    ${pid}
    ${out-dir} =    Evaluate    os.path.dirname($LOG_FILE)    modules=os
    ${file} =    Set Variable    ${out-dir}/${lab-name}-${name}.pcap.txt
    Remove File    ${file}
    ${handle} =    Start Process    sudo    nsenter    -t    ${pid}    -n    tcpdump    -i    ${link}    -l    -nn    -c    20    ${filter}    stdout=${file}    stderr=${file}.err
    Wait Until Keyword Succeeds    5s    0.2s    File Should Contain    ${file}.err    listening on
    RETURN    ${handle}    ${file}

Stop Core Capture
    [Arguments]    ${handle}    ${file}    ${link}
    Run And Return Rc And Output    sudo pkill -INT -f "tcpdump -i ${link} "
    Wait For Process    ${handle}    timeout=10s
    ${out} =    Get File    ${file}
    Log    ${out}
    RETURN    ${out}
